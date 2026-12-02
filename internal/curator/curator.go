// Package curator runs the deterministic skills curator: it marks stale
// agent-created skills and archives unused ones, honouring user pin/lock
// protection and writing an audit trail. It composes internal/skills and
// internal/store without coupling them (skills stays store-free).
package curator

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Miku0139oao/go-agent/internal/skills"
	"github.com/Miku0139oao/go-agent/internal/store"
)

// Sentinel errors.
var (
	// ErrBusy reports that another curation pass holds the single-flight lock,
	// in this process or another one sharing the skills directory.
	ErrBusy = errors.New("curator: another curation pass is already running")
	// ErrClosed reports that the curator has been closed (its Store may already
	// be closed); no further passes may run.
	ErrClosed = errors.New("curator: closed")
)

// Action kinds reported by a pass.
const (
	ActionMarkStale     = "mark_stale"
	ActionArchive       = "archive"
	ActionClearStale    = "clear_stale"
	ActionArchiveFailed = "archive_failed"
)

// Trigger identifies what started a pass.
type Trigger string

// Triggers.
const (
	TriggerManual  Trigger = "manual"
	TriggerStartup Trigger = "startup"
	TriggerIdle    Trigger = "idle"
)

// Action is one observable change (or planned change during a dry run).
type Action struct {
	Skill string
	Kind  string
	// Detail is a human-readable note; for archive_failed it is the error.
	Detail string
	// Dest is the archive destination for a successful archive.
	Dest string
	// Ref is the reference time the decision was based on (last use, else
	// creation).
	Ref time.Time
	// UntilArchive is how long until an active skill would be archived
	// (mark_stale actions only), matching the existing CLI output.
	UntilArchive time.Duration
}

// Result summarises one pass.
type Result struct {
	Trigger       Trigger
	Checked       int
	MarkedStale   int
	Archived      int
	ClearedStale  int
	SkippedPinned int
	SkippedLocked int
	ArchiveFailed int
	Actions       []Action
	Errors        []string
}

// Options configures a Curator.
type Options struct {
	Store     *store.Store
	Loader    *skills.Loader
	SkillsDir string
	Now       func() time.Time
}

// RunOptions configures one pass.
type RunOptions struct {
	Trigger Trigger
	DryRun  bool
}

// Time constants.
const (
	// staleLockAfter is how old a cross-process sentinel may be before a pass
	// may take it over (the previous process crashed).
	staleLockAfter = 15 * time.Minute
	// lockFileName is the cross-process single-flight sentinel inside SkillsDir.
	lockFileName = ".curate.lock"
	// bookkeepingTimeout bounds the flag/audit writes that must survive a
	// cancelled pass after a directory rename already happened.
	bookkeepingTimeout = 5 * time.Second
	// summaryNames caps how many skipped names one audit summary lists.
	summaryNames = 10
)

// Curator runs deterministic curation passes. It owns its lifecycle state so
// Close can cancel an in-flight pass and wait for it to finish before the
// caller closes the Store.
type Curator struct {
	store     *store.Store
	loader    *skills.Loader
	skillsDir string
	now       func() time.Time

	// mu is the in-process single-flight lock (TryLock semantics).
	mu sync.Mutex

	// lifeMu guards closed and pairs with wg so Close cannot miss a pass that
	// is starting concurrently.
	lifeMu     sync.Mutex
	closed     bool
	baseCtx    context.Context
	baseCancel context.CancelFunc
	wg         sync.WaitGroup

	// testRunHook, when set, runs inside Run after the pass is counted in wg.
	// Tests use it to hold a pass open while Close is called.
	testRunHook func(ctx context.Context)
}

// New builds a Curator. Now defaults to time.Now.
func New(opts Options) *Curator {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	baseCtx, baseCancel := context.WithCancel(context.Background())
	return &Curator{
		store:      opts.Store,
		loader:     opts.Loader,
		skillsDir:  opts.SkillsDir,
		now:        now,
		baseCtx:    baseCtx,
		baseCancel: baseCancel,
	}
}

