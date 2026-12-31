package integration

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
)

// reporter is a runtime that leaves a commit and a report. Its first review rejects the report,
// and the rework then changes nothing but the report.
type reporter struct {
	*committer
	mu       sync.Mutex
	item     domain.ID
	stops    bool // the first worker run of item ends in a failure after its commit
	target   gitRepo
	earlier  []string // the report each worker run of item found
	reviewed []string // the report each review read
	upstream string   // the report the dependent item read
}

var (
	deliveredAt = regexp.MustCompile(`They are read-only in (\S+): report\.md\.`)
	upstreamAt  = regexp.MustCompile(`files read-only in (\S+)`)
)

func (r *reporter) StartRuntime(context.Context, string, ...string) (plugin.Runtime, error) {
	return r, nil
}

func (r *reporter) Resume(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
	return r.Start(ctx, req, emit)
}

func (r *reporter) Start(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	answer := func(text string) error {
		if err := emit(plugin.Event{Output: text}); err != nil {
			return err
		}
		return emit(plugin.Event{Exit: &plugin.ExitEvent{}})
	}
	own := domain.ID(req.Env["TEUET_DOSSIER_ID"]) == r.item
	if domain.RunRole(req.Env["TEUET_RUN_ROLE"]) == domain.RunReviewer {
		if !own {
			return answer("work.txt:1 looks right.\nReview-Disposition: approve")
		}
		m := deliveredAt.FindStringSubmatch(req.Prompt)
		if m == nil {
			return answer("no files\nReview-Disposition: request_changes")
		}
		body, err := os.ReadFile(filepath.Join(m[1], "report.md"))
		if err != nil {
			return err
		}
		r.reviewed = append(r.reviewed, string(body))
		if string(body) == "first\n" {
			// Reject only what already landed.
			for r.target.run("rev-list", "--count", "main") == "1" {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(10 * time.Millisecond):
				}
			}
			return answer("Finding: ordinary | goal_unmet | 1 | report.md:1 | the report says too little\nReview-Disposition: request_changes")
		}
		return answer("report.md:1 says enough.\nReview-Disposition: approve")
	}
	report := filepath.Join(req.Env["TEUET_OUTPUT_DIR"], "report.md")
	if own {
		body, _ := os.ReadFile(report)
		r.earlier = append(r.earlier, string(body))
		next := "first\n"
		if len(r.earlier) > 1 || r.stops {
			next = "second\n"
		}
		if err := os.WriteFile(report, []byte(next), 0o600); err != nil {
			return err
		}
		if len(r.earlier) > 1 {
			return answer("Only the report changed.")
		}
	} else if m := upstreamAt.FindStringSubmatch(req.Prompt); m != nil {
		body, err := os.ReadFile(filepath.Join(m[1], "report.md"))
		if err != nil {
			return err
		}
		r.upstream = string(body)
	}
	cmd := exec.CommandContext(ctx, "sh", "-c", `echo line >> work.txt && git add work.txt && git commit --quiet -m "Add a line"`)
	cmd.Dir = req.CWD
	if err := cmd.Run(); err != nil {
		return err
	}
	if own && r.stops {
		return emit(plugin.Event{Error: &plugin.RuntimeError{Class: plugin.ErrorFailure, Message: "run_wall_exceeded"}})
	}
	return answer("done")
}

