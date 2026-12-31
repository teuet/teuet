package nodeagent

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
)

// TestReworkOfSeveralRepositories: a worker repeats the entry of a landed repository, gets the
// others on top of their earlier commits, and keeps the commit of one it had nothing to change in.
func TestReworkOfSeveralRepositories(t *testing.T) {
	cas := t.TempDir()
	roots := map[domain.ID]string{"landed": testRepository(t), "changed": testRepository(t), "kept": testRepository(t)}
	order := []domain.ID{"landed", "changed", "kept"}
	earlier := map[domain.ID]domain.Hash{}
	pull := kernel.PullLeaseResult{RepoIDs: order, DeliverySHA256s: earlier, LandedRepoIDs: []domain.ID{"landed"},
		RepoDirs: map[domain.ID]string{"landed": "1-app", "changed": "2-app", "kept": "3-app"}}
	for _, id := range order {
		stored, err := plugin.PutCommit(cas, commitFiles(t, roots[id], "main", "docs/guide.md=earlier "+string(id)))
		if err != nil {
			t.Fatal(err)
		}
		earlier[id] = stored.SHA256
		pull.PathClaims = append(pull.PathClaims, domain.PathClaim{RepoID: id})
	}
	started, changes := 0, true
	runtime := &fakeRuntime{startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
		if started++; started == 2 && changes {
			writeFile(t, req.CWD, "main.go", "package app\n")
			testGit(t, req.CWD, "add", "main.go")
			testGit(t, req.CWD, "commit", "-m", "correct the change")
		}
		if !changes {
			return emit(plugin.Event{Output: "main removed the guide", Exit: &plugin.ExitEvent{}})
		}
		return emit(plugin.Event{Exit: &plugin.ExitEvent{}})
	}}
	a := New(Config{NodeID: "node", CASRoot: cas, RepoRoots: roots, Runtimes: []RuntimeSpec{{Name: "fake", Command: "fake"}}}, &fakeKernelClient{},
		&fakeHost{runtimes: map[string]*fakeRuntime{"fake": runtime}, qualifyRes: map[string]plugin.ProbeSuiteResult{"fake": {Passed: true}}}, NewGitWorktreeManager(t.TempDir()), nil, nil, fixedClock{baseTime}).(*agent)
	if err := a.Qualify(t.Context()); err != nil {
		t.Fatal(err)
	}
	run := domain.Run{ID: "rework", DossierID: ptr(domain.ID("dossier")), Role: domain.RunWorker, Runtime: "fake", LeaseEpoch: 1}
	got := a.executeRun(t.Context(), run, pull)
	if got.Outcome != domain.RunSucceeded || len(got.RepoDeliveries) != 3 || started != 3 {
		t.Fatalf("receipt = %+v after %d starts", got, started)
	}
	for i, id := range order {
		entry := got.RepoDeliveries[i]
		if entry.RepoID != id || (entry.CommitSHA256 == earlier[id]) != (id != "changed") {
			t.Fatalf("entry %d = %+v, earlier %s", i, entry, earlier[id])
		}
	}
	if got.ChangedPaths != nil || !slices.ContainsFunc(got.FileStats, func(s domain.FileStat) bool { return s.Path == "2-app/main.go" }) {
		t.Fatalf("paths = %v, want none for a partial list; stats = %v, want those of the change", got.ChangedPaths, got.FileStats)
	}
	if !domain.ValidDigest(got.PatchIdentity) {
		t.Fatalf("PatchIdentity = %q, want valid manifest patch identity", got.PatchIdentity)
	}
	wantPatches := map[domain.ID]domain.Hash{}
	for _, entry := range got.RepoDeliveries {
		oid, err := plugin.ReadCommit(cas, entry.CommitSHA256)
		if err != nil {
			t.Fatal(err)
		}
		base := testGit(t, roots[entry.RepoID], "rev-parse", oid+"^")
		if entry.RepoID == "changed" {
			base = testGit(t, roots[entry.RepoID], "rev-parse", "main")
		}
		wantPatches[entry.RepoID] = merge.PatchIdentity(t.Context(), roots[entry.RepoID], base, oid)
	}
	if want := merge.ManifestPatchIdentity(wantPatches); got.PatchIdentity != want {
		t.Fatalf("PatchIdentity = %q, want %q", got.PatchIdentity, want)
	}
	// The earlier commit of one repository no longer applies, and the worker says why it stops.
	testGit(t, roots["changed"], "checkout", "main")
	writeFile(t, roots["changed"], "docs/guide.md", "other text\n")
	testGit(t, roots["changed"], "add", "docs/guide.md")
	testGit(t, roots["changed"], "commit", "-m", "conflicting change")
	changes, run.ID = false, "idle"
	if got := a.executeRun(t.Context(), run, pull); got.Outcome != domain.RunFailed || got.ErrorClass != string(plugin.ErrorFailure) ||
		got.UnchangedDelivery != "" || !strings.HasPrefix(got.ErrorMessage, domain.NoCommitMessage+": main removed the guide") {
		t.Fatalf("a run without any change = %+v", got)
	}
}

