// Package notify keeps the small node-local record a `teuet deadman` check uses to remember a
// sustained L0 outage across ticks. It is the node's own memory, not L0's: nothing here ever
// writes to the ledger (SPEC §1.3 K1), so every node running its own check is an independent
// peer with no new server and no new entity.
package notify

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// OutageState is read before and written after every deadman check. Zero value means no
// outage is in progress.
type OutageState struct {
	// UnreachableSince is when the current run of consecutive failures began. Nil means the
	// last check reached the L0 API.
	UnreachableSince *time.Time `json:"unreachable_since,omitempty"`
	// AlertedSince marks the UnreachableSince of the outage already paged, so a sustained
	// outage pages exactly once no matter how many later ticks still fail, and a new outage
	// (a later UnreachableSince) can page again (SPEC: keyed by outage start).
	AlertedSince *time.Time `json:"alerted_since,omitempty"`
}

// alerted reports whether the current outage already paged.
func (s OutageState) alerted() bool {
	return s.AlertedSince != nil && s.UnreachableSince != nil && s.AlertedSince.Equal(*s.UnreachableSince)
}

// LoadOutageState reads the state file at path, treating a missing or corrupt file as no
// outage in progress rather than an error: a deadman check must never block on its own memory.
func LoadOutageState(path string) (OutageState, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return OutageState{}, nil
	}
	if err != nil {
		return OutageState{}, err
	}
	var s OutageState
	if json.Unmarshal(data, &s) != nil {
		return OutageState{}, nil
	}
	return s, nil
}

// SaveOutageState writes the state file atomically.
func SaveOutageState(path string, s OutageState) error {
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// OutageAlarm advances state for one check's reachability result and reports whether this tick
// should page: once per outage, only once sustained unreachability reaches maxUnreachable, and
// never on recovery. Call Save after acting on an Alarm to persist the transition.
type OutageAlarm struct {
	Fire  bool
	Since time.Time
	State OutageState
}

// EvaluateOutage folds one check's result into the prior state (SPEC §7.4 pattern: node-local
// dead-man alarm, read-only toward L0).
func EvaluateOutage(prior OutageState, reachable bool, now time.Time, maxUnreachable time.Duration) OutageAlarm {
	if reachable {
		return OutageAlarm{State: OutageState{}}
	}
	since := prior.UnreachableSince
	if since == nil {
		since = &now
	}
	next := OutageState{UnreachableSince: since, AlertedSince: prior.AlertedSince}
	if prior.alerted() || now.Sub(*since) < maxUnreachable {
		return OutageAlarm{State: next, Since: *since}
	}
	next.AlertedSince = since
	return OutageAlarm{Fire: true, Since: *since, State: next}
}
