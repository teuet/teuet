package nodeagent

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

// TestReworkOfSeveralRepositories: a worker repeats the entry of a landed repository, gets the
// others on top of their earlier commits, and keeps the commit of one it had nothing to change in.
func TestReworkOfSeveralRepositories(t *testing.T) {
	cas := t.TempDir()
	roots := map[domain.ID]string{"landed": testRepository(t), "changed": testRepository(t), "kept": testRepository(t)}
	order := []domain.ID{"landed", "changed", "kept"}
	earlier := map[domain.ID]domain.Hash{}
	pull := kernel.PullLeaseResult{RepoIDs: order, DeliverySHA256s: earlier,
		RepoDirs: map[domain.ID]string{"landed": "1-app", "changed": "2-app", "kept": "3-app"}}
	for _, id := range order {
		stored, err := plugin.PutCommit(cas, commitFiles(t, roots[id], "main", "docs/guide.md=earlier "+string(id)))
		if err != nil {
			t.Fatal(err)
		}
		earlier[id] = stored.SHA256
		if id != "landed" {
			pull.PathClaims = append(pull.PathClaims, domain.PathClaim{RepoID: id})
		}
	}
	started, changes := 0, true
	runtime := &fakeRuntime{startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
		if started++; started == 1 && changes {
			writeFile(t, req.CWD, "main.go", "package app\n")
			testGit(t, req.CWD, "add", "main.go")
			testGit(t, req.CWD, "commit", "-m", "correct the change")
		}
		return emit(plugin.Event{Exit: &plugin.ExitEvent{}})
	}}
	a := New(Config{NodeID: "node", CASRoot: cas, RepoRoots: roots, Runtimes: []RuntimeSpec{{Name: "fake", Command: "fake"}}}, &fakeKernelClient{},
		&fakeHost{runtimes: map[string]*fakeRuntime{"fake": runtime}, qualifyRes: map[string]plugin.ProbeSuiteResult{"fake": {Passed: true}}},
		nil, NewGitWorktreeManager(t.TempDir()), nil, nil, fixedClock{baseTime}).(*agent)
	if err := a.Qualify(t.Context()); err != nil {
		t.Fatal(err)
	}
	run := domain.Run{ID: "rework", DossierID: ptr(domain.ID("dossier")), Role: domain.RunWorker, Runtime: "fake", LeaseEpoch: 1}
	got := a.executeWorkerRun(t.Context(), run, pull)
	if got.Outcome != domain.RunSucceeded || len(got.RepoDeliveries) != 3 || started != 2 {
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
	changes, run.ID = false, "idle"
	if got := a.executeWorkerRun(t.Context(), run, pull); got.Outcome != domain.RunFailed || got.ErrorClass != string(plugin.ErrorFailure) {
		t.Fatalf("a run without any change = %+v", got)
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
	if !slices.Equal(out.RepoDeliveries, entries) || out.ObservedArtifact.SHA256 != domain.SHA256Hex(plugin.DeliveryManifest(entries)) ||
		!slices.Equal(out.ObservedFiles, []domain.Artifact{commit}) {
		t.Fatalf("report = %+v", out)
	}
}
