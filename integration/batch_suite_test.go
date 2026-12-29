package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/inbox"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/observer"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/steer"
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
	return f.recordLanding(repo, file, g.run("rev-parse", "HEAD"), "")
}

func (f *batchFixture) recordLanding(repo domain.Repository, file, oid, goBase string) (domain.Dossier, string) {
	f.t.Helper()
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
		landing := event(domain.EventSideEffectCommitted, domain.EntitySideEffect, domain.ID(op))
		if goBase != "" {
			raw, err := json.Marshal(goBase)
			if err != nil {
				return err
			}
			landing.Detail.Changes = []domain.FieldChange{{Field: "batch_go_landing", After: raw}}
			art := fixtureArtifact(domain.ArtifactCommit, oid)
			if err := tx.InsertArtifact(f.ctx(), art, event(domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(art.SHA256))); err != nil {
				return err
			}
			d.Delivery = &domain.Delivery{ArtifactSHA256: art.SHA256, IntentRev: d.Intent.Rev, DeliveredAt: f.clock.at}
			d.State, d.WaitingOn = domain.DossierConfirmed, domain.WaitNone
			d.ConfirmedAt, d.ConfirmBasis = new(f.clock.at), new(domain.ConfirmHuman)
			base := d.Rev
			d.Rev++
			d.LastEventAt = f.clock.at
			snapshot := event(domain.EventDossierStateChanged, domain.EntityDossier, d.ID)
			snapshot.DossierRev = &d.Rev
			if err := tx.UpdateDossier(f.ctx(), base, d, snapshot); err != nil {
				return err
			}
		}
		return tx.InsertSideEffect(f.ctx(), domain.SideEffect{OpID: op, DossierID: d.ID, RunID: run.ID, LeaseEpoch: 1, IntentRev: d.Intent.Rev,
			Action: domain.ActionMerge, Target: "refs/heads/main", State: domain.SideEffectCommitted, ResultRef: oid,
			RequestedAt: f.clock.at, UpdatedAt: f.clock.at}, landing)
	}))
	if goBase != "" {
		return f.dossier(d.ID), oid
	}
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

func (f *batchFixture) start(roots map[domain.ID]string, scripts ...domain.VerifierScript) {
	t := f.t
	t.Helper()
	f.setCap(1000)
	node := f.registerNode("node-both", slices.Sorted(maps.Keys(roots)))
	cas := filepath.Join(filepath.Dir(f.path), "cas")
	f.agent = nodeagent.New(nodeagent.Config{NodeID: node.ID, CASRoot: cas, RepoRoots: roots},
		kernelClient{f: f.fleet, node: nodePrincipal(node.ID)}, nil,
		nodeagent.NewGitWorktreeManager(t.TempDir()), merge.Runner(nil), plugin.NewCommandVerifier(cas), f.clock)
	if len(scripts) > 0 {
		pack, err := json.Marshal(domain.PolicyPackPayload{VerifierScripts: scripts})
		check(t, err)
		f.sweep()
		check(t, f.db.Update(t.Context(), func(tx store.Tx) error {
			return tx.InsertGenomeVersion(t.Context(), domain.GenomeVersion{Track: domain.TrackPolicyPack, Version: 100, Label: "with-suite", SHA256: domain.SHA256Hex(pack),
				PayloadJSON: string(pack), DiffJSON: "{}", Active: true, CreatedBy: owner, CreatedAt: f.clock.at}, domain.AuditRow{EventID: f.ids.NewID(),
				Kind: domain.EventPolicyPromoted, EntityKind: domain.EntityGenome, EntityID: "with-suite", Actor: owner, At: f.clock.at})
		}))
	}
	f.restart()
}

func TestBatchSuiteOfTwoRepositoriesOnOneNode(t *testing.T) {
	t.Parallel()
	f := &batchFixture{fleet: newFleet(t), heads: filepath.Join(t.TempDir(), "heads")}
	a, b := newGitRepo(t), newGitRepo(t)
	a.commit("alice base")
	b.commit("bob base")
	repoA, repoB := f.registerRepo(a), f.registerRepo(b)
	f.start(map[domain.ID]string{repoA.ID: a.root, repoB.ID: b.root})
	f.registerNode("node-other", []domain.ID{"repo-other"})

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
	heads := []string{headA, headB, headB}
	slices.Sort(heads)
	if got := f.runBatches(); !slices.Equal(got, heads) {
		t.Fatalf("suite ran on %v, want %v", got, heads)
	}
	f.advance(time.Hour)
	f.restart()
	f.sweep()
	equal(t, "batch runs without a new merge", len(f.batches()), 3)
	red := "batch suite is red on checkout (" + string(repoB.ID) + ") refs/heads/main at " + headB[:12] +
		": full-suite failed; merges since its last green run: " + itemB.Handle.Handle + " (" + headB[:12] + "). full-suite: no merge identified because there is no recorded green commit"
	if !slices.Equal(f.told, []string{red}) {
		t.Fatalf("notifier got %q, want %q", f.told, red)
	}

	// The next red run in the first repository names only what landed after its green one.
	itemA2, headA2 := f.land(a, repoA, "broken.txt")
	f.advance(15 * time.Minute)
	f.sweep()
	f.runBatches()
	if last := f.told[len(f.told)-1]; len(f.told) != 2 || !strings.Contains(last, "green run: "+itemA2.Handle.Handle+" ("+headA2[:12]+"). full-suite failed at "+itemA2.Handle.Handle+" ("+headA2+")") ||
		strings.Contains(last, itemA.Handle.Handle+" ") {
		t.Fatalf("notifier got %q", f.told)
	}
}

