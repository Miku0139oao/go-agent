package auth

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// ErrNotLoggedIn reports that no credential is stored for a provider.
var ErrNotLoggedIn = errors.New("auth: not logged in")

// errNilStore is returned when a Store method is invoked without a store.
var errNilStore = errors.New("auth: nil credential store")

// defaultHTTPTimeout bounds a single token-endpoint request.
const defaultHTTPTimeout = 60 * time.Second

// Store manages credential files under one directory. It is safe for
// concurrent use; refreshes for the same credential file are serialised with a
// per-path mutex so parallel requests cannot race a refresh-token rotation,
// and a sentinel lock file extends that serialisation across processes that
// share one home directory (the gateway service and a CLI, for example).
type Store struct {
	dir    string
	client *http.Client
	now    func() time.Time
	// refreshed caches credentials this process rotated. When persisting a
	// rotated token fails (a locked file on Windows, a full disk), the cache
	// keeps the process usable and lets the next refresh reuse the rotated
	// refresh token instead of the stale one on disk.
	refreshed sync.Map // map[string]*Credential
	// tokenURLOverride redirects token exchanges during tests. Production
	// stores leave it nil and use the descriptor's endpoint.
	tokenURLOverride map[Provider]string
	// lockTimeout bounds how long a cross-process credential lock wait may
	// take. Zero selects credentialLockTimeout; tests shorten it.
	lockTimeout time.Duration
	// cloudCodeBaseOverride, userInfoURLOverride and resourceManagerURLOverride
	// redirect Google provisioning calls during tests.
	cloudCodeBaseOverride      string
	userInfoURLOverride        string
	resourceManagerURLOverride string
}

// NewStore returns a Store rooted at dir. An empty dir is allowed but all
// operations then fail with a clear error, so misconfiguration surfaces the
// first time credentials are touched rather than at startup.
func NewStore(dir string) *Store {
	trimmed := strings.TrimSpace(dir)
	if trimmed != "" {
		if abs, err := filepath.Abs(trimmed); err == nil {
			trimmed = abs
		}
	}
	return &Store{
		dir:    trimmed,
		client: &http.Client{Timeout: defaultHTTPTimeout},
		now:    time.Now,
	}
}

// Dir returns the credential directory.
func (s *Store) Dir() string { return s.dir }

// SetHTTPClient replaces the HTTP client used for token requests. Intended for
// tests and for callers that need custom proxy or timeout settings.
func (s *Store) SetHTTPClient(client *http.Client) {
	if client != nil {
		s.client = client
	}
}

// SetClock replaces the clock used for expiry decisions. Intended for tests.
func (s *Store) SetClock(now func() time.Time) {
	if now != nil {
		s.now = now
	}
}

// path maps a provider name to its credential file, rejecting unknown names.
func (s *Store) path(provider string) (string, error) {
	name := NormalizeProvider(provider)
	if name == "" {
		return "", unknownProviderError(provider)
	}
	if s.dir == "" {
		return "", errors.New("auth: credential directory is not configured")
	}
	return filepath.Join(s.dir, name+".json"), nil
}

// tokenURL returns the token endpoint to call for a descriptor, honouring a
// test override when set.
func (s *Store) tokenURL(desc Descriptor) string {
	if s != nil && s.tokenURLOverride != nil {
		if u := strings.TrimSpace(s.tokenURLOverride[desc.Name]); u != "" {
			return u
		}
	}
	return desc.TokenURL
}

// Load reads one provider's credential. It returns ErrNotLoggedIn when the
// file does not exist.
func (s *Store) Load(provider string) (*Credential, error) {
	path, err := s.path(provider)
	if err != nil {
		return nil, err
	}
	lock := lockFor(path)
	lock.Lock()
	defer lock.Unlock()
	return s.loadLocked(provider)
}

// loadLocked reads a credential; the caller must hold the path lock.
func (s *Store) loadLocked(provider string) (*Credential, error) {
	path, err := s.path(provider)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotLoggedIn
	}
	if err != nil {
		return nil, fmt.Errorf("auth: read %s: %w", path, err)
	}
	var cred Credential
	if err := json.Unmarshal(data, &cred); err != nil {
		return nil, fmt.Errorf("auth: parse %s: %w", path, err)
	}
	stored := NormalizeProvider(cred.Provider)
	if stored == "" {
		stored = NormalizeProvider(provider)
	}
	if stored != NormalizeProvider(provider) {
		return nil, fmt.Errorf("auth: %s belongs to provider %q, not %q", path, cred.Provider, provider)
	}
	cred.Provider = stored
	if strings.TrimSpace(cred.AccessToken) == "" {
		return nil, fmt.Errorf("auth: %s has no access token; run `go-agent login %s`", path, stored)
	}
	cred.registerSecrets()
	return &cred, nil
}

