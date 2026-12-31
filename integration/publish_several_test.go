package integration

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

// committer is a runtime whose every run leaves one commit in the worktree it gets.
type committer struct {
	mu   sync.Mutex
	runs []string  // the prompt of each worker run
	keep domain.ID // a repository whose content is right already: its runs change nothing
	// report makes each worker run leave a file beside its commit.
	report bool
}

func (c *committer) StartRuntime(context.Context, string, ...string) (plugin.Runtime, error) {
	return c, nil
}
func (c *committer) QualifyRuntime(context.Context, plugin.Runtime, plugin.ProbeRequest) (plugin.ProbeSuiteResult, error) {
	return plugin.ProbeSuiteResult{Passed: true, WorkspaceWrite: true, CompoundCommand: true, GitCommit: true, ReceiptDelivery: true, SessionCaptured: true}, nil
}
func (c *committer) Handshake() plugin.Handshake {
	return plugin.Handshake{Kind: plugin.KindRuntime, ContractVersion: plugin.ContractVersion}
}
func (c *committer) Probe(context.Context, plugin.ProbeRequest) (plugin.ProbeResponse, error) {
	units := 99
	return plugin.ProbeResponse{OK: true, RemainingUnits: &units, CapacityUnits: &units}, nil
}
func (c *committer) Resume(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
	return c.Start(ctx, req, emit)
}
func (c *committer) Close() error      { return nil }
func (c *committer) Pgid() (int, bool) { return 0, false }

func (c *committer) Start(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
	if domain.RunRole(req.Env["TEUET_RUN_ROLE"]) == domain.RunReviewer {
		if err := emit(plugin.Event{Output: "1-checkout/work.txt:1 and 2-checkout/work.txt:1 look right.\nReview-Disposition: approve"}); err != nil {
			return err
		}
		return emit(plugin.Event{Exit: &plugin.ExitEvent{}})
	}
	if c.report {
		if err := os.WriteFile(filepath.Join(req.Env["TEUET_OUTPUT_DIR"], "report.md"), []byte("both changed\n"), 0o600); err != nil {
			return err
		}
	}
	c.mu.Lock()
	c.runs = append(c.runs, req.Prompt)
	done := c.keep != "" && strings.Contains(req.Prompt, "only the changes for repository "+string(c.keep))
	c.mu.Unlock()
	if done {
		return emit(plugin.Event{Exit: &plugin.ExitEvent{}})
	}
	cmd := exec.CommandContext(ctx, "sh", "-c", `echo line >> work.txt && git add work.txt && git commit --quiet -m "Add a line"`)
	cmd.Dir = req.CWD
	if err := cmd.Run(); err != nil {
		return err
	}
	return emit(plugin.Event{Exit: &plugin.ExitEvent{}})
}

// severalDrill runs one item over two repositories through the real node loops, Git and the fake
// publisher, which sits behind a wrapper that logs every request.
type severalDrill struct {
	*fleet
	repos      [2]domain.Repository
	git        [2]gitRepo
	item       domain.ID
	node       domain.ID
	cas        string
	runtime    *committer
	fake       string
	outsideDir string
	log        string
}

func severalTarget(i int) string {
	return "example.invalid/" + []string{"alice", "bob"}[i] + "/project:main"
}

// newSeveralDrill registers two repositories. One that is named in local merges locally.
func newSeveralDrill(t *testing.T, bin, fake string, local ...int) *severalDrill {
	t.Helper()
	dir := t.TempDir()
	x := &severalDrill{fleet: newFleet(t), node: "node-1", fake: fake,
		outsideDir: dir, log: filepath.Join(dir, "requests"), runtime: &committer{}}
	x.cas = filepath.Join(filepath.Dir(x.path), "cas")
	name := "several-" + x.ids.prefix
	script := fmt.Sprintf("#!/bin/sh\nexport TEUET_FAKE_PUBLISHER_DIR='%s'\nhead -n 1 | tee -a '%s' | '%s'\n", dir, x.log, fake)
	check(t, os.WriteFile(filepath.Join(bin, "teuet-publisher-"+name), []byte(script), 0o755))
	x.setCap(1000)
	var targets []domain.RepoTarget
	for i := range x.repos {
		x.git[i] = newGitRepo(t)
		x.git[i].commit("base")
		x.repos[i] = x.registerRepo(x.git[i])
		entry := domain.PublicationTarget{Branch: "refs/heads/main", PublishTo: name + "=" + severalTarget(i)}
		for _, j := range local {
			if i == j {
				entry.PublishTo = ""
			}
		}
		check(t, x.db.Update(x.ctx(), func(tx store.Tx) error {
			repo, err := tx.Repository(x.ctx(), x.repos[i].ID)
			if err != nil {
				return err
			}
			repo.Targets, repo.Rev = []domain.PublicationTarget{entry}, repo.Rev+1
			return tx.UpdateRepository(x.ctx(), repo.Rev-1, repo, domain.AuditRow{EventID: x.ids.NewID(), Kind: domain.EventRepoBound,
				EntityKind: domain.EntityRepository, EntityID: repo.ID, Actor: owner, At: x.clock.at})
		}))
		targets = append(targets, domain.RepoTarget{RepoID: x.repos[i].ID})
	}
	x.registerNode(x.node, []domain.ID{x.repos[0].ID, x.repos[1].ID})
	x.reportProbe(x.node, "pool-1", 99, true, "", nil)
	tier := domain.ComplexityS
	d := x.create(domain.DossierDraft{
		KRID: x.kr(), Owner: owner.ID, ComplexityTier: &tier, RepoTargets: targets,
		Intent: domain.IntentDraft{Goal: "Change two repositories", Acceptance: []domain.Check{{ID: "check-1", Kind: domain.CheckProbe, Spec: "true", Required: true}}},
	})
	x.item = d.ID
	return x
}