// TestWithdrawOneOfSeveralRepositories: the commit of one repository is off its branch, so the
// receipt hands in neither the change nor the kept commit of the other.
func TestWithdrawOneOfSeveralRepositories(t *testing.T) {
	cas := t.TempDir()
	roots := map[domain.ID]string{"changed": testRepository(t), "dropped": testRepository(t)}
	pull := kernel.PullLeaseResult{RepoIDs: []domain.ID{"changed", "dropped"}, DeliverySHA256s: map[domain.ID]domain.Hash{}}
	for _, id := range pull.RepoIDs {
		stored, err := plugin.PutCommit(cas, commitFiles(t, roots[id], "main", "docs/guide.md=earlier "+string(id)))
		if err != nil {
			t.Fatal(err)
		}
		pull.DeliverySHA256s[id] = stored.SHA256
		pull.PathClaims = append(pull.PathClaims, domain.PathClaim{RepoID: id})
	}
	started := 0
	runtime := &fakeRuntime{startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
		if started++; started == 1 {
			writeFile(t, req.CWD, "main.go", "package app\n")
			testGit(t, req.CWD, "add", "main.go")
			testGit(t, req.CWD, "commit", "-m", "correct the change")
		} else {
			testGit(t, req.CWD, "reset", "--hard", "HEAD^")
		}
		return emit(plugin.Event{Output: "dropped the guide", Exit: &plugin.ExitEvent{}})
	}}
	a := New(Config{NodeID: "node", CASRoot: cas, RepoRoots: roots, Runtimes: []RuntimeSpec{{Name: "fake", Command: "fake"}}}, &fakeKernelClient{},
		&fakeHost{runtimes: map[string]*fakeRuntime{"fake": runtime}, qualifyRes: map[string]plugin.ProbeSuiteResult{"fake": {Passed: true}}}, NewGitWorktreeManager(t.TempDir()), nil, nil, fixedClock{baseTime}).(*agent)
	if err := a.Qualify(t.Context()); err != nil {
		t.Fatal(err)
	}
	run := domain.Run{ID: "rework", DossierID: ptr(domain.ID("dossier")), Role: domain.RunWorker, Runtime: "fake", LeaseEpoch: 1}
	got := a.executeRun(t.Context(), run, pull)
	if got.Outcome != domain.RunSucceeded || got.DeliverySHA256 != nil || got.UnchangedDelivery != "" || len(got.Artifacts)+len(got.RepoDeliveries) != 0 ||
		!strings.HasPrefix(got.ErrorMessage, domain.NoCommitMessage+": dropped the guide") || started != 2 {
		t.Fatalf("receipt = %+v after %d starts", got, started)
	}
}

