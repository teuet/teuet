package integration

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/inbox"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/store"
)

// batchFixture is a space with two repositories on one node and a suite that fails on broken.txt.
type batchFixture struct {
	*fleet
	agent nodeagent.Agent
	heads string // the suite adds the commit of each run
	told  []string
}

// restart starts a new L0 on the same ledger.
func (f *batchFixture) restart() {
	f.configure(kernel.Config{
		Notifier: inbox.NotifyFunc(func(_ context.Context, _ domain.InboxTier, text string) (bool, string, error) {
			if strings.HasPrefix(text, "batch suite") {
				f.told = append(f.told, text)
			}
			return true, "", nil
		})})
}

// land commits file on the main branch of g and records the merge of a new item there.
func (f *batchFixture) land(g gitRepo, repo domain.Repository, file string) (domain.Dossier, string) {
	f.t.Helper()
	check(f.t, os.WriteFile(filepath.Join(g.root, file), nil, 0o600))
	g.run("add", file)
	g.run("commit", "--quiet", "-m", "add "+file)
	oid := g.run("rev-parse", "HEAD")
	d := f.openDossier("Add "+file, nil, []domain.RepoTarget{{RepoID: repo.ID}}, nil)
	run := domain.Run{ID: f.ids.NewID(), DossierID: &d.ID, Role: domain.RunMerge, Runtime: "merge", NodeID: "node-both", LeaseEpoch: 1,
		IntentRev: d.Intent.Rev, QueuedAt: f.clock.at, EndedAt: &f.clock.at, Outcome: new(domain.RunSucceeded)}
	op := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, "refs/heads/main")
	event := func(kind domain.EventKind, entity domain.EntityKind, id domain.ID) domain.AuditRow {
		return domain.AuditRow{EventID: f.ids.NewID(), Kind: kind, EntityKind: entity, EntityID: id, DossierID: &d.ID, Actor: owner, At: f.clock.at}
	}
	check(f.t, f.db.Update(f.ctx(), func(tx store.Tx) error {
		if err := tx.InsertRun(f.ctx(), run, event(domain.EventRunQueued, domain.EntityRun, run.ID)); err != nil {
			return err
		}
		return tx.InsertSideEffect(f.ctx(), domain.SideEffect{OpID: op, DossierID: d.ID, RunID: run.ID, LeaseEpoch: 1, IntentRev: d.Intent.Rev,
			Action: domain.ActionMerge, Target: "refs/heads/main", State: domain.SideEffectCommitted, ResultRef: oid,
			RequestedAt: f.clock.at, UpdatedAt: f.clock.at}, event(domain.EventSideEffectCommitted, domain.EntitySideEffect, domain.ID(op)))
	}))
	parkRequest := parkRequest(f.dossier(d.ID)) // nothing else runs for it
	_, err := f.l0.ApplySteer(f.ctx(), owner, parkRequest)
	check(f.t, err)
	return f.dossier(d.ID), oid
}

// batches lists the repositories of the batch runs so far, sorted.
func (f *batchFixture) batches() (repos []domain.ID) {
	f.view(func(r store.Reader) error {
		runs, err := r.Runs(f.ctx(), nil)
		for _, run := range runs {
			if branch := run.BatchSuite(); branch.RepoID != "" {
				equal(f.t, "branch", branch.Branch, "refs/heads/main")
				repos = append(repos, branch.RepoID)
			}
		}
		return err
	})
	slices.Sort(repos)
	return repos
}

// runBatches runs the node until it is idle and returns the commits the suite ran on, sorted.
func (f *batchFixture) runBatches() []string {
	f.t.Helper()
	check(f.t, os.WriteFile(f.heads, nil, 0o600))
	for {
		worked, err := f.agent.RunOnce(f.ctx())
		check(f.t, err)
		if !worked {
			break
		}
	}
	raw, err := os.ReadFile(f.heads)
	check(f.t, err)
	return slices.Sorted(slices.Values(strings.Fields(string(raw))))
}

