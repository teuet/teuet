package nodeagent

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestWaitHostedProcessAuthority(t *testing.T) {
	stateDir := "state"
	path := filepath.Join(stateDir, "l3-session-123")
	started := "sleep 60 TEUET_L3_SESSION=" + path + " TEUET_HOST_L3_MEMBER=alice"
	for _, tc := range []struct {
		name     string
		next     string
		cancelIn time.Duration
		wantTime time.Duration
		wantPath string
		wantErr  error
	}{
		{name: "starts", next: started, wantTime: 50 * time.Millisecond, wantPath: path},
		{name: "never starts", next: "[bash]", wantTime: 3 * time.Second, wantErr: context.DeadlineExceeded},
		{name: "caller cancels", cancelIn: time.Millisecond, wantTime: time.Millisecond, wantErr: context.Canceled},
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
				got, err := waitHostedProcessAuthority(ctx, stateDir, "alice", func(context.Context) ([]byte, error) {
					calls++
					if calls == 1 {
						return []byte("tmux: server"), nil
					}
					return []byte(tc.next), nil
				})
				if got != tc.wantPath || !errors.Is(err, tc.wantErr) {
					t.Fatalf("authority = %q, %v, want %q, %v", got, err, tc.wantPath, tc.wantErr)
				}
				if err != nil && !strings.Contains(err.Error(), "teuet-l3-alice") {
					t.Errorf("error omits session name: %v", err)
				}
				if elapsed := time.Since(start); elapsed != tc.wantTime || (calls > 1) != (tc.cancelIn == 0) {
					t.Errorf("made %d inspections in %v, want elapsed time %v", calls, elapsed, tc.wantTime)
				}
			})
		})
	}
}

func TestHostedProcessAuthority(t *testing.T) {
	stateDir := "state with é and '"
	path := filepath.Join(stateDir, "l3-session-123")
	shell := "bash -lc " + hostedEnvironment("alice", path) + "exec sleep 60"
	forked := "tmux -f /dev/null new-session -d -s teuet-l3-alice " + shell
	env := "sleep 60 TEUET_L3_SESSION=" + path + " TEUET_HOST_L3_MEMBER=alice"
	for _, tc := range []struct {
		name, command string
		member        domain.ID
		path          string
		starting      bool
	}{
		{"forked foreign pane", forked, "bob", "", true},
		{"forked own pane", forked, "alice", "", true},
		{"forked with executable path", "/usr/bin/" + forked, "alice", "", true},
		{"forked with server title", "tmux: server " + env, "alice", "", true},
		{"during exec", "[bash]", "alice", "", true},
		{"during exec with environment", "[tmux: server] " + env, "alice", "", true},
		{"login shell", shell, "alice", path, false},
		{"foreign login shell", shell, "bob", "", false},
		{"started runtime", env, "alice", path, false},
		{"foreign runtime", env, "bob", "", false},
		{"member prefix", env + "2", "alice", "", false},
		{"quoted path in other arguments", "sh -c " + hostedEnvironment("alice", path) + "exec sleep 60", "alice", "", false},
		{"path without member", "sleep 60 TEUET_L3_SESSION=" + path, "alice", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, starting := parseHostedProcess(tc.command, stateDir, tc.member)
			if got != tc.path || starting != tc.starting {
				t.Errorf("path=%q, starting=%t, want path=%q, starting=%t", got, starting, tc.path, tc.starting)
			}
		})
	}
}
