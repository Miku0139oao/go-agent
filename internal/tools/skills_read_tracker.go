package tools

import (
	"strings"
	"sync"
)

// SkillReadTracker records which skill files an unattended reviewer has loaded
// during its current pass, so skill_manage can enforce read-before-write.
// BackgroundReviewer resets it at the start of every review pass.
type SkillReadTracker struct {
	mu   sync.Mutex
	read map[string]struct{}
}

// NewSkillReadTracker returns an empty tracker.
func NewSkillReadTracker() *SkillReadTracker {
	return &SkillReadTracker{read: make(map[string]struct{})}
}

func skillReadKey(name, file string) string {
	file = strings.ReplaceAll(strings.TrimSpace(file), "\\", "/")
	file = strings.TrimPrefix(file, "./")
	return name + "\x00" + file
}

// Record marks name/file as loaded this pass. An empty file means SKILL.md.
func (t *SkillReadTracker) Record(name, file string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.read[skillReadKey(name, file)] = struct{}{}
	t.mu.Unlock()
}

// Has reports whether name/file was loaded this pass.
func (t *SkillReadTracker) Has(name, file string) bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	_, ok := t.read[skillReadKey(name, file)]
	t.mu.Unlock()
	return ok
}

// Reset clears the record for a fresh review pass.
func (t *SkillReadTracker) Reset() {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.read = make(map[string]struct{})
	t.mu.Unlock()
}