func TestBatchSuiteOfTwoRepositoriesOnOneNode(t *testing.T) {
	t.Parallel()
	f := &batchFixture{fleet: newFleet(t), heads: filepath.Join(t.TempDir(), "heads")}
	f.setCap(1000)
	a, b := newGitRepo(t), newGitRepo(t)
	a.commit("alice base")
	b.commit("bob base")
	repoA, repoB := f.registerRepo(a), f.registerRepo(b)
	node := f.registerNode("node-both", []domain.ID{repoA.ID, repoB.ID})
	f.registerNode("node-other", []domain.ID{"repo-other"})
	cas := filepath.Join(filepath.Dir(f.path), "cas")
	f.agent = nodeagent.New(nodeagent.Config{NodeID: node.ID, CASRoot: cas,
		RepoRoots: map[domain.ID]string{repoA.ID: a.root, repoB.ID: b.root},
	}, kernelClient{f: f.fleet, node: nodePrincipal(node.ID)}, nil,
		nodeagent.NewGitWorktreeManager(t.TempDir()), merge.Runner(nil), plugin.NewCommandVerifier(cas), f.clock)
	f.restart()

	_, headA := f.land(a, repoA, "one.txt")
	f.sweep()
	f.advance(15 * time.Minute)
	f.sweep()
	equal(t, "batch runs before installing a suite", len(f.batches()), 0)

	const token = "fixture-batch-token"
	issueTeamToken(t, f.l0, owner, owner.ID, token, domain.TokenScope{})
	server := teamServer(t, api.Config{Service: f.l0, Clock: f.clock})
	bin, err := buildTeuet()
	check(t, err)
	dir := t.TempDir()
	tokenPath, archivePath := filepath.Join(dir, "operator.token"), filepath.Join(dir, "policy.json")
	check(t, os.WriteFile(tokenPath, []byte(token+"\n"), 0o600))
	runCLI := func(args ...string) []byte {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), bin, append([]string{"--server", server.URL, "--token-file", tokenPath, "--json", "genome"}, args...)...)
		cmd.Dir = a.root
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("genome %v: %v\n%s", args, err, out)
		}
		return out
	}
	runCLI("export", "--track", "policy_pack", "--out", archivePath)
	raw, err := os.ReadFile(archivePath)
	check(t, err)
	archive, err := genome.DecodePolicyPackArchive(raw)
	check(t, err)
	var pack domain.PolicyPackPayload
	check(t, json.Unmarshal(archive.Content, &pack))
	pack.VerifierScripts = []domain.VerifierScript{{
		ID: "full-suite", Name: "full suite", Spec: "git rev-parse HEAD >> " + f.heads + " && test ! -f broken.txt",
	}}
	archive.Content, err = json.Marshal(pack)
	check(t, err)
	archive.SHA256 = domain.SHA256Hex(archive.Content)
	archive.Diff = json.RawMessage(`{"reason":"Run the full suite after merges"}`)
	raw, err = json.Marshal(archive)
	check(t, err)
	check(t, os.WriteFile(archivePath, raw, 0o600))
	var proposal domain.Proposal
	check(t, json.Unmarshal(runCLI("import", archivePath), &proposal))
	equal(t, "verifier-only import takes effect", proposal.State, domain.ProposalPromoted)
	equal(t, "recorded reason", proposal.Diff.Reason, "Run the full suite after merges")
	equal(t, "recorded caller", proposal.CreatedBy, owner)
	equal(t, "recorded time", proposal.CreatedAt, f.clock.at)
	equal(t, "no expiry", proposal.ExpiresAt.IsZero(), true)
	equal(t, "no evidence", len(proposal.NamedFailures), 0)

	f.sweep()
	f.restart()
	f.sweep()
	if got := f.batches(); !slices.Equal(got, []domain.ID{repoA.ID}) {
		t.Fatalf("batch runs after a merge in one repository = %v, want one of %s", got, repoA.ID)
	}
	equal(t, "a node without the repository", f.pull("node-other").Leased, false)
	if got := f.runBatches(); !slices.Equal(got, []string{headA}) {
		t.Fatalf("suite ran on %v, want %s", got, headA)
	}

	f.advance(time.Minute)
	itemA, headA := f.land(a, repoA, "two.txt")
	itemB, headB := f.land(b, repoB, "broken.txt")
	f.advance(15 * time.Minute)
	f.restart()
	f.sweep()
	f.restart()
	f.sweep()
	want := []domain.ID{repoA.ID, repoA.ID, repoB.ID}
	slices.Sort(want)
	if got := f.batches(); !slices.Equal(got, want) {
		t.Fatalf("batch runs after merges in both = %v, want %v", got, want)
	}
	heads := []string{headA, headB}
	slices.Sort(heads)
	if got := f.runBatches(); !slices.Equal(got, heads) {
		t.Fatalf("suite ran on %v, want %v", got, heads)
	}
	f.advance(time.Hour)
	f.restart()
	f.sweep()
	equal(t, "batch runs without a new merge", len(f.batches()), 3)
	red := "batch suite is red on checkout (" + string(repoB.ID) + ") refs/heads/main at " + headB[:12] +
		": full-suite failed; merges since its last green run: " + itemB.Handle.Handle + " (" + headB[:12] + ")"
	if !slices.Equal(f.told, []string{red}) {
		t.Fatalf("notifier got %q, want %q", f.told, red)
	}

	// The next red run in the first repository names only what landed after its green one.
	itemA2, headA2 := f.land(a, repoA, "broken.txt")
	f.advance(15 * time.Minute)
	f.sweep()
	f.runBatches()
	if last := f.told[len(f.told)-1]; len(f.told) != 2 || !strings.HasSuffix(last, "green run: "+itemA2.Handle.Handle+" ("+headA2[:12]+")") ||
		strings.Contains(last, itemA.Handle.Handle+" ") {
		t.Fatalf("notifier got %q", f.told)
	}
}
