package integration

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
)

// TestDisjointMergesLandInTurn exercises the real node merge path on a Go module where five
// ready deliveries touch different files in the same package and a sixth conflicts with main.
// No second merge can lease during publication. Each replay is tested once in a
// verifier, and the conflicting delivery goes back to its worker.
func TestDisjointMergesLandInTurn(t *testing.T) {
	t.Parallel()
	f := newFleet(t)
	f.setCap(1000)
	cas := t.TempDir()
	marker := filepath.Join(t.TempDir(), "combined-runs")

	g := newGitRepo(t)
	writeRepoFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(g.root, rel)
		check(t, os.MkdirAll(filepath.Dir(full), 0o755))
		check(t, os.WriteFile(full, []byte(content), 0o644))
	}
	writeRepoFile("go.mod", "module example.invalid/turn\n\ngo 1.21\n")
	writeRepoFile("pkg/shared.go", "package pkg\n\nconst Base = \"v0\"\n")
	writeRepoFile("pkg/shared_test.go", fmt.Sprintf(`package pkg

import (
	"os"
	"testing"
)

func init() {
	f, _ := os.OpenFile(%q, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	_, _ = f.WriteString("run\n")
	_ = f.Close()
}

func TestShared(t *testing.T) {
	if Base == "" {
		t.Fatal("empty base")
	}
}
`, marker))
	g.run("add", ".")
	g.run("commit", "-m", "initial module")
	base := g.run("rev-parse", "HEAD")

	// Cut five disjoint deliveries and a sixth conflicting delivery all from base.
	type deliverySpec struct {
		name string
		file string
		body string
		oid  string
		item domain.Dossier
	}
	specs := []deliverySpec{
		{name: "alice-1", file: "pkg/alice_1.go", body: "package pkg\n\nconst Alice1 = 1\n"},
		{name: "alice-2", file: "pkg/alice_2.go", body: "package pkg\n\nconst Alice2 = 2\n"},
		{name: "alice-3", file: "pkg/alice_3.go", body: "package pkg\n\nconst Alice3 = 3\n"},
		{name: "bob-1", file: "pkg/bob_1.go", body: "package pkg\n\nconst Bob1 = 1\n"},
		{name: "bob-2", file: "pkg/bob_2.go", body: "package pkg\n\nconst Bob2 = 2\n"},
		{name: "bob-conflict", file: "pkg/shared.go", body: "package pkg\n\nconst Base = \"conflict\"\n"},
	}
	for i := range specs {
		branch := "fleet/" + specs[i].name
		g.run("checkout", "-b", branch, base)
		writeRepoFile(specs[i].file, specs[i].body)
		g.run("add", ".")
		g.run("commit", "-m", "add "+specs[i].name)
		specs[i].oid = g.run("rev-parse", "HEAD")
	}
	// Advance main on pkg/shared.go so every delivery must replay onto main, runs the combined
	// test on pkg, and the sixth conflicts on pkg/shared.go.
	g.run("checkout", "main")
	writeRepoFile("pkg/shared.go", "package pkg\n\nconst Base = \"v1\"\n")
	g.run("add", ".")
	g.run("commit", "-m", "advance main on shared")

	repo := f.registerRepo(g)
	node := f.registerNode("node-alice", []domain.ID{repo.ID})
	peer := f.registerNode("node-bob", []domain.ID{repo.ID})
	for _, id := range []domain.ID{node.ID, peer.ID} {
		f.reportProbe(id, "pool-"+string(id), 8, true, "", nil)
		f.heartbeat(id, nil)
	}

	pullOnly := func(role domain.RunRole) domain.Run {
		t.Helper()
		res, err := f.l0.PullLease(f.ctx(), nodePrincipal(node.ID), kernel.PullLeaseRequest{
			NodeID: node.ID,
		})
		check(t, err)
		if !res.Leased || res.Run == nil || res.Run.Role != role {
			t.Fatalf("expected %s lease, got %+v", role, res.Run)
		}
		f.nonces[res.Run.ID] = res.LeaseNonce
		return *res.Run
	}

	// Bring all six items to delivered, reviewed, verified, authorized, with queued merge runs.
	for i := range specs {
		d, err := f.l0.CreateDossier(f.ctx(), owner, domain.DossierDraft{
			KRID: f.kr(), Owner: owner.ID,
			Intent: domain.IntentDraft{
				Goal:       "Land " + specs[i].name,
				Acceptance: []domain.Check{{ID: domain.ScopedCheckID, Kind: domain.CheckProbe, Spec: domain.ScopedCheckSpec, Required: true}},
			},
			RepoTargets: []domain.RepoTarget{{RepoID: repo.ID, PathsHint: []string{specs[i].file}}},
		})
		check(t, err)
		specs[i].item = d
		_, err = f.l0.SetFirst(f.ctx(), owner, d.ID, domain.Setting{})
		check(t, err)
		f.advance(time.Second)

		f.sweep()
		worker := pullOnly(domain.RunWorker)
		art, err := plugin.PutCommit(cas, specs[i].oid)
		check(t, err)
		f.receipt(node.ID, worker, kernel.RunReceipt{
			Outcome: domain.RunSucceeded, Artifacts: []domain.Artifact{art},
			DeliverySHA256: &art.SHA256, ChangedPaths: []string{specs[i].file},
		})
		reviewer := pullOnly(domain.RunReviewer)
		f.approveReview(node.ID, reviewer, art.SHA256, nil)
		verifier := pullOnly(domain.RunVerifier)
		evidence := fixtureArtifact(domain.ArtifactAcceptanceReceipt, "required checks pass "+string(d.ID))
		f.succeed(node.ID, verifier, []domain.Artifact{evidence}, nil, []kernel.ProbeEvidence{{
			DeliverySHA256: art.SHA256, CheckID: domain.ScopedCheckID, EvidenceSHA256: evidence.SHA256, Result: domain.VerificationPass,
		}}, 0)
		op := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, "refs/heads/main")
		ask, err := f.l0.OpenAsk(f.ctx(), owner, kernel.AskRequest{
			Kind: domain.AskAuthorization, DossierIDs: []domain.ID{d.ID},
			RootCauseKey: "side_effect_authorization:" + string(op),
			Question:     "Approve merge for " + specs[i].name, Options: []string{"approve", "deny"},
		})
		check(t, err)
		_, err = f.l0.AnswerAsk(f.ctx(), owner, kernel.AskAnswer{AskID: ask.ID, Option: "approve"})
		check(t, err)
	}
	f.sweep()

	// Wrap the node's kernel client so that while a merge is actively leased (at CheckSideEffect),
	// a peer node attempting to pull another merge on the same repository is refused.
	baseClient := kernelClient{f: f, node: nodePrincipal(node.ID)}
	var blockedChecks int
	client := &turnCheckingClient{
		kernelClient: baseClient,
		onCheckSideEffect: func(ctx context.Context) {
			// Make the peer the only candidate for new leases while the first
			// node's merge claim is active. Zero capacity leaves only merges eligible.
			res, err := f.l0.PullLease(ctx, nodePrincipal(peer.ID), kernel.PullLeaseRequest{
				NodeID:   peer.ID,
				Capacity: &domain.NodeCapacity{},
			})
			check(t, err)
			if res.Leased {
				t.Fatalf("peer node leased merge %s while another merge was active on %s", res.Run.ID, repo.ID)
			}
			blockedChecks++
		},
	}
	runner := merge.NewRunner(nodeagent.NewLocalGit(client), nodeagent.NewFence(client))
	agent := nodeagent.New(nodeagent.Config{
		NodeID:    node.ID,
		CASRoot:   cas,
		RepoRoots: map[domain.ID]string{repo.ID: g.root},
		// Every merge outlasts this, as one on a slow machine outlasts the default interval.
		HeartbeatInterval: time.Millisecond,
	}, client, nil, nodeagent.NewGitWorktreeManager(t.TempDir()), runner, plugin.NewCommandVerifier(cas), f.clock)

	// Drain all six queued merge runs through the real node merge path.
	for i := 0; i < len(specs); i++ {
		_, err := f.l0.SetFirst(f.ctx(), owner, specs[i].item.ID, domain.Setting{})
		check(t, err)
		f.advance(time.Second)
		runs := 3 // the initial replay defers to a verifier, then publishes
		if i == len(specs)-1 {
			runs = 1 // the conflict is found before any check starts
		}
		for range runs {
			worked, err := agent.RunOnce(f.ctx())
			check(t, err)
			if !worked {
				t.Fatalf("merge round %d did not lease a run", i+1)
			}
		}
	}
	if blockedChecks == 0 {
		t.Fatal("expected CheckSideEffect to verify peer merges were blocked while a merge was active")
	}

	// Verify all five disjoint deliveries landed on main, each tested once, and none ended as a stale base.
	for _, spec := range specs[:5] {
		full := filepath.Join(g.root, spec.file)
		if _, err := os.Stat(full); err != nil {
			t.Fatalf("expected %s to land on main: %v", spec.file, err)
		}
	}
	raw, err := os.ReadFile(marker)
	check(t, err)
	if got := strings.Count(string(raw), "run\n"); got != 5 {
		t.Fatalf("combined go test runs = %d, want 5 (once per disjoint delivery)", got)
	}
	for _, ev := range f.audit() {
		if ev.Kind == domain.EventSideEffectFenceRejected && ev.Detail.ReasonCode == merge.ReasonStaleBase {
			t.Fatalf("unexpected stale_base rejection: %+v", ev)
		}
	}

	// Verify the sixth (conflicting) delivery went back to its worker for rework.
	conflictItem := f.dossier(specs[5].item.ID)
	equal(t, "conflicting item returned to running", conflictItem.State, domain.DossierRunning)
	rework, _ := f.pullRole(node.ID, domain.RunWorker)
	if rework.DossierID == nil || *rework.DossierID != conflictItem.ID {
		t.Fatalf("rework worker run = %+v, want conflicting item %s", rework, conflictItem.ID)
	}
}

type turnCheckingClient struct {
	kernelClient
	onCheckSideEffect func(context.Context)
}

func (c *turnCheckingClient) CheckSideEffect(ctx context.Context, req kernel.CheckSideEffectRequest) (kernel.CheckSideEffectResult, error) {
	if c.onCheckSideEffect != nil {
		c.onCheckSideEffect(ctx)
	}
	return c.kernelClient.CheckSideEffect(ctx, req)
}