// The checkout of a shared Git branch needs no local branch of that name for its merges to count.
func TestBatchSuiteOfSharedBranchWithoutLocalBranch(t *testing.T) {
	t.Parallel()
	x := newSharedGitFixture(t, true)
	base := gitIn(t, x.bare, "rev-parse", "refs/heads/main")
	gitIn(t, x.alice, "checkout", "-b", "topic")
	gitIn(t, x.alice, "branch", "-D", "main")
	scan, err := observer.NewGit(x.cas).Scan(t.Context(), x.repo)
	check(t, err)
	check(t, x.f.l0.Ingest(t.Context(), scan))

	x.deliverItem("Add one", x.nodeA, x.alice, base, "one.txt", "one\n")
	x.runMergeOn(x.nodeA, x.alice, nil)
	landed := gitIn(t, x.bare, "rev-parse", "refs/heads/main")
	if landed == base {
		t.Fatal("the merge did not advance the shared branch")
	}

	f := &batchFixture{fleet: x.f, heads: filepath.Join(t.TempDir(), "heads")}
	f.start(map[domain.ID]string{x.repo.ID: x.alice},
		domain.VerifierScript{ID: "full-suite", Name: "full suite", Spec: "git rev-parse HEAD >> " + f.heads})
	f.advance(15 * time.Minute)
	f.sweep()
	if got := f.batches(); !slices.Equal(got, []domain.ID{x.repo.ID}) {
		t.Fatalf("batch runs after a merge to the shared branch = %v, want one of %s", got, x.repo.ID)
	}
	if got := f.runBatches(); !slices.Equal(got, []string{landed}) {
		t.Fatalf("suite ran on %v, want %s", got, landed)
	}
}

func TestBatchSuiteTracesFiveMerges(t *testing.T) {
	t.Parallel()
	f := &batchFixture{fleet: newFleet(t), heads: filepath.Join(t.TempDir(), "heads")}
	g := newGitRepo(t)
	g.commit("initial")
	repo := f.registerRepo(g)
	flaky := filepath.Join(t.TempDir(), "flake")
	armed := filepath.Join(t.TempDir(), "armed")
	checkHeads := func(id string) string { return filepath.Join(filepath.Dir(f.heads), id+".heads") }
	script := func(id, spec string) domain.VerifierScript {
		return domain.VerifierScript{ID: domain.ID(id), Name: id, Spec: fmt.Sprintf("git rev-parse HEAD >> %q && %s", checkHeads(id), spec)}
	}
	f.start(map[domain.ID]string{repo.ID: g.root},
		script("regression", "test ! -f broken.txt"),
		script("second-regression", "test ! -e ./broken.txt"),
		script("flaky", fmt.Sprintf("if test -f %[1]q; then rm %[1]q; exit 1; fi", flaky)),
		script("already-red", fmt.Sprintf("test ! -f %q", armed)),
		script("unavailable", "if test -f broken.txt; then exit 127; fi"),
		script("healthy", "true"),
	)
	_, baseline := f.land(g, repo, "baseline.txt")
	f.advance(15 * time.Minute)
	f.sweep()
	f.runBatches()
	equal(t, "green batch notifications", len(f.told), 0)
	f.restart()

	var items []domain.Dossier
	var commits []string
	for _, file := range []string{"one.txt", "two.txt", "broken.txt", "four.txt", "five.txt"} {
		f.advance(time.Minute)
		item, commit := f.land(g, repo, file)
		items, commits = append(items, item), append(commits, commit)
		if file == "one.txt" {
			g.commit("unrecorded branch commit")
		}
	}
	check(t, os.WriteFile(flaky, nil, 0o600))
	check(t, os.WriteFile(armed, nil, 0o600))
	f.advance(15 * time.Minute)
	f.sweep()
	var cursor int64
	f.view(func(r store.Reader) error {
		var err error
		cursor, err = r.LatestCursor(t.Context())
		return err
	})
	f.runBatches()

	head, culprit, parent := commits[4], commits[2], commits[1]
	// Between green and red the midpoint is merge two, then merge three. The
	// node confirms merge three again and reruns its parent after the search.
	wantRuns := []string{head, head, baseline, parent, culprit, culprit, parent}
	for _, id := range []string{"regression", "second-regression", "flaky", "already-red", "unavailable", "healthy"} {
		want := wantRuns
		switch id {
		case "flaky":
			want = []string{head, head}
		case "already-red":
			want = []string{head, head, baseline}
		case "unavailable", "healthy":
			want = []string{head}
		}
		raw, err := os.ReadFile(checkHeads(id))
		check(t, err)
		got := strings.Fields(string(raw))
		want = append([]string{baseline}, want...)
		if !slices.Equal(got, want) {
			t.Errorf("%s ran on %v, want %v", id, got, want)
		}
	}
	if len(f.told) != 1 {
		t.Fatalf("batch notices = %q, want one", f.told)
	}
	for _, want := range []string{
		"regression failed at " + items[2].Handle.Handle + " (" + culprit + ")",
		"second-regression failed at " + items[2].Handle.Handle + " (" + culprit + ")",
		"wavering checks passed on retry: flaky",
		"already-red: no merge identified because the check also fails on the last green commit",
		"unavailable: no merge identified because the check could not run",
	} {
		if !strings.Contains(f.told[0], want) {
			t.Errorf("notice = %q, missing %q", f.told[0], want)
		}
	}

	waitCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	wait, err := f.l0.WaitInbox(waitCtx, owner, kernel.WaitInboxRequest{Cursor: cursor})
	check(t, err)
	if len(wait.Notices) != 1 || wait.Notices[0].DossierID != items[2].ID ||
		!strings.Contains(wait.Notices[0].Text, "second-regression") || !strings.Contains(wait.Notices[0].Text, culprit) {
		t.Fatalf("owner news = %+v, want both checks in one notice linked to %s", wait.Notices, items[2].ID)
	}

	f.view(func(r store.Reader) error {
		rows, err := r.Audit(t.Context(), store.AuditFilter{Kinds: []domain.EventKind{domain.EventRunCompleted}})
		if err != nil {
			return err
		}
		for _, row := range rows {
			for _, change := range row.Detail.Changes {
				if change.Field != "batch_failures" {
					continue
				}
				var recorded []struct {
					CheckID   domain.ID `json:"check_id"`
					DossierID domain.ID `json:"dossier_id"`
					Culprit   string    `json:"culprit"`
					Trials    []struct {
						Commit   string
						Result   domain.VerificationResult
						Evidence domain.Hash
					}
				}
				check(t, json.Unmarshal(change.After, &recorded))
				equal(t, "check diagnoses recorded", len(recorded), 5)
				for _, diagnosis := range recorded {
					switch diagnosis.CheckID {
					case "regression", "second-regression":
						equal(t, "culprit commit", diagnosis.Culprit, culprit)
						equal(t, "culprit item", diagnosis.DossierID, items[2].ID)
						trials := diagnosis.Trials
						if len(trials) != len(wantRuns)-1 ||
							trials[len(trials)-3].Commit != culprit || trials[len(trials)-3].Result != domain.VerificationFail ||
							trials[len(trials)-2].Commit != culprit || trials[len(trials)-2].Result != domain.VerificationFail ||
							trials[len(trials)-1].Commit != parent || trials[len(trials)-1].Result != domain.VerificationPass {
							t.Fatalf("unexpected evidence for %s: %+v", diagnosis.CheckID, trials)
						}
						for _, trial := range trials {
							if _, err := r.Artifact(t.Context(), trial.Evidence); err != nil {
								return err
							}
						}
					default:
						equal(t, "no culprit commit", diagnosis.Culprit, "")
						equal(t, "no culprit item", diagnosis.DossierID, "")
					}
				}
				return nil
			}
		}
		t.Fatal("missing batch failure evidence")
		return nil
	})
	for _, item := range items {
		got := f.dossier(item.ID)
		equal(t, "item state", got.State, item.State)
		equal(t, "intent revision", got.Intent.Rev, item.Intent.Rev)
	}
	equal(t, "main tip", g.run("rev-parse", "refs/heads/main"), head)
}

