package nodeagent

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestTmuxServerAbsent(t *testing.T) {
	for _, tc := range []struct {
		message string
		absent  bool
	}{
		{"no server running on /socket", true},
		{"error connecting to /socket (No such file or directory)", true},
		{"server exited unexpectedly", true},
		{"lost server", true},
		{"error connecting to /socket (Permission denied)", false},
	} {
		if got := tmuxServerAbsent(tc.message); got != tc.absent {
			t.Errorf("tmuxServerAbsent(%q) = %t, want %t", tc.message, got, tc.absent)
		}
	}
}

func TestInspectHostedProcessRetriesMissingAuthority(t *testing.T) {
	stateDir := "state"
	path := filepath.Join(stateDir, "l3-session-123")
	started := "sleep 60 TEUET_L3_SESSION=" + path + " TEUET_HOST_L3_MEMBER=alice"
	for _, tc := range []struct {
		name     string
		alive    bool
		next     string
		cancelIn time.Duration
		calls    int
		wantPath string
		wantErr  error
	}{
		{name: "environment appears", alive: true, next: started, calls: 2, wantPath: path},
		{name: "foreign process", alive: true, next: "sleep 60", calls: 2},
		{name: "process gone", calls: 1},
		{name: "caller cancels", alive: true, cancelIn: time.Millisecond, calls: 1, wantErr: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.cancelIn != 0 {
					defer time.AfterFunc(tc.cancelIn, cancel).Stop()
				}
				start := time.Now()
				calls := 0
				got, err := inspectHostedProcess(ctx, stateDir, "alice", func(context.Context) ([]byte, error) {
					calls++
					if calls == 1 {
						return []byte("sleep 60"), nil
					}
					return []byte(tc.next), nil
				}, func() bool { return tc.alive })
				if got != tc.wantPath || !errors.Is(err, tc.wantErr) {
					t.Fatalf("authority = %q, %v, want %q, %v", got, err, tc.wantPath, tc.wantErr)
				}
				if calls != tc.calls {
					t.Errorf("made %d inspections, want %d", calls, tc.calls)
				}
				if calls == 2 && !time.Now().After(start) {
					t.Error("retried without pausing")
				}
			})
		})
	}
}

func TestHostedProcessAuthority(t *testing.T) {
	stateDir := "state with é and '"
	path := filepath.Join(stateDir, "l3-session-123")
	shell := "bash -lc " + hostedEnvironment("alice", path) + "exec sleep 60"
	env := "sleep 60 TEUET_L3_SESSION=" + path + " TEUET_HOST_L3_MEMBER=alice"
	for _, tc := range []struct {
		name, command string
		member        domain.ID
		path          string
	}{
		{"login shell", shell, "alice", path},
		{"foreign login shell", shell, "bob", ""},
		{"started runtime", env, "alice", path},
		{"foreign runtime", env, "bob", ""},
		{"member prefix", env + "2", "alice", ""},
		{"quoted path in other arguments", "sh -c " + hostedEnvironment("alice", path) + "exec sleep 60", "alice", ""},
		{"path without member", "sleep 60 TEUET_L3_SESSION=" + path, "alice", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseHostedProcess(tc.command, stateDir, tc.member); got != tc.path {
				t.Errorf("path=%q, want %q", got, tc.path)
			}
		})
	}
}
