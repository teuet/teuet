package nodeagent

import (
	"path/filepath"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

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
