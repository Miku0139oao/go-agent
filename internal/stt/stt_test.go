package stt

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestTranscribeUploadsMultipart(t *testing.T) {
	var gotPath, gotAuth, gotModel, gotLanguage, gotFilename, gotContentType string
	var gotAudio []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("ParseMultipartForm: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		gotModel = r.FormValue("model")
		gotLanguage = r.FormValue("language")
		file, header, err := r.FormFile("file")
		if err != nil {
			t.Errorf("FormFile: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		defer func() { _ = file.Close() }()
		gotFilename = header.Filename
		gotContentType = header.Header.Get("Content-Type")
		gotAudio, _ = io.ReadAll(file)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":"  hello world  "}`))
	}))
	defer srv.Close()

	client, err := New(Config{
		BaseURL:  srv.URL + "/v1",
		APIKey:   "test-key",
		Model:    "whisper-large-v3",
		Language: "zh",
		Timeout:  5 * time.Second,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	text, err := client.Transcribe(context.Background(), []byte("OggS-audio"), "audio/ogg; codecs=opus")
	if err != nil {
		t.Fatalf("Transcribe: %v", err)
	}
	if text != "hello world" {
		t.Fatalf("text = %q", text)
	}
	if gotPath != "/v1/audio/transcriptions" {
		t.Fatalf("path = %q", gotPath)
	}
	if gotAuth != "Bearer test-key" {
		t.Fatalf("authorization = %q", gotAuth)
	}
	if gotModel != "whisper-large-v3" || gotLanguage != "zh" {
		t.Fatalf("model=%q language=%q", gotModel, gotLanguage)
	}
	if gotFilename != "audio.ogg" {
		t.Fatalf("filename = %q", gotFilename)
	}
	if !strings.HasPrefix(gotContentType, "audio/ogg") {
		t.Fatalf("part content type = %q", gotContentType)
	}
	if string(gotAudio) != "OggS-audio" {
		t.Fatalf("audio = %q", gotAudio)
	}
}

func TestTranscribeFullEndpointURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/audio/transcriptions" {
			t.Errorf("path = %q", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"text":"ok"}`))
	}))
	defer srv.Close()
	client, err := New(Config{BaseURL: srv.URL + "/audio/transcriptions", APIKey: "k"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := client.Transcribe(context.Background(), []byte("x"), "audio/mpeg"); err != nil {
		t.Fatalf("Transcribe: %v", err)
	}
}

func TestTranscribeErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "invalid api key", http.StatusUnauthorized)
	}))
	defer srv.Close()
	client, err := New(Config{BaseURL: srv.URL, APIKey: "bad"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := client.Transcribe(context.Background(), []byte("x"), "audio/ogg"); err == nil ||
		!strings.Contains(err.Error(), "401") {
		t.Fatalf("error = %v", err)
	}

	empty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"text":"   "}`))
	}))
	defer empty.Close()
	client, _ = New(Config{BaseURL: empty.URL, APIKey: "k"})
	if _, err := client.Transcribe(context.Background(), []byte("x"), "audio/ogg"); err == nil {
		t.Fatal("empty transcript accepted")
	}

	if _, err := client.Transcribe(context.Background(), nil, "audio/ogg"); err == nil {
		t.Fatal("empty audio accepted")
	}
}

func TestNewValidation(t *testing.T) {
	if _, err := New(Config{APIKey: "k", BaseURL: "ftp://example.com"}); err == nil {
		t.Fatal("invalid scheme accepted")
	}
	if _, err := New(Config{APIKey: "k", BaseURL: "not a url"}); err == nil {
		t.Fatal("malformed base URL accepted")
	}
	if _, err := New(Config{BaseURL: "https://api.openai.com/v1"}); err == nil {
		t.Fatal("missing API key accepted")
	}
	client, err := New(Config{APIKey: "k"})
	if err != nil {
		t.Fatalf("defaults: %v", err)
	}
	if client.model != DefaultModel || !strings.HasSuffix(client.endpoint, "/audio/transcriptions") {
		t.Fatalf("client = %+v", client)
	}
}

func TestAudioExtension(t *testing.T) {
	cases := map[string]string{
		"audio/ogg; codecs=opus": ".ogg",
		"audio/mpeg":             ".mp3",
		"audio/mp4":              ".m4a",
		"audio/webm":             ".webm",
		"":                       ".ogg",
		"application/x-unknown":  ".ogg",
	}
	for mime, want := range cases {
		if got := audioExtension(normalizeMIME(mime)); got != want {
			t.Fatalf("audioExtension(%q) = %q, want %q", mime, got, want)
		}
	}
}