func (x *severalDrill) create(draft domain.DossierDraft) domain.Dossier {
	x.t.Helper()
	d, err := x.l0.CreateDossier(x.ctx(), owner, draft)
	check(x.t, err)
	return d
}

// start runs a new node process, which knows only its CAS and its checkouts. It ends with the run
// it holds when stop is called.
func (x *severalDrill) start() (stop func()) {
	x.t.Helper()
	x.advance(10 * time.Minute) // past the wait between two questions to the publisher
	x.reportProbe(x.node, "pool-1", 99, true, "", nil)
	client := kernelClient{f: x.fleet, node: nodePrincipal(x.node), beats: true}
	agent := nodeagent.New(nodeagent.Config{
		NodeID: x.node, CASRoot: x.cas, HeartbeatInterval: 100 * time.Millisecond, PollInterval: 10 * time.Millisecond,
		RepoRoots: map[domain.ID]string{x.repos[0].ID: x.git[0].root, x.repos[1].ID: x.git[1].root},
		Runtimes:  []nodeagent.RuntimeSpec{{Name: m1Runtime, PoolID: "pool-1", Command: "in-process", ModelCapabilities: fixtureModels(domain.TierLow, domain.TierMid, domain.TierHigh)}},
	}, client, x.runtime, nodeagent.NewGitWorktreeManager(x.t.TempDir()), x.runner(x.node), plugin.NewCommandVerifier(x.cas), x.clock)
	claim, drain := context.WithCancel(x.ctx())
	done := make(chan error, 1)
	go func() { done <- agent.Run(claim, x.ctx()) }()
	return func() { drain(); <-done }
}

// states runs the node until the two repositories are reported in these states; "" is any state.
func (x *severalDrill) states(first, second string) []domain.RepositoryPublication {
	x.t.Helper()
	return x.reach(first, second, false)
}

func (x *severalDrill) reach(first, second string, confirmed bool) []domain.RepositoryPublication {
	x.t.Helper()
	stop := x.start()
	var view domain.DossierView
	defer func() {
		stop()
		if x.t.Failed() {
			x.t.Logf("item %s waits on %+v %+v, repositories %+v", view.Dossier.State, view.Wait, view.Wait.Detail, view.Repositories)
			for _, run := range view.Runs {
				x.t.Logf("%s %s epoch %d ended %v: %v %s %s", run.ID, run.Role, run.LeaseEpoch, run.EndedAt != nil, run.Outcome != nil && *run.Outcome == domain.RunSucceeded, run.ErrorClass, run.ErrorMessage)
			}
		}
	}()
	awaitM3(x.t, first+" and "+second, func() bool {
		x.sweep()
		view = x.viewDossier(x.item)
		return len(view.Repositories) == 2 &&
			(first == "" || view.Repositories[0].State == first) &&
			(second == "" || view.Repositories[1].State == second) &&
			(!confirmed || view.Dossier.State == domain.DossierConfirmed)
	})
	return view.Repositories
}

// settled runs the node until the item is confirmed.
func (x *severalDrill) settled() {
	x.t.Helper()
	x.reach("landed", "landed", true)
}

// outside plays the people on the external side of the open change of repository i.
func (x *severalDrill) outside(i int, verb ...string) {
	x.t.Helper()
	for _, se := range x.viewDossier(x.item).SideEffects {
		if se.State == domain.SideEffectSubmitted && strings.HasPrefix(se.Target, severalTarget(i)) {
			cmd := exec.CommandContext(x.ctx(), x.fake, append(verb, severalTarget(i), string(se.OpID))...)
			cmd.Env = append(os.Environ(), "TEUET_FAKE_PUBLISHER_DIR="+x.outsideDir)
			out, err := cmd.CombinedOutput()
			if err != nil {
				x.t.Fatalf("%v: %v: %s", verb, err, strings.TrimSpace(string(out)))
			}
			return
		}
	}
	x.t.Fatalf("repository %d has no open change", i)
}

// published compares how often the fake was asked to publish for each repository.
func (x *severalDrill) published(first, second int) {
	x.t.Helper()
	raw, err := os.ReadFile(x.log)
	check(x.t, err)
	var got [2]int
	for line := range strings.Lines(string(raw)) {
		for i := range got {
			if strings.Contains(line, `"op":"publish"`) && strings.Contains(line, severalTarget(i)) {
				got[i]++
			}
		}
	}
	equal(x.t, "publish calls", got, [2]int{first, second})
}