// batchReceiptHook lets a merge land after the batch has tested its head but before L0
// receives the result.
type batchReceiptHook struct {
	kernelClient
	before func()
}

func (c *batchReceiptHook) RecordReceipt(ctx context.Context, req kernel.RunReceipt) (domain.Run, error) {
	if c.before != nil {
		before := c.before
		c.before = nil
		before()
	}
	return c.kernelClient.RecordReceipt(ctx, req)
}

func TestBatchSuiteReopensOnlyTheBrokenMerge(t *testing.T) {
	t.Parallel()
	f := &batchFixture{fleet: newFleet(t), heads: filepath.Join(t.TempDir(), "heads")}
	g := newGitRepo(t)
	write := func(file, content string) {
		t.Helper()
		check(t, os.WriteFile(filepath.Join(g.root, file), []byte(content), 0o600))
		g.run("add", file)
	}
	write("go.mod", "module example.invalid/batch\n\ngo 1.23\n")
	write("name.go", "package example\n\nfunc oldName() {}\n")
	base := g.commit("initial")
	repo := f.registerRepo(g)
	roots := map[domain.ID]string{repo.ID: g.root}
	otherHeads := filepath.Join(t.TempDir(), "other-heads")
	marker := filepath.Join(t.TempDir(), "flake")
	f.start(roots, domain.VerifierScript{ID: "full-suite", Name: "full suite",
		Spec: fmt.Sprintf("git rev-parse HEAD >> %q && export BATCH_FLAKE=%q && go test -count=1 .", f.heads, marker)},
		domain.VerifierScript{ID: "other-check", Name: "other check",
			Spec: fmt.Sprintf("git rev-parse HEAD >> %q && test ! -f third.txt", otherHeads)})
	const node = "node-both"
	f.reportProbe(node, "pool-batch", 50, true, "", nil)
	casRoot := filepath.Join(filepath.Dir(f.path), "cas")
	objects, err := cas.NewLocal(cas.LocalConfig{Root: casRoot, Clock: f.clock})
	check(t, err)
	f.configure(kernel.Config{CAS: objects, Notifier: inbox.NotifyFunc(func(_ context.Context, _ domain.InboxTier, msg string) (bool, string, error) {
		if strings.HasPrefix(msg, "batch suite") {
			f.told = append(f.told, msg)
		}
		return true, "", nil
	})})
	client := &batchReceiptHook{kernelClient: kernelClient{f: f.fleet, node: nodePrincipal(node)}}
	f.agent = nodeagent.New(nodeagent.Config{NodeID: node, CASRoot: casRoot, RepoRoots: roots},
		client, nil, nodeagent.NewGitWorktreeManager(t.TempDir()), nil, plugin.NewCommandVerifier(casRoot), f.clock)
	runBatch := func() {
		t.Helper()
		worked, err := f.agent.RunOnce(t.Context())
		check(t, err)
		equal(t, "batch ran", worked, true)
	}
	commit := func(parent, file, content string) string {
		t.Helper()
		g.run("checkout", "-q", "-B", "fleet/m1-delivery", parent)
		write(file, content)
		g.run("commit", "--quiet", "-m", "change "+file)
		oid := g.run("rev-parse", "HEAD")
		g.run("checkout", "-q", "main")
		return oid
	}
	landDelivery := func(worker domain.Run, file, oid string) domain.Dossier {
		t.Helper()
		d := f.dossier(*worker.DossierID)
		art, err := plugin.PutCommit(casRoot, oid)
		check(t, err)
		f.receipt(node, worker, kernel.RunReceipt{Outcome: domain.RunSucceeded, Artifacts: []domain.Artifact{art},
			DeliverySHA256: &art.SHA256, ChangedPaths: []string{file}})
		reviewer, _ := f.pullRole(node, domain.RunReviewer)
		log, err := objects.Put(t.Context(), domain.ArtifactLog, 1, "", []byte("Reviewed "+file))
		check(t, err)
		f.approveReview(node, reviewer, art.SHA256, []domain.Artifact{log})
		mg, _ := f.pullRole(node, domain.RunMerge)
		landed, err := f.runner(node).Execute(f.leaseContext(mg), g.root, mg.ID, mg.LeaseEpoch, "", mergeCandidate(f.dossier(d.ID), mg, oid))
		check(t, err)
		equal(t, "merge committed", landed.State, domain.SideEffectCommitted)
		f.succeed(node, mg, nil, nil, nil, 0)
		d = f.dossier(d.ID)
		equal(t, "merge confirmed", d.State, domain.DossierConfirmed)
		return d
	}
	land := func(file, oid string) domain.Dossier {
		t.Helper()
		f.advance(time.Second)
		d := f.openDossier("Change "+file, []domain.Check{{ID: "review", Kind: domain.CheckReview, Spec: "Review the delivery", Required: true}}, []domain.RepoTarget{{RepoID: repo.ID, PathsHint: []string{file}}}, nil)
		f.sweep()
		worker, _ := f.pullRole(node, domain.RunWorker)
		equal(t, "worker item", *worker.DossierID, d.ID)
		return landDelivery(worker, file, oid)
	}

	green := commit(base, "flake_test.go", `package example

import (
	"os"
	"testing"
)

func TestWavers(t *testing.T) {
	if os.Remove(os.Getenv("BATCH_FLAKE")) == nil {
		t.Fatal("first run fails")
	}
}
`)
	land("flake_test.go", green)
	f.advance(15 * time.Minute)
	f.sweep()
	check(t, os.WriteFile(marker, nil, 0o600))
	runBatch()
	raw, err := os.ReadFile(f.heads)
	check(t, err)
	equal(t, "only the original head and retry ran", string(raw), green+"\n"+green+"\n")
	if len(f.told) != 1 || !strings.Contains(f.told[0], "green") || !strings.Contains(f.told[0], "wavering checks passed on retry: full-suite (TestWavers") {
		t.Errorf("wavering check notice = %q", f.told)
	}

	rename := commit(green, "name.go", "package example\n\nfunc newName() {}\n")
	consume := commit(green, "use.go", "package example\n\nfunc use() { oldName() }\n")
	first := land("name.go", rename)
	// Rebase the independently developed delivery without running the batch suite.
	g.run("checkout", "-q", "fleet/m1-delivery")
	equal(t, "second item starts on the green base", g.run("rev-parse", "HEAD"), consume)
	g.run("rebase", "main")
	consume = g.run("rev-parse", "HEAD")
	g.run("checkout", "-q", "main")
	second := land("use.go", consume)
	broken := g.run("rev-parse", "main")
	f.advance(15 * time.Minute)
	f.sweep()
	var third domain.Dossier
	client.before = func() {
		third = land("third.txt", commit(broken, "third.txt", "independent\n"))
		f.sweep()
		equal(t, "only one open batch", len(f.batches()), 2)
	}
	runBatch()
	equal(t, "follow-up queued before another sweep", len(f.batches()), 3)
	equal(t, "culprit reopened", f.dossier(second.ID).State, domain.DossierRunning)
	equal(t, "culprit revision advanced once", f.dossier(second.ID).Intent.Rev, second.Intent.Rev+1)
	if len(f.told) != 2 || !strings.Contains(f.told[1], "full-suite failed at "+second.Handle.Handle+" ("+broken+")") {
		t.Fatalf("batch suite notices = %q", f.told)
	}
	repair := f.pull(node)
	if !repair.Leased || repair.Run.Role != domain.RunWorker || *repair.Run.DossierID != second.ID ||
		repair.Run.Provenance == nil || *repair.Run.Provenance != domain.RunFromRework || repair.BaseRefs[repo.ID] != "refs/heads/main" {
		t.Fatalf("repair lease = %+v", repair)
	}
	for _, want := range []string{"full-suite", broken, "undefined: oldName"} {
		if !strings.Contains(repair.Brief, want) {
			t.Errorf("repair brief lacks %q: %s", want, repair.Brief)
		}
	}
	check(t, os.WriteFile(f.heads, nil, 0o600))
	check(t, os.WriteFile(otherHeads, nil, 0o600))
	head := g.run("rev-parse", "main")
	runBatch()
	raw, err = os.ReadFile(f.heads)
	check(t, err)
	if want := []string{head, head}; !slices.Equal(strings.Fields(string(raw)), want) {
		t.Errorf("known failure ran at %v, want only the head and retry at %s", strings.Fields(string(raw)), head)
	}
	raw, err = os.ReadFile(otherHeads)
	check(t, err)
	if want := []string{head, head, green, rename, broken, broken}; !slices.Equal(strings.Fields(string(raw)), want) {
		t.Errorf("other check ran at %v, want search at %v", strings.Fields(string(raw)), want)
	}
	equal(t, "same failure keeps one repair revision", f.dossier(second.ID).Intent.Rev, second.Intent.Rev+1)
	equal(t, "other check reopens its own item", f.dossier(third.ID).Intent.Rev, third.Intent.Rev+1)
	if len(f.told) != 3 || strings.Contains(f.told[2], "full-suite") || !strings.Contains(f.told[2], "other-check failed at "+third.Handle.Handle) {
		t.Errorf("follow-up batch did not report only the new failure: %q", f.told)
	}
	f.sweep()
	equal(t, "no new merges, no new batch", len(f.batches()), 3)
	f.restart()
	otherRepair, _ := f.pullRole(node, domain.RunWorker)
	equal(t, "other repair item", *otherRepair.DossierID, third.ID)
	f.advance(time.Second)
	_, head = f.land(g, repo, "idle.txt")
	f.sweep()
	equal(t, "one merge after red queues a batch while checks await repair", len(f.batches()), 4)
	runBatch()
	equal(t, "repeated failures send no new notice", len(f.told), 3)
	f.advance(time.Second)
	fixed := commit(head, "use.go", "package example\n\nfunc use() { newName() }\n")
	landDelivery(*repair.Run, "use.go", fixed)
	equal(t, "repair landing immediately queues another batch", len(f.batches()), 5)

	// A merge after queueing is covered when the batch starts on that newer head.
	f.advance(time.Second)
	overlap, newest := f.land(g, repo, "overlap.txt")
	check(t, os.WriteFile(f.heads, nil, 0o600))
	check(t, os.WriteFile(otherHeads, nil, 0o600))
	runBatch()
	raw, err = os.ReadFile(f.heads)
	check(t, err)
	equal(t, "repaired check runs once on the new head", string(raw), newest+"\n")
	raw, err = os.ReadFile(otherHeads)
	check(t, err)
	equal(t, "other known failure only retries the head", string(raw), newest+"\n"+newest+"\n")
	f.advance(time.Hour)
	f.sweep()
	equal(t, "no repeat batch for the head already tested", len(f.batches()), 5)

	d := f.dossier(third.ID)
	_, err = f.l0.ApplySteer(t.Context(), owner, steer.Request{
		DossierID: d.ID, Kind: domain.SteerStateMutating, Scope: domain.SteerCancel, BaseRev: &d.Rev,
	})
	check(t, err)
	_, next := f.land(g, repo, "next.txt")
	f.advance(15 * time.Minute)
	f.sweep()
	check(t, os.WriteFile(otherHeads, nil, 0o600))
	runBatch()
	raw, err = os.ReadFile(otherHeads)
	check(t, err)
	if got := strings.Fields(string(raw)); !slices.Equal(got, []string{next, next}) {
		t.Errorf("known failure was searched again after cancellation: %v", got)
	}
	equal(t, "cancelled item stays cancelled", f.dossier(third.ID).State, domain.DossierCancelled)
	equal(t, "first item stays confirmed", f.dossier(first.ID).State, domain.DossierConfirmed)
	equal(t, "other merge stays parked", f.dossier(overlap.ID).State, overlap.State)
}

