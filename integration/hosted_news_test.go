package integration

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/testutil"
)

type hostedBriefFailure struct {
	kernel.Service
	fail      atomic.Bool
	heartbeat chan struct{}
}

func (s *hostedBriefFailure) Heartbeat(ctx context.Context, actor domain.Principal, req kernel.HeartbeatRequest) (kernel.HeartbeatResult, error) {
	result, err := s.Service.Heartbeat(ctx, actor, req)
	if err == nil && req.NodeID == "dave-node" && !req.Hosting {
		select {
		case s.heartbeat <- struct{}{}:
		default:
		}
	}
	return result, err
}

func (s *hostedBriefFailure) L3Brief(ctx context.Context, actor domain.Principal, member domain.ID) (domain.L3Brief, error) {
	if s.fail.Load() && member == "dave" {
		return domain.L3Brief{}, kernel.ErrForbidden
	}
	return s.Service.L3Brief(ctx, actor, member)
}

// TestHostWithItsOwnHomeWaitsForItsMember joins twice, as docs/L3.md says: the environment
// selects one home, and only `--home` of the hosting process names the home of the hosted member.
func TestHostWithItsOwnHomeWaitsForItsMember(t *testing.T) {
	t.Parallel()
	f := newM2FleetWithConfig(t, t.TempDir(), kernel.Config{})
	service := &hostedBriefFailure{Service: f.l0, heartbeat: make(chan struct{}, 1)}
	service.fail.Store(true)
	server := teamServer(t, api.Config{Service: service, Clock: f.clock})
	t.Cleanup(server.CloseClientConnections) // a wait of the killed host may still be open
	bin, err := buildTeuet()
	check(t, err)
	join := func(member domain.ID) *cliFixture {
		raw := "invite-" + string(member)
		issueTeamToken(t, f.l0, owner, member, raw, domain.TokenScope{InviteOnly: true})
		p := &cliFixture{t: t, bin: bin, home: filepath.Join(testutil.SocketDir(t), "home")}
		p.run("join", server.URL, "--no-service", "--token-file", writeJoinInput(t, raw), "--member", string(member),
			"--node", string(member)+"-node", "--runtime", fakeRuntimeJSON(t, m1Runtime, string(member)+"-pool", fixtureModels(domain.TierLow)))
		return p
	}
	other, host := join("carol"), join("dave")
	check(t, os.WriteFile(filepath.Join(host.home, "node.json"), []byte(`{"host_l3":{"member":"dave","runtime":"claude"}}`), 0o600))

	path := t.TempDir()
	check(t, os.Symlink(bin, filepath.Join(path, "teuet")))
	launched := filepath.Join(path, "launched")
	check(t, os.WriteFile(filepath.Join(path, "tmux"), []byte("#!/bin/sh\nif [ \"$1\" = new-session ]; then touch \"$LAUNCHED\"; fi\n"), 0o700))
	node := host.startProcess("host", []string{"TEUET_HOME=" + other.home, "PATH=" + path + ":" + os.Getenv("PATH"), "LAUNCHED=" + launched},
		"node", "run", "--host-l3", "--heartbeat-interval", "100ms")
	host.watcherLog = node.logPath

	state := func(name string) string {
		data, err := os.ReadFile(filepath.Join(host.home, "node-state", name))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return string(data)
	}
	select {
	case <-service.heartbeat:
	case <-time.After(testutil.WaitTimeout):
		t.Fatal("host did not send its first heartbeat after registration")
	}
	_, err = os.Stat(launched)
	check(t, err)
	missing := decodeJSON[struct {
		Reason string `json:"brief_unavailable"`
	}](t, []byte(state("l3-brief-dave.json")))
	if !strings.Contains(missing.Reason, kernel.ErrForbidden.Error()) {
		t.Fatalf("unexpected reason in the fallback brief: %q", missing.Reason)
	}
	problem := "the session has no brief: " + missing.Reason
	for _, status := range []struct {
		args []string
		want string
	}{
		{[]string{"l3", "status", "--text"}, "problem: " + problem},
		{[]string{"status", "--text"}, "warning: supervisor of dave on node dave-node: " + problem},
	} {
		if out := string(host.run(status.args...)); !strings.Contains(out, status.want+"\n") {
			t.Errorf("teuet %v = %q, want a line with %q", status.args, out, status.want)
		}
	}
	if t.Failed() {
		return
	}
	service.fail.Store(false)
	host.poll("the brief of the hosted member", func() bool { return strings.Contains(state("l3-brief-dave.json"), `"owner": "dave"`) })
	host.poll("the brief failure to clear from both status commands", func() bool {
		return !strings.Contains(string(host.run("l3", "status", "--text")), "\nproblem: ") &&
			!strings.Contains(string(host.run("status", "--text")), "warning: supervisor of dave on node dave-node:")
	})
	other.run("say", "--to", "carol", "Not for the host")
	other.run("say", "--to", "dave", "Hold the release")
	host.poll("the word to the hosted member", func() bool { return strings.Contains(state("l3-news-dave.json"), "Hold the release") })
	if news := state("l3-news-dave.json"); strings.Contains(news, "Not for the host") {
		t.Fatalf("the host watches another inbox: %s", news)
	}

	// The host takes this answer for an empty journal.
	if _, stderr, err := host.invoke("l3", "journal", "show"); err == nil || !strings.Contains(stderr, "(current version is 0)") {
		t.Fatalf("missing journal: %v, %q", err, stderr)
	}
}