// Save atomically writes a credential: a 0600 temp file in the same directory
// is renamed over the target so a crash never leaves a truncated file.
func (s *Store) Save(cred *Credential) error {
	if cred == nil {
		return errors.New("auth: cannot save a nil credential")
	}
	provider := NormalizeProvider(cred.Provider)
	if provider == "" {
		return unknownProviderError(cred.Provider)
	}
	if strings.TrimSpace(cred.AccessToken) == "" {
		return errors.New("auth: refusing to save an empty access token")
	}
	path, err := s.path(provider)
	if err != nil {
		return err
	}
	cred.Provider = provider
	lock := lockFor(path)
	lock.Lock()
	defer lock.Unlock()
	// Writers take the same cross-process lock refreshes take, so a login in
	// one process cannot interleave with a rotation in another.
	release, err := s.lockCredentialFile(path)
	if err != nil {
		return err
	}
	defer release()
	if err := s.saveLocked(path, cred); err != nil {
		return err
	}
	// A fresh login supersedes any rotation this process could not persist.
	s.refreshed.Delete(path)
	return nil
}

// saveLocked writes the credential; the caller must hold the path lock.
func (s *Store) saveLocked(path string, cred *Credential) error {
	data, err := json.MarshalIndent(cred, "", "  ")
	if err != nil {
		return fmt.Errorf("auth: encode credential: %w", err)
	}
	data = append(data, '\n')
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("auth: create %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".auth-*.tmp")
	if err != nil {
		return fmt.Errorf("auth: create temp credential: %w", err)
	}
	tmpName := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmpName)
		}
	}()
	// CreateTemp already creates the file 0600 on Unix; on Windows the mode
	// bits are mostly ignored, so treat chmod as best-effort.
	_ = tmp.Chmod(0o600)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("auth: write credential: %w", err)
	}
	// Flush before the rename so a crash cannot leave a renamed-but-empty
	// credential behind.
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("auth: sync credential: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("auth: close credential: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("auth: replace %s: %w", path, err)
	}
	committed = true
	cred.registerSecrets()
	return nil
}

// Delete removes a provider's credential, returning ErrNotLoggedIn when there
// is nothing to remove.
func (s *Store) Delete(provider string) error {
	path, err := s.path(provider)
	if err != nil {
		return err
	}
	lock := lockFor(path)
	lock.Lock()
	defer lock.Unlock()
	release, err := s.lockCredentialFile(path)
	if err != nil {
		return err
	}
	defer release()
	if err := os.Remove(path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return ErrNotLoggedIn
		}
		return fmt.Errorf("auth: remove %s: %w", path, err)
	}
	s.refreshed.Delete(path)
	return nil
}

// List returns every readable credential, sorted by provider. Corrupt files are
// reported alongside the credentials that did load.
func (s *Store) List() ([]*Credential, error) {
	if s.dir == "" {
		return nil, errors.New("auth: credential directory is not configured")
	}
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("auth: list %s: %w", s.dir, err)
	}
	var creds []*Credential
	var errs []error
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		name := strings.TrimSuffix(entry.Name(), ".json")
		if NormalizeProvider(name) == "" {
			continue
		}
		cred, err := s.Load(name)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		creds = append(creds, cred)
	}
	sort.Slice(creds, func(i, j int) bool { return creds[i].Provider < creds[j].Provider })
	return creds, errors.Join(errs...)
}

// pathLocks serialises load-modify-save sequences per credential file.
var pathLocks sync.Map // map[string]*sync.Mutex

func lockFor(path string) *sync.Mutex {
	if mu, ok := pathLocks.Load(path); ok {
		return mu.(*sync.Mutex)
	}
	mu, _ := pathLocks.LoadOrStore(path, &sync.Mutex{})
	return mu.(*sync.Mutex)
}

// cachedCredential returns the unpersisted rotated credential for path, if any.
func (s *Store) cachedCredential(path string) *Credential {
	if v, ok := s.refreshed.Load(path); ok {
		if cred, ok := v.(*Credential); ok {
			return cred
		}
	}
	return nil
}

const (
	// credentialLockTimeout bounds how long a refresh waits for another
	// process holding the credential lock before reporting an error.
	credentialLockTimeout = 15 * time.Second
	// credentialLockStale is how old a lock file must be before a crashed
	// process's lock is removed.
	credentialLockStale = 2 * time.Minute
)

// lockCredentialFile acquires the cross-process credential lock, waiting at
// most the store's configured bound. The credential directory is created
// first (0700): a save to a fresh store must be able to lock before its own
// atomic-write path creates anything.
func (s *Store) lockCredentialFile(path string) (func(), error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("auth: create %s: %w", dir, err)
	}
	timeout := s.lockTimeout
	if timeout <= 0 {
		timeout = credentialLockTimeout
	}
	return lockCredentialFile(path, timeout)
}

// lockCredentialFile extends write and refresh serialisation across processes
// that share the credential directory (the gateway service and a CLI, for
// example) by creating a sentinel file next to the credential. The returned
// function removes the sentinel. A lock older than credentialLockStale is
// assumed to be left behind by a crashed process and removed.
func lockCredentialFile(path string, timeout time.Duration) (func(), error) {
	lockPath := path + ".lock"
	deadline := time.Now().Add(timeout)
	for {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			fmt.Fprintf(f, "%d %d\n", os.Getpid(), time.Now().Unix())
			_ = f.Close()
			return func() { _ = os.Remove(lockPath) }, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, fmt.Errorf("auth: create lock %s: %w", lockPath, err)
		}
		if info, statErr := os.Stat(lockPath); statErr == nil && time.Since(info.ModTime()) > credentialLockStale {
			_ = os.Remove(lockPath)
			continue
		}
		if !time.Now().Before(deadline) {
			return nil, fmt.Errorf("auth: timed out waiting for credential lock %s", lockPath)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