func TestBatchSuiteChecksCombinedDeliveries(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, firstFile, first, secondFile, second, diagnostic string
	}{
		{
			"compile", "value.go", "package example\ntype Value struct { Renamed int }\n",
			"use.go", "package example\nfunc use(v Value) int { return v.Field }\n", "v.Field undefined",
		},
		{
			"tests", "first_test.go", `package example
import "testing"
func init() { first = true }
func TestFirst(t *testing.T) {
	if second { t.Fatal("first delivery saw the second") }
}
`, "second_test.go", `package example
import "testing"
func init() { second = true }
func TestSecond(t *testing.T) {
	if first { t.Fatal("deliveries disagree on the value") }
}
`, "first delivery saw the second",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := &batchFixture{fleet: newFleet(t), heads: filepath.Join(t.TempDir(), "heads")}
			g := newGitRepo(t)
			write := func(file, content string) {
				t.Helper()
				check(t, os.WriteFile(filepath.Join(g.root, file), []byte(content), 0o600))
				g.run("add", file)
			}
			write("go.mod", "module example.invalid/batch\n\ngo 1.23\n")
			write("value.go", "package example\ntype Value struct { Field int }; var first, second bool\n")
			originalRuns := filepath.Join(t.TempDir(), "original")
			write("original_test.go", fmt.Sprintf(`package example
import ("os"; "testing")
func TestOriginal(t *testing.T) {
	if err := os.WriteFile(%q, nil, 0o600); err != nil { t.Fatal(err) }
}
`, originalRuns))
			base := g.commit("initial module")
			repo := f.registerRepo(g)
			roots := map[domain.ID]string{repo.ID: g.root}
			f.start(roots, domain.VerifierScript{ID: "full-suite", Name: "full suite",
				Spec: fmt.Sprintf("git rev-parse HEAD >> %q && go test -count=1 -v ./...", f.heads)})
			const node = "node-both"
			f.reportProbe(node, "pool-batch", 50, true, "", nil)
			casRoot := filepath.Join(filepath.Dir(f.path), "cas")
			objects, err := cas.NewLocal(cas.LocalConfig{Root: casRoot, Clock: f.clock})
			check(t, err)
			f.configure(kernel.Config{CAS: objects, Notifier: inbox.NotifyFunc(func(_ context.Context, _ domain.InboxTier, msg string) (bool, string, error) {
				if strings.HasPrefix(msg, "batch suite") {
					f.told = append(f.told, msg)
				}
				return true, "", nil
			})})
			client := &batchReceiptHook{kernelClient: kernelClient{f: f.fleet, node: nodePrincipal(node)}}
			f.agent = nodeagent.New(nodeagent.Config{NodeID: node, CASRoot: casRoot, RepoRoots: roots},
				client, nil, nodeagent.NewGitWorktreeManager(t.TempDir()), nil, plugin.NewCommandVerifier(casRoot), f.clock)
			land := func(file, source string) (domain.Dossier, string) {
				t.Helper()
				f.advance(time.Second)
				g.run("checkout", "-q", "-B", "fleet/m1-delivery", base)
				write(file, source)
				g.run("commit", "--quiet", "-m", "change "+file)
				oid := g.run("rev-parse", "HEAD")
				cmd := exec.CommandContext(t.Context(), "go", "test", "./...")
				cmd.Dir = g.root
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("delivery alone failed: %v\n%s", err, out)
				}
				g.run("checkout", "-q", "main")
				d := f.openDossier("Change "+file, []domain.Check{
					{ID: "review", Kind: domain.CheckReview, Spec: "Review the delivery", Required: true},
					{ID: "tests", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true},
				}, []domain.RepoTarget{{RepoID: repo.ID, PathsHint: []string{file}}}, nil)
				f.sweep()
				worker, _ := f.pullRole(node, domain.RunWorker)
				art, err := plugin.PutCommit(casRoot, oid)
				check(t, err)
				f.receipt(node, worker, kernel.RunReceipt{Outcome: domain.RunSucceeded, Artifacts: []domain.Artifact{art},
					DeliverySHA256: &art.SHA256, ChangedPaths: []string{file}})
				verify := f.pullVerifier(node, f.dossier(d.ID), art.SHA256)
				passing, err := objects.Put(t.Context(), domain.ArtifactAcceptanceReceipt, 1, "", []byte(`{"exit_code":0}`))
				check(t, err)
				f.succeed(node, verify, []domain.Artifact{passing}, nil, []kernel.ProbeEvidence{
					{DeliverySHA256: art.SHA256, CheckID: "tests", Result: domain.VerificationPass, TestedCommit: oid, EvidenceSHA256: passing.SHA256},
				}, 0)
				review, _ := f.pullRole(node, domain.RunReviewer)
				log, err := objects.Put(t.Context(), domain.ArtifactLog, 1, "", []byte("Reviewed "+file))
				check(t, err)
				f.approveReview(node, review, art.SHA256, []domain.Artifact{log})
				mg, _ := f.pullRole(node, domain.RunMerge)
				landed, err := f.runner(node).Execute(f.leaseContext(mg), g.root, mg.ID, mg.LeaseEpoch, "", mergeCandidate(f.dossier(d.ID), mg, oid))
				check(t, err)
				if landed.State != domain.SideEffectCommitted {
					t.Fatalf("merge %s did not land: %+v", file, landed)
				}
				f.succeed(node, mg, nil, nil, nil, 0)
				d = f.dossier(d.ID)
				equal(t, "merge confirmed", d.State, domain.DossierConfirmed)
				return d, oid
			}
			first, checked := land(tc.firstFile, tc.first)
			equal(t, "first delivery lands on its checked commit", g.run("rev-parse", "HEAD"), checked)
			equal(t, "first delivery queues no batch", len(f.batches()), 0)
			second, checked := land(tc.secondFile, tc.second)
			head := g.run("rev-parse", "HEAD")
			if head == checked {
				t.Fatal("second delivery did not replay on the first")
			}
			equal(t, "replayed delivery queues a batch at landing", len(f.batches()), 1)
			check(t, os.WriteFile(f.heads, nil, 0o600))
			check(t, os.Remove(originalRuns))
			followUp := ""
			if tc.name == "tests" {
				client.before = func() {
					land("third.txt", "third delivery\n")
					land("fourth.txt", "fourth delivery\n")
					followUp = g.run("rev-parse", "HEAD")
					equal(t, "merges during the short pass share its open slot", len(f.batches()), 1)
				}
			}
			worked, err := f.agent.RunOnce(t.Context())
			check(t, err)
			equal(t, "short verifier ran", worked, true)
			equal(t, "one short finding", len(f.told), 1)
			for _, want := range []string{head[:12], first.Handle.Handle, second.Handle.Handle, tc.diagnostic} {
				if !strings.Contains(f.told[0], want) {
					t.Errorf("short finding misses %q: %s", want, f.told[0])
				}
			}
			if followUp != "" {
				equal(t, "one follow-up batch was queued", len(f.batches()), 2)
				// The hook's isolated delivery checks also ran the original test.
				check(t, os.Remove(originalRuns))
				worked, err := f.agent.RunOnce(t.Context())
				check(t, err)
				equal(t, "follow-up verifier ran", worked, true)
				equal(t, "follow-up reports no known failures", len(f.told), 1)
				head = followUp
			}
			if _, err := os.Stat(originalRuns); !os.IsNotExist(err) {
				t.Fatalf("the short pass ran an unchanged test: %v", err)
			}
			f.view(func(r store.Reader) error {
				triggers, err := r.WakeTriggers(t.Context(), "", false)
				if err == nil && !slices.ContainsFunc(triggers, func(tr domain.WakeTrigger) bool {
					return tr.DossierID == second.ID && tr.Cause == domain.WakeClosedFindings
				}) {
					t.Errorf("the coordinator did not receive the combined finding for %s", second.ID)
				}
				return err
			})
			raw, err := os.ReadFile(f.heads)
			check(t, err)
			equal(t, "full script deferred", string(raw), "")
			passes, notices := len(f.batches()), len(f.told)
			f.advance(15 * time.Minute)
			f.sweep()
			equal(t, "full suite still runs on schedule", len(f.batches()), passes+1)
			equal(t, "full suite checked the same head", strings.Join(f.runBatches(), " "), head+" "+head)
			equal(t, "full suite did not report the same failure", len(f.told), notices)
		})
	}
}

