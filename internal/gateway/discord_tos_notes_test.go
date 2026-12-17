//go:build tos

package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/disgoorg/disgo/discord"
)

func TestNoteReviewNotifyDMsReviewersAndAcks(t *testing.T) {
	var (
		mu       sync.Mutex
		notified []int64
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/discord/note-review-pending":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{{
					"id": 20, "user_id": 5, "username": "alice", "kind": "更正",
					"key": "刻刻帝 刻印門檻", "text": "12/10 後門檻改為 ≥3，消耗仍 6。",
				}},
				"reviewers": []map[string]any{
					{"user_id": 1, "discord_id": "42", "role": "admin"},
					{"user_id": 2, "discord_id": "43", "is_expert": true},
					{"user_id": 5, "discord_id": "44"}, // 投稿者本人不通知
				},
			})
		case "/internal/discord/note-review-notified":
			var body struct {
				NoteIDs []int64 `json:"note_ids"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			notified = body.NoteIDs
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "marked": len(body.NoteIDs)})
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	fake := &checkupTestREST{}
	a, _ := newCheckupTestAdapter(t, srv.URL, fake)
	st := newNoteReviewNotifierState()
	a.noteReviewNotifyOnce(context.Background(), st)

	fake.mu.Lock()
	dmSent := append([]string(nil), fake.dmSent...)
	sent := append([]discord.MessageCreate(nil), fake.sent...)
	fake.mu.Unlock()
	if len(dmSent) != 2 || dmSent[0] != "42" || dmSent[1] != "43" {
		t.Fatalf("DM recipients = %v，期望 [42 43]（不含投稿者 44）", dmSent)
	}
	if len(sent) != 2 {
		t.Fatalf("sent messages = %d，期望 2", len(sent))
	}
	for _, want := range []string{"共用筆記投稿待審核", "alice", "#20", "刻刻帝 刻印門檻", "≥3", "https://example.test/admin/notes"} {
		if !strings.Contains(sent[0].Content, want) {
			t.Fatalf("審核私訊缺少 %q：\n%s", want, sent[0].Content)
		}
	}
	mu.Lock()
	gotNotified := append([]int64(nil), notified...)
	mu.Unlock()
	if len(gotNotified) != 1 || gotNotified[0] != 20 {
		t.Fatalf("notified note_ids = %v，期望 [20]", gotNotified)
	}
	if len(st.ackPending) != 0 {
		t.Fatalf("ackPending 應在成功回報後清空：%v", st.ackPending)
	}
}

func TestNoteReviewNotifyKeepsPendingOnTransientFailure(t *testing.T) {
	var pendingCalls, notifiedCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/discord/note-review-pending":
			pendingCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{{"id": 21, "user_id": 5, "username": "alice", "kind": "機制", "text": "內容"}},
				"reviewers": []map[string]any{
					{"user_id": 1, "discord_id": "42", "role": "admin"},
				},
			})
		case "/internal/discord/note-review-notified":
			notifiedCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		}
	}))
	defer srv.Close()

	fake := &checkupTestREST{dmErr: errors.New("temporary network failure")}
	a, _ := newCheckupTestAdapter(t, srv.URL, fake)
	st := newNoteReviewNotifierState()
	a.noteReviewNotifyOnce(context.Background(), st)
	if notifiedCalls != 0 || len(st.ackPending) != 0 {
		t.Fatalf("暫時性失敗不應 ack：notifiedCalls=%d ackPending=%v", notifiedCalls, st.ackPending)
	}
	// 恢復後下一次輪詢應成功私訊並回報已通知。
	fake.mu.Lock()
	fake.dmErr = nil
	fake.mu.Unlock()
	a.noteReviewNotifyOnce(context.Background(), st)
	if notifiedCalls != 1 || len(st.ackPending) != 0 {
		t.Fatalf("恢復後應成功回報：notifiedCalls=%d ackPending=%v", notifiedCalls, st.ackPending)
	}
	if pendingCalls != 2 {
		t.Fatalf("pending calls = %d，期望 2", pendingCalls)
	}
}

func TestNoteReviewNotifySkipsAckWithoutReviewers(t *testing.T) {
	var notifiedCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/discord/note-review-pending":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items":     []map[string]any{{"id": 22, "user_id": 5, "username": "alice", "text": "內容"}},
				"reviewers": []map[string]any{},
			})
		case "/internal/discord/note-review-notified":
			notifiedCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		}
	}))
	defer srv.Close()

	fake := &checkupTestREST{}
	a, _ := newCheckupTestAdapter(t, srv.URL, fake)
	st := newNoteReviewNotifierState()
	a.noteReviewNotifyOnce(context.Background(), st)
	if notifiedCalls != 0 {
		t.Fatalf("沒有可私訊的審核者時不應 ack（待日後連結後通知），notifiedCalls=%d", notifiedCalls)
	}
}

func TestTosNoteReviewLink(t *testing.T) {
	cases := map[string]string{
		"https://tos-ai.app/login": "https://tos-ai.app/admin/notes",
		"https://example.test":     "https://example.test/admin/notes",
		"":                         "/admin/notes",
	}
	for in, want := range cases {
		if got := tosNoteReviewLink(in); got != want {
			t.Errorf("tosNoteReviewLink(%q) = %q，期望 %q", in, got, want)
		}
	}
}