// newReportFleet runs a node whose worker and reviewer are a reporter, for one item with a
// repository. confirmed waits until an item is.
func newReportFleet(t *testing.T, stops bool) (f *fleet, git gitRepo, runtime *reporter, draft domain.DossierDraft, d domain.Dossier, confirmed func(domain.ID) domain.DossierView) {
	t.Helper()
	f = newFleet(t)
	git = newGitRepo(t)
	git.commit("base")
	repo := f.registerRepo(git)
	const node = domain.ID("node-1")
	f.setCap(1000)
	f.registerNode(node, []domain.ID{repo.ID})
	f.reportProbe(node, "pool-1", 99, true, "", nil)
	tier := domain.ComplexityS
	draft = domain.DossierDraft{
		KRID: f.kr(), Owner: owner.ID, ComplexityTier: &tier, RepoTargets: []domain.RepoTarget{{RepoID: repo.ID}},
		Intent: domain.IntentDraft{Goal: "Change the code and report", Acceptance: []domain.Check{
			{ID: "check-1", Kind: domain.CheckProbe, Spec: "true", Required: true},
			{ID: "check-2", Kind: domain.CheckReview, Spec: "Review the delivery", Required: true},
		}},
	}
	d, err := f.l0.CreateDossier(f.ctx(), owner, draft)
	check(t, err)
	runtime = &reporter{committer: &committer{}, item: d.ID, target: git, stops: stops}
	casRoot := filepath.Join(filepath.Dir(f.path), "cas")
	agent := nodeagent.New(nodeagent.Config{
		NodeID: node, CASRoot: casRoot, HeartbeatInterval: 100 * time.Millisecond, PollInterval: 10 * time.Millisecond,
		RepoRoots: map[domain.ID]string{repo.ID: git.root},
		Runtimes:  []nodeagent.RuntimeSpec{{Name: m1Runtime, PoolID: "pool-1", Command: "in-process", ModelCapabilities: fixtureModels(domain.TierLow, domain.TierMid, domain.TierHigh)}},
	}, kernelClient{f: f, node: nodePrincipal(node), beats: true}, runtime, nodeagent.NewGitWorktreeManager(t.TempDir()), f.runner(node), plugin.NewCommandVerifier(casRoot), f.clock)
	claim, drain := context.WithCancel(f.ctx())
	done := make(chan error, 1)
	go func() { done <- agent.Run(claim, f.ctx()) }()
	t.Cleanup(func() { drain(); <-done })

	confirmed = func(id domain.ID) domain.DossierView {
		t.Helper()
		var view domain.DossierView
		defer func() {
			if t.Failed() {
				t.Logf("item %s waits on %+v %+v", view.Dossier.State, view.Wait, view.Wait.Detail)
				for _, run := range view.Runs {
					t.Logf("%s %s: %s %s", run.ID, run.Role, run.ErrorClass, run.ErrorMessage)
				}
			}
		}()
		awaitM3(t, "a confirmed item", func() bool {
			f.sweep()
			view = f.viewDossier(id)
			return view.Dossier.State == domain.DossierConfirmed
		})
		return view
	}
	return f, git, runtime, draft, d, confirmed
}

func TestStoppedWorkerDeliversItsFiles(t *testing.T) {
	_, git, runtime, _, d, confirmed := newReportFleet(t, true)
	view := confirmed(d.ID)
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	equal(t, "files each review read", strings.Join(runtime.reviewed, "|"), "second\n")
	equal(t, "files on the target branch", git.run("ls-tree", "--name-only", "main"), "fixture.txt\nwork.txt")
	if view.DeliveryFiles == "" || view.Deliveries != 1 {
		t.Fatalf("delivery files %q after %d deliveries", view.DeliveryFiles, view.Deliveries)
	}
}

func TestItemDeliversFilesBesideItsCommit(t *testing.T) {
	f, git, runtime, draft, d, confirmed := newReportFleet(t, false)
	view := confirmed(d.ID)

	runtime.mu.Lock()
	equal(t, "files each worker run found", strings.Join(runtime.earlier, "|"), "|first\n")
	equal(t, "files each review read", strings.Join(runtime.reviewed, "|"), "first\n|second\n")
	runtime.mu.Unlock()
	equal(t, "files on the target branch", git.run("ls-tree", "--name-only", "main"), "fixture.txt\nwork.txt")
	equal(t, "commits on the target branch", git.run("rev-list", "--count", "main"), "2")
	merges := 0
	for _, se := range view.SideEffects {
		if se.Action == domain.ActionMerge {
			merges++
		}
	}
	equal(t, "landings", merges, 1)
	if view.DeliveryFiles == "" || view.Deliveries != 2 {
		t.Fatalf("delivery files %q after %d deliveries", view.DeliveryFiles, view.Deliveries)
	}

	draft.KRID, draft.DependsOn, draft.Intent.Goal = f.kr(), []domain.ID{d.ID}, "Build on the report"
	draft.Intent.Acceptance = draft.Intent.Acceptance[:1]
	next, err := f.l0.CreateDossier(f.ctx(), owner, draft)
	check(t, err)
	confirmed(next.ID)
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	equal(t, "report of the upstream item", runtime.upstream, "second\n")
}

func TestSeveralRepositoriesDeliverOneReport(t *testing.T) {
	fake, err := buildFakePublisher()
	check(t, err)
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	x := newSeveralDrill(t, bin, fake, 0, 1)
	x.runtime.report = true
	x.settled()
	view := x.viewDossier(x.item)
	if view.DeliveryFiles == "" {
		t.Fatal("the delivery holds no files")
	}
	for i := range x.git {
		equal(t, "files on the target branch", x.git[i].run("ls-tree", "--name-only", "main"), "fixture.txt\nwork.txt")
	}
}