// Record the commands sent to the real verifier so the test can inspect the search.
type batchCommandLog struct {
	plugin.Verifier
	calls []plugin.VerifyRequest
}

func (v *batchCommandLog) Verify(ctx context.Context, req plugin.VerifyRequest) (plugin.VerifyResult, error) {
	v.calls = append(v.calls, req)
	// Keep Go's build cache reusable when the same test tree is checked at
	// several commits. Test execution and diagnostics still come from Go.
	flags := req.Env["GOFLAGS"]
	if flags == "" {
		flags = os.Getenv("GOFLAGS")
	}
	env := make(map[string]string, len(req.Env)+1)
	maps.Copy(env, req.Env)
	env["GOFLAGS"] = strings.TrimSpace(flags + " -buildvcs=false -ldflags=-w")
	req.Env = env
	return v.Verifier.Verify(ctx, req)
}

// newShortBatchFixture runs both kinds of pass through the real verifier. batch runs the due pass.
func newShortBatchFixture(t *testing.T, files map[string]string, scripts ...domain.VerifierScript) (*batchFixture, gitRepo, domain.Repository, *batchCommandLog, func(bool, string)) {
	t.Helper()
	f := &batchFixture{fleet: newFleet(t)}
	g := newGitRepo(t)
	for name, source := range files {
		check(t, os.WriteFile(filepath.Join(g.root, name), []byte(source), 0o600))
		g.run("add", name)
	}
	check(t, os.WriteFile(filepath.Join(g.root, "go.mod"), []byte("module example.invalid/batch\n\ngo 1.23\n"), 0o600))
	g.run("add", "go.mod")
	g.commit("initial module")
	repo := f.registerRepo(g)
	roots := map[domain.ID]string{repo.ID: g.root}
	f.start(roots, scripts...)
	const node = "node-both"
	f.reportProbe(node, "pool-batch", 50, true, "", nil)
	casRoot := filepath.Join(filepath.Dir(f.path), "cas")
	objects, err := cas.NewLocal(cas.LocalConfig{Root: casRoot, Clock: f.clock})
	check(t, err)
	f.configure(kernel.Config{CAS: objects, Notifier: inbox.NotifyFunc(func(_ context.Context, _ domain.InboxTier, msg string) (bool, string, error) {
		if strings.HasPrefix(msg, "batch suite") {
			f.told = append(f.told, msg)
		}
		return true, "", nil
	})})
	client := &batchReceiptHook{kernelClient: kernelClient{f: f.fleet, node: nodePrincipal(node)}}
	verifier := &batchCommandLog{Verifier: plugin.NewCommandVerifier(casRoot)}
	f.agent = nodeagent.New(nodeagent.Config{NodeID: node, CASRoot: casRoot, RepoRoots: roots},
		client, nil, nodeagent.NewGitWorktreeManager(t.TempDir()), nil, verifier, f.clock)
	batch := func(short bool, head string) {
		t.Helper()
		verifier.calls = nil
		f.sweep()
		worked, err := f.agent.RunOnce(t.Context())
		check(t, err)
		equal(t, "verifier ran", worked, true)
		if len(verifier.calls) == 0 {
			t.Fatal("no checks ran")
		}
		equal(t, "batch head", verifier.calls[0].Commit, head)
		equal(t, "short pass", verifier.calls[0].Check.ID == "batch-go-build", short)
	}
	return f, g, repo, verifier, batch
}

