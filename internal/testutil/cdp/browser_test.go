//go:build unix

package cdp

import "testing"

// TestWaitTimeoutToleratesLoadedHosts guards against the shared wait deadline
// regressing to a value too short for a worker host running several test
// suites at once. It needs no Chromium: it only inspects the exported
// package-level value that Wait (and its callers WaitSelector, Click, and
// navigate) use for every polling wait.
func TestWaitTimeoutToleratesLoadedHosts(t *testing.T) {
	const minTimeout = 30
	if WaitTimeout.Seconds() < minTimeout {
		t.Fatalf("WaitTimeout = %s, want at least %ds so waits tolerate a loaded host", WaitTimeout, minTimeout)
	}
}
