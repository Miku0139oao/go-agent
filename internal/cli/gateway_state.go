package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"syscall"
	"time"
)

// gatewayStateFileName is the runtime state file the gateway atomically
// updates in the base home; `gateway status` (a separate process) reads it
// and reports staleness (§4.8). It exists only while profile routing is
// configured.
const gatewayStateFileName = "gateway-state.json"

// gatewayStateStaleAfter bounds how old the state file may be before
// `gateway status` calls it stale even though the pid is alive: the running
// gateway refreshes the file on every profile lifecycle event and on its
// 60-second maintenance tick.
const gatewayStateStaleAfter = 5 * time.Minute

// gatewayStateFile is the JSON shape of gateway-state.json.
type gatewayStateFile struct {
	PID                int                   `json:"pid"`
	StartedAt          time.Time             `json:"started_at"`
	Routes             int                   `json:"routes"`
	Loaded             []gatewayProfileState `json:"loaded"`
	Failed             []gatewayProfileState `json:"failed"`
	IdleTimeoutMinutes int                   `json:"idle_timeout_minutes"`
}

// gatewayProfileState describes one profile in the state file.
type gatewayProfileState struct {
	Name     string    `json:"name"`
	Home     string    `json:"home"`
	State    string    `json:"state"`
	LastUsed time.Time `json:"last_used,omitempty"`
	Error    string    `json:"error,omitempty"`
}

// writeGatewayState atomically writes the state file (0600): a reader never
// sees a partial document, and the file is private to the operator.
func writeGatewayState(path string, state gatewayStateFile) error {
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".gateway-state-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if werr == nil && cerr != nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Chmod(tmpName, 0o600)
	}
	if werr == nil {
		werr = os.Rename(tmpName, path)
	}
	if werr != nil {
		_ = os.Remove(tmpName)
	}
	return werr
}

// readGatewayState loads the state file from a base home.
func readGatewayState(baseHome string) (gatewayStateFile, time.Time, error) {
	path := filepath.Join(baseHome, gatewayStateFileName)
	info, err := os.Stat(path)
	if err != nil {
		return gatewayStateFile{}, time.Time{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return gatewayStateFile{}, time.Time{}, err
	}
	var state gatewayStateFile
	if err := json.Unmarshal(data, &state); err != nil {
		return gatewayStateFile{}, time.Time{}, fmt.Errorf("parse %s: %w", path, err)
	}
	return state, info.ModTime(), nil
}

// processAlive reports whether pid names a live process, best effort. On
// Windows the answer comes from os.FindProcess (which opens the process);
// elsewhere from signal 0.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	if runtime.GOOS == "windows" {
		return true
	}
	return proc.Signal(syscall.Signal(0)) == nil
}

// sortedProfileStates orders profile entries by name for stable output.
func sortedProfileStates(states []gatewayProfileState) {
	sort.Slice(states, func(i, j int) bool { return states[i].Name < states[j].Name })
}