var fullBatchScript = domain.VerifierScript{ID: "full-suite", Name: "full suite", Spec: "go test -count=1 ./..."}

func TestShortBatchReportsOnlyNewRegressions(t *testing.T) {
	t.Parallel()
	source := func(red, blue string) string {
		return fmt.Sprintf(`package example
import "testing"
func TestRed(t *testing.T) { %s }
func TestBlue(t *testing.T) { %s }
`, red, blue)
	}
	f, g, repo, verifier, batch := newShortBatchFixture(t, map[string]string{"regression_test.go": source("", "")}, fullBatchScript)
	const node = "node-both"
	_, green := f.land(g, repo, "baseline.txt")
	f.advance(15 * time.Minute)
	batch(false, green)
	land := func(label, red, blue string) (domain.Dossier, string) {
		t.Helper()
		f.advance(time.Second)
		check(t, os.WriteFile(filepath.Join(g.root, "regression_test.go"), []byte(source(red, blue)), 0o600))
		g.run("add", "regression_test.go")
		return f.recordLanding(repo, label, g.commit(label), green)
	}
	fail := func(message string) string { return fmt.Sprintf("t.Fatal(%q)", message) }
	_, first := land("first", "", "")
	broken, second := land("second", fail("one"), "")
	_, third := land("third", fail("one"), "")
	batch(true, third)
	equal(t, "second item reopened", f.dossier(broken.ID).Intent.Rev, broken.Intent.Rev+1)
	wantSearch := []string{green, first, second, second, first}
	var search []string
	for _, call := range verifier.calls {
		if call.Commit != third {
			search = append(search, call.Commit)
			if !strings.Contains(call.Check.Spec, "TestRed") || strings.Contains(call.Check.Spec, "TestBlue") {
				t.Errorf("history ran %q, want only TestRed", call.Check.Spec)
			}
		}
	}
	if !slices.Equal(search, wantSearch) {
		t.Errorf("history search = %v, want %v", search, wantSearch)
	}
	equal(t, "one red notice", len(f.told), 1)
	if !strings.Contains(f.told[0], "TestRed) failed at "+broken.Handle.Handle+" ("+second+")") {
		t.Fatalf("notice does not name the proven item: %q", f.told)
	}
	// Keep the repair out of the verifier fixture while it checks later landings.
	worker, _ := f.pullRole(node, domain.RunWorker)
	equal(t, "repair belongs to the proven item", *worker.DossierID, broken.ID)
	_, err := f.l0.ApplySteer(t.Context(), owner, parkRequest(f.dossier(broken.ID)))
	check(t, err)
	snapshot := func() [3]int {
		t.Helper()
		var counts [3]int
		counts[0] = len(f.told)
		f.view(func(r store.Reader) error {
			rows, err := r.Audit(t.Context(), store.AuditFilter{Kinds: []domain.EventKind{domain.EventBatchCulprit, domain.EventFindingOpened}})
			counts[1] = len(rows)
			if err != nil {
				return err
			}
			triggers, err := r.WakeTriggers(t.Context(), "", false)
			counts[2] = len(triggers)
			return err
		})
		return counts
	}
	quiet := func(short bool, head string) {
		t.Helper()
		before := snapshot()
		batch(short, head)
		equal(t, "known failure creates no notice, finding or wake", snapshot(), before)
		for _, call := range verifier.calls {
			equal(t, "known failure skips history", call.Commit, head)
		}
	}
	_, fourth := land("fourth", fail("two"), "")
	quiet(true, fourth)
	_, fifth := land("fifth", fail("three"), "")
	quiet(true, fifth)
	f.advance(15 * time.Minute)
	quiet(false, fifth)

	blue, sixth := land("sixth", fail("three"), fail("another failure"))
	batch(true, sixth)
	equal(t, "one new report", len(f.told), 2)
	if !strings.Contains(f.told[1], "TestBlue") || strings.Contains(f.told[1], "TestRed") {
		t.Fatalf("report should name only TestBlue: %q", f.told[1])
	}

	equal(t, "new culprit reopened", f.dossier(blue.ID).Intent.Rev, blue.Intent.Rev+1)
	_, err = f.l0.ApplySteer(t.Context(), owner, parkRequest(f.dossier(blue.ID)))
	check(t, err)
	quiet(false, sixth)

	// Exercise a passing test while the branch is still red, with no full green
	// receipt to clear the list.
	_, repair := land("repair", `t.Log("repaired")`, fail("another failure"))
	quiet(true, repair)
	_, relapse := land("relapse", fail("three"), fail("another failure"))
	batch(false, relapse)
	equal(t, "the returning failure was reported", len(f.told), 3)
	if !strings.Contains(f.told[2], "TestRed") || strings.Contains(f.told[2], "TestBlue") {
		t.Fatalf("report should name only TestRed: %q", f.told[2])
	}
}