// Close cancels an in-flight pass, waits for it to finish (bounded by ctx) and
// removes this process's sentinel. After Close, Run returns ErrClosed. It must
// be called before the Store is closed.
func (c *Curator) Close(ctx context.Context) error {
	if c == nil {
		return nil
	}
	c.lifeMu.Lock()
	c.closed = true
	c.lifeMu.Unlock()
	c.baseCancel()

	done := make(chan struct{})
	go func() {
		c.wg.Wait()
		close(done)
	}()
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-done:
		if c.skillsDir != "" {
			c.releaseSentinel(filepath.Join(c.skillsDir, lockFileName))
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Run performs one curation pass. It returns ErrBusy when another pass holds
// the single-flight lock and ErrClosed after Close. Partial work is returned in
// Result even when errors occurred.
func (c *Curator) Run(ctx context.Context, opts RunOptions) (Result, error) {
	result := Result{Trigger: opts.Trigger}
	if result.Trigger == "" {
		result.Trigger = TriggerManual
	}
	if c == nil || c.store == nil || c.loader == nil {
		return result, errors.New("curator: no store or loader configured")
	}
	if strings.TrimSpace(c.skillsDir) == "" {
		return result, errors.New("curator: skills directory is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	// Lifecycle: pair the closed check with wg.Add so Close cannot return
	// while this pass is about to write to the store.
	c.lifeMu.Lock()
	if c.closed {
		c.lifeMu.Unlock()
		return result, ErrClosed
	}
	c.wg.Add(1)
	c.lifeMu.Unlock()
	defer c.wg.Done()

	// In-process single-flight.
	if !c.mu.TryLock() {
		return result, ErrBusy
	}
	defer c.mu.Unlock()

	// Cross-process sentinel.
	release, err := c.acquireSentinel()
	if err != nil {
		return result, err
	}
	defer release()

	// A Close cancels baseCtx, which must cancel this pass too.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(c.baseCtx, cancel)
	defer stop()

	if c.testRunHook != nil {
		c.testRunHook(ctx)
	}

	list, err := c.loader.List()
	if err != nil {
		result.Errors = append(result.Errors, fmt.Sprintf("list skills: %v", err))
		return result, err
	}
	usages, err := c.store.ListSkillUsage(ctx)
	if err != nil {
		result.Errors = append(result.Errors, fmt.Sprintf("list skill usage: %v", err))
		return result, err
	}
	byName := make(map[string]*store.SkillUsage, len(usages))
	for _, u := range usages {
		byName[u.Name] = u
	}

	now := c.now()
	listed := make(map[string]struct{}, len(list))
	var pinnedNames, lockedNames []string
	for _, meta := range list {
		if meta.Source != "primary" {
			continue
		}
		result.Checked++
		u := byName[meta.Name]
		if u == nil || u.Archived {
			continue
		}
		listed[meta.Name] = struct{}{}
		if u.Pinned {
			result.SkippedPinned++
			pinnedNames = append(pinnedNames, meta.Name)
			continue
		}
		if u.Locked {
			result.SkippedLocked++
			lockedNames = append(lockedNames, meta.Name)
			continue
		}
		if err := ctx.Err(); err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("cancelled: %v", err))
			break
		}
		stale, archive := skills.EvaluateUsage(now, u.CreatedAt, u.LastUsedAt, u.Origin)
		ref := u.CreatedAt
		if u.LastUsedAt != nil && !u.LastUsedAt.IsZero() {
			ref = *u.LastUsedAt
		}
		switch {
		case archive:
			if opts.DryRun {
				result.Archived++
				result.Actions = append(result.Actions, Action{
					Skill: meta.Name, Kind: ActionArchive, Ref: ref,
					Detail: "unused since " + ref.Format("2006-01-02"),
				})
				continue
			}
			dest, aerr := skills.ArchiveSkill(c.skillsDir, meta.Dir)
			if aerr != nil {
				result.ArchiveFailed++
				result.Actions = append(result.Actions, Action{
					Skill: meta.Name, Kind: ActionArchiveFailed, Detail: aerr.Error(),
				})
				result.Errors = append(result.Errors, fmt.Sprintf("archive %s: %v", meta.Name, aerr))
				if auditErr := c.bookkeep(func(ctx context.Context) error {
					return c.store.RecordSkillAudit(ctx, meta.Name, store.SkillAuditCuratorArchiveFail, aerr.Error())
				}); auditErr != nil {
					result.Errors = append(result.Errors, fmt.Sprintf("audit %s: %v", meta.Name, auditErr))
				}
				continue
			}
			result.Archived++
			result.Actions = append(result.Actions, Action{
				Skill: meta.Name, Kind: ActionArchive, Dest: dest, Ref: ref,
				Detail: "unused since " + ref.Format("2006-01-02"),
			})
			// A rename that succeeded must never be left without its flags and
			// audit row, even if the pass is cancelled right now.
			detail := fmt.Sprintf("unused since %s -> %s", ref.Format("2006-01-02"), dest)
			if err := c.bookkeep(func(ctx context.Context) error {
				return c.store.SetSkillFlags(ctx, meta.Name, false, true)
			}); err != nil {
				result.Errors = append(result.Errors, fmt.Sprintf("record archive %s: %v", meta.Name, err))
			}
			if err := c.bookkeep(func(ctx context.Context) error {
				return c.store.RecordSkillAudit(ctx, meta.Name, store.SkillAuditCuratorArchive, detail)
			}); err != nil {
				result.Errors = append(result.Errors, fmt.Sprintf("audit %s: %v", meta.Name, err))
			}
		case stale:
			result.MarkedStale++
			result.Actions = append(result.Actions, Action{
				Skill: meta.Name, Kind: ActionMarkStale, Ref: ref,
				UntilArchive: (skills.ArchiveAfter - now.Sub(ref)).Round(24 * time.Hour),
				Detail:       "unused since " + ref.Format("2006-01-02"),
			})
			if opts.DryRun {
				continue
			}
			if err := c.store.SetSkillFlags(ctx, meta.Name, true, false); err != nil {
				result.Errors = append(result.Errors, fmt.Sprintf("mark stale %s: %v", meta.Name, err))
			}
			if err := c.store.RecordSkillAudit(ctx, meta.Name, store.SkillAuditCuratorMarkStale,
				"unused since "+ref.Format("2006-01-02")); err != nil {
				result.Errors = append(result.Errors, fmt.Sprintf("audit %s: %v", meta.Name, err))
			}
		}
	}

	// Clear stale marks from skills that were used again (or are gone).
	// Protection wins: a pinned/locked row is never mutated. Iterate usages
	// (ordered by name) rather than the map so output is deterministic.
	for _, u := range usages {
		if !u.Stale || u.Archived {
			continue
		}
		if _, ok := listed[u.Name]; !ok {
			continue
		}
		if u.Pinned || u.Locked {
			continue
		}
		if err := ctx.Err(); err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("cancelled: %v", err))
			break
		}
		stale, _ := skills.EvaluateUsage(now, u.CreatedAt, u.LastUsedAt, u.Origin)
		if stale {
			continue
		}
		result.ClearedStale++
		result.Actions = append(result.Actions, Action{Skill: u.Name, Kind: ActionClearStale})
		if opts.DryRun {
			continue
		}
		if err := c.store.SetSkillFlags(ctx, u.Name, false, false); err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("clear stale %s: %v", u.Name, err))
		}
		if err := c.store.RecordSkillAudit(ctx, u.Name, store.SkillAuditCuratorClearStale, ""); err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("audit %s: %v", u.Name, err))
		}
	}

	if !opts.DryRun {
		detail := fmt.Sprintf(
			"trigger=%s checked=%d stale=%d archived=%d cleared=%d skipped_pinned=%d(%s) skipped_locked=%d(%s)",
			result.Trigger, result.Checked, result.MarkedStale, result.Archived, result.ClearedStale,
			result.SkippedPinned, capNames(pinnedNames), result.SkippedLocked, capNames(lockedNames))
		if err := c.store.RecordSkillAudit(ctx, "", store.SkillAuditCuratorRun, detail); err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("audit run summary: %v", err))
		}
	}
	return result, nil
}

