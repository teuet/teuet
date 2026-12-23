package integration

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
)

// TestWallCapOverHTTP creates an item with a wall cap over HTTP and lets a joined node process work
// on it: the node reads the lease, and the cap stops a run that would not end by itself.
func TestWallCapOverHTTP(t *testing.T) {
	_, objects := newFixtureS3(t)
	f := newM2FleetWithConfig(t, t.TempDir(), kernel.Config{CAS: objects})
	g := newGitRepo(t)
	g.commit("Starting point")
	repo := f.registerRepo(g)
	// The commit of a run never returns. Qualification commits with another message.
	git, err := exec.LookPath("git")
	check(t, err)
	tools := t.TempDir()
	check(t, os.WriteFile(filepath.Join(tools, "git"),
		[]byte("#!/bin/sh\ncase \"$*\" in *'commit -m fake delivery'*) exec sleep 600;; esac\nexec '"+git+"' \"$@\"\n"), 0o700))

	const member, nodeID domain.ID = "alice", "node-alice"
	issueTeamToken(t, f.l0, owner, member, "invite-fixture", domain.TokenScope{InviteOnly: true})
	server := teamServer(t, api.Config{Service: f.l0, CAS: objects, Clock: f.clock})
	bin, err := buildTeuet()
	check(t, err)
	p := &cliFixture{t: t, bin: bin, home: filepath.Join(t.TempDir(), "home")}
	invite := filepath.Join(t.TempDir(), "invite.token")
	check(t, os.WriteFile(invite, []byte("invite-fixture\n"), 0o600))
	runtime := fakeRuntimeJSON(t, m1Runtime, "alice-pool", fixtureModels(domain.TierLow, domain.TierMid, domain.TierHigh))
	p.run("join", server.URL, "--token-file", invite, "--member", string(member),
		"--node", string(nodeID), "--runtime", runtime, "--repo", string(repo.ID)+"="+g.root)

	created := decodeJSON[domain.Dossier](t, p.runJSON("dossier", "add", "--kr", string(f.keyResult), "--goal", "Stop at the cap", "--repo-target", `{"repo_id":"`+string(repo.ID)+`"}`,
		"--check", `{"id":"done","kind":"human","spec":"done","required":true}`, "--title", "Cap", "--tag", "go", "--task-type", "feature",
		"--complexity", "S", "--tokens-cap", "1000000", "--cost-cap", "5.5", "--wall-cap", "2s", "--min-model-tier", "low", "--capability", m1Runtime))
	d := f.dossier(created.ID)
	if d.Budget.WallCap == nil || *d.Budget.WallCap != 2*time.Second {
		t.Fatalf("wall cap = %v, want 2s", d.Budget.WallCap)
	}

	node := p.startProcess("node-alice", []string{"PATH=" + tools + ":" + os.Getenv("PATH")}, "node", "run", "--heartbeat-interval", "100ms", "--poll-interval", "50ms")
	p.watcherLog = node.logPath
	p.poll("the cap to stop the run", 45*time.Second, func() bool {
		f.sweep()
		for _, run := range f.runs(d.ID) {
			if run.Role == domain.RunWorker && run.Outcome != nil {
				equal(t, "node of the run", run.NodeID, nodeID)
				equal(t, "outcome", *run.Outcome, domain.RunFailed)
				return true
			}
		}
		return false
	})
	node.stop()
	for _, row := range f.audit() {
		for _, change := range row.Detail.Changes {
			if change.Field == domain.ReceiptErrorMessageField && strings.Contains(string(change.After), "run_wall_exceeded: run exceeded its 2s wall budget") {
				return
			}
		}
	}
	t.Fatal("the run did not end at its wall cap")
}