// TestReworkOfSeveralRepositoriesMultiCommitLanded verifies that a repeated landed repository
// with multiple commits preserves its full original patch identity rather than hashing tip^..tip.
func TestReworkOfSeveralRepositoriesMultiCommitLanded(t *testing.T) {
	cas := t.TempDir()
	roots := map[domain.ID]string{"landed": testRepository(t), "changed": testRepository(t)}
	order := []domain.ID{"landed", "changed"}

	// Create two commits in the landed repository.
	baseLanded := testGit(t, roots["landed"], "rev-parse", "main")
	testGit(t, roots["landed"], "checkout", "-b", "delivery-landed", "main")
	writeFile(t, roots["landed"], "first.txt", "first commit\n")
	testGit(t, roots["landed"], "add", "first.txt")
	testGit(t, roots["landed"], "commit", "-m", "first commit")
	midLanded := testGit(t, roots["landed"], "rev-parse", "HEAD")
	writeFile(t, roots["landed"], "second.txt", "second commit\n")
	testGit(t, roots["landed"], "add", "second.txt")
	testGit(t, roots["landed"], "commit", "-m", "second commit")
	tipLanded := testGit(t, roots["landed"], "rev-parse", "HEAD")
	testGit(t, roots["landed"], "checkout", "main")
	testGit(t, roots["landed"], "merge", "--ff-only", tipLanded)

	fullLandedPatch := merge.PatchIdentity(t.Context(), roots["landed"], baseLanded, tipLanded)
	lastOnlyPatch := merge.PatchIdentity(t.Context(), roots["landed"], midLanded, tipLanded)
	if fullLandedPatch == "" || fullLandedPatch == lastOnlyPatch {
		t.Fatalf("full patch %q should differ from tip^..tip %q", fullLandedPatch, lastOnlyPatch)
	}

	landedArt, err := plugin.PutCommit(cas, tipLanded)
	if err != nil {
		t.Fatal(err)
	}
	changedBase := testGit(t, roots["changed"], "rev-parse", "main")
	changedTip := commitFiles(t, roots["changed"], "main", "app.go=package app\n")
	changedArt, err := plugin.PutCommit(cas, changedTip)
	if err != nil {
		t.Fatal(err)
	}
	origChangedPatch := merge.PatchIdentity(t.Context(), roots["changed"], changedBase, changedTip)
	origPatches := map[domain.ID]domain.Hash{"landed": fullLandedPatch, "changed": origChangedPatch}
	origManifestPatch := merge.ManifestPatchIdentity(origPatches)

	// Advance main in changed repo with an unrelated commit so rework replays on a newer base.
	testGit(t, roots["changed"], "checkout", "main")
	writeFile(t, roots["changed"], "unrelated.txt", "upstream\n")
	testGit(t, roots["changed"], "add", "unrelated.txt")
	testGit(t, roots["changed"], "commit", "-m", "upstream change")

	pull := kernel.PullLeaseResult{
		RepoIDs:                 order,
		PathClaims:              []domain.PathClaim{{RepoID: "landed"}, {RepoID: "changed"}},
		LandedRepoIDs:           []domain.ID{"landed"},
		DeliverySHA256s:         map[domain.ID]domain.Hash{"landed": landedArt.SHA256, "changed": changedArt.SHA256},
		DeliveryPatchIdentities: origPatches,
		RepoDirs:                map[domain.ID]string{"landed": "1-landed", "changed": "2-changed"},
	}
	runtime := &fakeRuntime{startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
		if strings.Contains(req.Prompt, "only the changes for repository landed") {
			return emit(plugin.Event{Exit: &plugin.ExitEvent{}})
		}
		// Rebase the changed repo onto the new main with the identical patch.
		testGit(t, req.CWD, "reset", "--hard", "main")
		writeFile(t, req.CWD, "app.go", "package app\n")
		testGit(t, req.CWD, "add", "app.go")
		testGit(t, req.CWD, "commit", "-m", "replay identical change")
		return emit(plugin.Event{Exit: &plugin.ExitEvent{}})
	}}
	a := New(Config{NodeID: "node", CASRoot: cas, RepoRoots: roots, Runtimes: []RuntimeSpec{{Name: "fake", Command: "fake"}}}, &fakeKernelClient{},
		&fakeHost{runtimes: map[string]*fakeRuntime{"fake": runtime}, qualifyRes: map[string]plugin.ProbeSuiteResult{"fake": {Passed: true}}}, NewGitWorktreeManager(t.TempDir()), nil, nil, fixedClock{baseTime}).(*agent)
	if err := a.Qualify(t.Context()); err != nil {
		t.Fatal(err)
	}
	run := domain.Run{ID: "rework-multi", DossierID: ptr(domain.ID("dossier")), Role: domain.RunWorker, Runtime: "fake", LeaseEpoch: 1, Cause: domain.RunCauseFailedCheck}
	got := a.executeRun(t.Context(), run, pull)
	if got.Outcome != domain.RunSucceeded {
		t.Fatalf("receipt = %+v", got)
	}
	if got.PatchIdentity != origManifestPatch {
		t.Fatalf("PatchIdentity = %q, want %q (full two-commit landed patch)", got.PatchIdentity, origManifestPatch)
	}
	if got.RepoPatchIdentities["landed"] != fullLandedPatch {
		t.Fatalf("RepoPatchIdentities[landed] = %q, want %q", got.RepoPatchIdentities["landed"], fullLandedPatch)
	}
}

// TestObservedManifest: other content in one repository changes only its entry.
func TestObservedManifest(t *testing.T) {
	a := &agent{cfg: Config{CASRoot: t.TempDir()}}
	entries := []domain.RepositoryDelivery{{RepoID: "first", CommitSHA256: "one"}, {RepoID: "second", CommitSHA256: "two"}}
	raw, _ := json.Marshal(entries)
	commit := domain.Artifact{SHA256: "edited", Type: domain.ArtifactCommit}
	out := kernel.ResolveSideEffectRequest{ObservedArtifact: &commit}
	if err := a.observedManifest(kernel.ExternalChange{RepoID: "first", Manifest: string(raw)}, &out); err != nil {
		t.Fatal(err)
	}
	entries[0].CommitSHA256 = "edited"
	if !slices.Equal(out.RepoDeliveries, entries) || out.ObservedArtifact.SHA256 != domain.SHA256Hex(plugin.DeliveryManifest(entries, "")) ||
		!slices.Equal(out.ObservedFiles, []domain.Artifact{commit}) {
		t.Fatalf("report = %+v", out)
	}
}