// bookkeep runs a post-rename store write on a detached-but-bounded context so
// a quit/interrupt cannot leave a renamed skill without its flags or audit row.
func (c *Curator) bookkeep(fn func(ctx context.Context) error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.baseCtx), bookkeepingTimeout)
	defer cancel()
	return fn(ctx)
}

// capNames joins at most summaryNames names for a run-summary audit row.
func capNames(names []string) string {
	if len(names) > summaryNames {
		names = names[:summaryNames]
	}
	return strings.Join(names, ",")
}

// acquireSentinel takes the cross-process single-flight lock. A sentinel older
// than staleLockAfter is taken over by rename (never by a bare remove, so two
// takers cannot both proceed and a slow owner cannot delete a successor's
// lock).
func (c *Curator) acquireSentinel() (func(), error) {
	if err := os.MkdirAll(c.skillsDir, 0o755); err != nil {
		return nil, fmt.Errorf("curator: create skills dir: %w", err)
	}
	lockPath := filepath.Join(c.skillsDir, lockFileName)
	for attempt := 0; attempt < 2; attempt++ {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_, werr := fmt.Fprintf(f, "%d %d\n", os.Getpid(), c.now().Unix())
			cerr := f.Close()
			if werr != nil || cerr != nil {
				_ = os.Remove(lockPath)
				if werr == nil {
					werr = cerr
				}
				return nil, fmt.Errorf("curator: write lock: %w", werr)
			}
			return func() { c.releaseSentinel(lockPath) }, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, fmt.Errorf("curator: create lock: %w", err)
		}
		info, statErr := os.Stat(lockPath)
		if statErr != nil {
			if errors.Is(statErr, fs.ErrNotExist) {
				continue // the owner just released; retry the create
			}
			return nil, fmt.Errorf("curator: stat lock: %w", statErr)
		}
		if c.now().Sub(info.ModTime()) < staleLockAfter {
			return nil, ErrBusy
		}
		stalePath := fmt.Sprintf("%s.stale.%d", lockPath, os.Getpid())
		if rerr := os.Rename(lockPath, stalePath); rerr != nil {
			if errors.Is(rerr, fs.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("curator: take over stale lock: %w", rerr)
		}
		_ = os.Remove(stalePath)
	}
	return nil, ErrBusy
}

// releaseSentinel removes the sentinel only when it still carries this
// process's pid, so a slow pass cannot delete a successor's lock.
func (c *Curator) releaseSentinel(lockPath string) {
	data, err := os.ReadFile(lockPath)
	if err != nil {
		return
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return
	}
	pid, err := strconv.Atoi(fields[0])
	if err != nil || pid != os.Getpid() {
		return
	}
	_ = os.Remove(lockPath)
}