func TestShortBatchStartsFromTheLastGreenPass(t *testing.T) {
	t.Parallel()
	land := func(f *batchFixture, g gitRepo, repo domain.Repository, file, source string) (domain.Dossier, string) {
		t.Helper()
		f.advance(time.Second)
		check(t, os.WriteFile(filepath.Join(g.root, file), []byte(source), 0o600))
		g.run("add", file)
		base := g.run("rev-parse", "HEAD")
		return f.recordLanding(repo, file, g.commit(file), base)
	}
	newTest := func(name, body string) string {
		return fmt.Sprintf("package example\nimport \"testing\"\nfunc Test%s(t *testing.T) { %s }\n", name, body)
	}

	t.Run("without a full suite", func(t *testing.T) {
		t.Parallel()
		f, g, repo, verifier, batch := newShortBatchFixture(t, nil)
		_, one := land(f, g, repo, "one_test.go", newTest("One", ""))
		batch(true, one)
		_, two := land(f, g, repo, "two_test.go", newTest("Two", ""))
		batch(true, two)
		broken, three := land(f, g, repo, "three_test.go", newTest("Three", `t.Fatal("broken")`))
		batch(true, three)
		for _, call := range verifier.calls {
			if strings.Contains(call.Check.Spec, "TestOne") || strings.Contains(call.Check.Spec, "TestTwo") {
				t.Errorf("the pass ran %q, want only tests changed since the last green pass", call.Check.Spec)
			}
		}
		equal(t, "one red notice", len(f.told), 1)
		if !strings.Contains(f.told[0], "TestThree) failed at "+broken.Handle.Handle+" ("+three+")") || strings.Contains(f.told[0], one[:12]) {
			t.Errorf("notice should name only the merge since the last green pass: %q", f.told[0])
		}
		equal(t, "the proven item reopened", f.dossier(broken.ID).Intent.Rev, broken.Intent.Rev+1)
	})

	t.Run("beside a full suite", func(t *testing.T) {
		t.Parallel()
		f, g, repo, _, batch := newShortBatchFixture(t, map[string]string{
			"value.go": "package example\nconst value = 1\n", "value_test.go": newTest("Value", `if value != 1 { t.Fatal(value) }`),
		}, fullBatchScript)
		_, green := f.land(g, repo, "baseline.txt")
		f.advance(15 * time.Minute)
		batch(false, green)
		broken, head := land(f, g, repo, "value.go", "package example\nconst value = 2\n")
		batch(true, head) // no changed test, so the short pass is green
		f.advance(15 * time.Minute)
		batch(false, head)
		equal(t, "the full suite searched from its own green commit", f.dossier(broken.ID).Intent.Rev, broken.Intent.Rev+1)
		equal(t, "one red notice", len(f.told), 1)
		f.pullRole("node-both", domain.RunWorker) // keep the repair out of the verifier fixture
		_, err := f.l0.ApplySteer(t.Context(), owner, parkRequest(f.dossier(broken.ID)))
		check(t, err)
		_, head = land(f, g, repo, "other_test.go", newTest("Other", ""))
		batch(true, head)
		batch(false, head)
		_, head = land(f, g, repo, "value_test.go", newTest("Value", `if value != 1 { t.Fatal("changed", value) }`))
		batch(true, head)
		equal(t, "a green short pass leaves the failure known", len(f.told), 1)
	})
}
