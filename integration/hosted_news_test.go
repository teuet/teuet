package integration

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/testutil"
)

// TestHostWithItsOwnHomeWaitsForItsMember joins twice, as docs/L3.md says: the environment
// selects one home, and only `--home` of the hosting process names the home of the hosted member.
func TestHostWithItsOwnHomeWaitsForItsMember(t *testing.T) {
	t.Parallel()
	f := newM2FleetWithConfig(t, t.TempDir(), kernel.Config{})
	server := teamServer(t, api.Config{Service: f.l0, Clock: f.clock})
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
	check(t, os.WriteFile(filepath.Join(path, "tmux"), []byte("#!/bin/sh\n"), 0o700)) // a session that is up and says nothing
	node := host.startProcess("host", []string{"TEUET_HOME=" + other.home, "PATH=" + path + ":" + os.Getenv("PATH")},
		"node", "run", "--host-l3", "--heartbeat-interval", "100ms")
	host.watcherLog = node.logPath

	state := func(name string) string {
		data, err := os.ReadFile(filepath.Join(host.home, "node-state", name))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return string(data)
	}
	host.poll("the brief of the hosted member", func() bool { return strings.Contains(state("l3-brief-dave.json"), `"owner": "dave"`) })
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