// worked counts the worker runs for each repository.
func (x *severalDrill) worked(first, second int) {
	x.t.Helper()
	var got [2]int
	for _, prompt := range x.runtime.runs {
		for i, repo := range x.repos {
			if strings.Contains(prompt, "only the changes for repository "+string(repo.ID)) {
				got[i]++
			}
		}
	}
	equal(x.t, "worker runs", got, [2]int{first, second})
}

func TestPublishSeveralRepositories(t *testing.T) {
	fake, err := buildFakePublisher()
	check(t, err)
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Run("both land in order", func(t *testing.T) {
		t.Parallel()
		x := newSeveralDrill(t, bin, fake)
		repos := x.states("submitted", "not_started")
		if !strings.HasPrefix(repos[0].Ref, "change-") {
			t.Fatalf("submitted without its reference: %+v", repos)
		}
		x.published(1, 0)
		x.outside(0, "merge", "squash")
		repos = x.states("landed", "submitted")
		equal(t, "landed version", repos[0].Ref, x.git[0].run("rev-parse", "main"))
		x.published(1, 1)
		x.outside(1, "merge", "unchanged")
		x.settled()
		x.published(1, 1)
		x.worked(1, 1)
	})
	t.Run("the second is closed", func(t *testing.T) {
		t.Parallel()
		x := newSeveralDrill(t, bin, fake)
		x.states("submitted", "not_started")
		x.outside(0, "merge", "squash")
		x.states("landed", "submitted")
		landed := x.git[0].run("rev-parse", "main")
		x.outside(1, "reject", "needs a test")
		x.runtime.keep = x.repos[0].ID
		repos := x.states("landed", "closed")
		if !strings.Contains(repos[1].Reason, "needs a test") {
			t.Fatalf("closed without the reason: %+v", repos)
		}
		x.states("landed", "submitted")
		x.outside(1, "merge", "unchanged")
		x.settled()
		x.published(1, 2)
		x.worked(2, 2)
		equal(t, "first repository", x.git[0].run("rev-parse", "main"), landed)
		equal(t, "the rework starts from the closed change", x.git[1].run("show", "main:work.txt"), "line\nline")
	})
	t.Run("cancelled with the first landed", func(t *testing.T) {
		t.Parallel()
		x := newSeveralDrill(t, bin, fake)
		x.states("submitted", "not_started")
		x.outside(0, "merge", "unchanged")
		x.states("landed", "submitted")
		landed, untouched := x.git[0].run("rev-parse", "main"), x.git[1].run("rev-parse", "main")
		d := x.dossier(x.item)
		_, err := x.l0.ApplySteer(x.ctx(), owner, steer.Request{DossierID: d.ID, Kind: domain.SteerStateMutating, Scope: domain.SteerCancel, BaseRev: &d.Rev})
		check(t, err)
		x.states("landed", "closed")
		equal(t, "item", x.dossier(x.item).State, domain.DossierCancelled)
		equal(t, "first repository", x.git[0].run("rev-parse", "main"), landed)
		equal(t, "second repository", x.git[1].run("rev-parse", "main"), untouched)
		x.published(1, 1)
	})
	t.Run("the node restarts after the first landed", func(t *testing.T) {
		t.Parallel()
		x := newSeveralDrill(t, bin, fake)
		x.states("submitted", "not_started")
		x.outside(0, "merge", "unchanged")
		x.states("landed", "") // stopped as soon as the first is known to have landed
		x.states("landed", "submitted")
		x.outside(1, "merge", "unchanged")
		x.settled()
		x.published(1, 1)
		x.worked(1, 1)
	})
	t.Run("a lost reply", func(t *testing.T) {
		t.Parallel()
		x := newSeveralDrill(t, bin, fake)
		cmd := exec.CommandContext(t.Context(), x.fake, "arm", "lose-reply")
		cmd.Env = append(os.Environ(), "TEUET_FAKE_PUBLISHER_DIR="+x.outsideDir)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("arm: %v\n%s", err, out)
		}
		x.states("submitted", "not_started")
		x.published(1, 0)
		x.outside(0, "merge", "unchanged")
		x.states("landed", "submitted")
		x.outside(1, "merge", "unchanged")
		x.settled()
		x.published(1, 1)
	})
	t.Run("a local branch waits for the external one before it", func(t *testing.T) {
		t.Parallel()
		x := newSeveralDrill(t, bin, fake, 1)
		base := x.git[1].run("rev-parse", "main")
		x.states("submitted", "not_started")
		equal(t, "local branch while the first is open", x.git[1].run("rev-parse", "main"), base)
		x.outside(0, "merge", "unchanged")
		x.settled()
		x.published(1, 0)
		equal(t, "local branch", x.git[1].run("show", "main:work.txt"), "line")
	})
	t.Run("an external one follows a local branch", func(t *testing.T) {
		t.Parallel()
		x := newSeveralDrill(t, bin, fake, 0)
		x.states("landed", "submitted")
		x.outside(1, "merge", "unchanged")
		x.settled()
		x.published(0, 1)
		x.worked(1, 1)
	})
}
