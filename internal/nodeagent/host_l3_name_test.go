package nodeagent

import (
	"strings"
	"testing"
)

// tmux rewrites ':' and '.' in session names, so a name containing them never matches
// has-session/kill-session and the supervisor restarts the session every heartbeat.
func TestHostedL3TmuxNameIsTmuxSafe(t *testing.T) {
	if name := tmuxWindowName("alice"); strings.ContainsAny(name, ":.") {
		t.Fatalf("tmux session name %q contains ':' or '.'", name)
	}
}
