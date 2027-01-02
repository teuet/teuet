package integration

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

// severalRuntime plays every model role of an item with two repositories in process.
type severalRuntime struct {
	plugin.Runtime
	t       *testing.T
	text    map[domain.ID]string // what the worker writes for each repository
	reset   domain.ID
	file    string // where it writes it, else delivery.txt
	verdict string // what the reviewer answers
	reviews []plugin.StartRequest
	works   []plugin.StartRequest // one for each repository of a round
	starts  []string              // the commit each of works found
}

func (r *severalRuntime) StartRuntime(context.Context, string, ...string) (plugin.Runtime, error) {
	return r, nil
}

func (r *severalRuntime) QualifyRuntime(context.Context, plugin.Runtime, plugin.ProbeRequest) (plugin.ProbeSuiteResult, error) {
	return plugin.ProbeSuiteResult{Passed: true}, nil
}

func (r *severalRuntime) Handshake() plugin.Handshake { return plugin.Handshake{} }
func (r *severalRuntime) Close() error                { return nil }
func (r *severalRuntime) Pgid() (int, bool)           { return 0, false }

func (r *severalRuntime) Probe(context.Context, plugin.ProbeRequest) (plugin.ProbeResponse, error) {
	return plugin.ProbeResponse{OK: true}, nil
}

func (r *severalRuntime) Resume(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
	return r.Start(ctx, req, emit)
}

func (r *severalRuntime) Start(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
	output := "done"
	switch domain.RunRole(req.Env["TEUET_RUN_ROLE"]) {
	case domain.RunWorker:
		r.works = append(r.works, req)
		r.starts = append(r.starts, gitRepo{t: r.t, root: req.CWD}.run("rev-parse", "HEAD"))
		check(r.t, emit(plugin.Event{SessionID: cmp.Or(req.SessionID, fmt.Sprintf("work-session-%d", len(r.works)))}))
		check(r.t, emit(plugin.Event{Usage: &plugin.Usage{Context: new(int64(1000))}}))
		for id, text := range r.text {
			if !strings.Contains(req.Prompt, "only the changes for repository "+string(id)+".") {
				continue
			}
			g, file := gitRepo{t: r.t, root: req.CWD}, cmp.Or(r.file, "delivery.txt")
			if id == r.reset {
				g.run("reset", "--hard", "HEAD^")
				output = "Dropped the extra change."
				continue
			}
			check(r.t, os.WriteFile(filepath.Join(req.CWD, file), []byte(text), 0o600))
			g.run("add", file)
			if g.run("status", "--porcelain") != "" {
				g.run("commit", "--quiet", "-m", "deliver the item")
			}
		}
	case domain.RunReviewer:
		r.reviews = append(r.reviews, req)
		check(r.t, emit(plugin.Event{SessionID: "review-session"}))
		check(r.t, emit(plugin.Event{Usage: &plugin.Usage{Context: new(int64(1000))}}))
		output = r.verdict
	case domain.RunCoordinator:
		var brief struct {
			Triggered []struct{ Dossier domain.Dossier }
		}
		check(r.t, json.Unmarshal([]byte(req.Prompt[strings.Index(req.Prompt, "{\""):]), &brief))
		d := brief.Triggered[0].Dossier
		output = fmt.Sprintf(`[{"dossier_id":%q,"base_rev":%d,"decision":"patch","brief":"Correct the second repository"}]`, d.ID, d.Rev)
	}
	if err := emit(plugin.Event{Output: output}); err != nil {
		return err
	}
	return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
}

type severalFixture struct {
	*fleet
	a, b   gitRepo
	first  domain.ID // the first target, repository a
	second domain.ID
	d      domain.Dossier
	rt     *severalRuntime
	agent  nodeagent.Agent
}

// newSeveralFixture opens the item with acceptance, or with one probe that looks at both repositories.
func newSeveralFixture(t *testing.T, acceptance ...domain.Check) *severalFixture {
	f := &severalFixture{fleet: newFleet(t), a: newGitRepo(t), b: newGitRepo(t)}
	f.setCap(1000)
	f.a.commit("alice base")
	f.b.commit("bob base")
	// Registered in the other order than the item names them.
	f.second, f.first = f.registerRepo(f.b).ID, f.registerRepo(f.a).ID
	node := f.registerNode("node-both", []domain.ID{f.first, f.second})
	f.reportProbe(node.ID, "pool-both", 50, true, "", nil)
	if len(acceptance) == 0 {
		acceptance = []domain.Check{{
			ID: "both", Kind: domain.CheckProbe, Required: true,
			Spec: "test -f " + string(f.first) + "/delivery.txt && test -f " + string(f.second) + "/delivery.txt",
		}}
	}
	tier := domain.ComplexityM
	d, err := f.l0.CreateDossier(f.ctx(), owner, domain.DossierDraft{
		KRID: f.kr(), Owner: owner.ID, ComplexityTier: &tier,
		Intent:      domain.IntentDraft{Goal: "Deliver across two repositories", Acceptance: acceptance},
		RepoTargets: []domain.RepoTarget{{RepoID: f.first}, {RepoID: f.second}},
	})
	check(t, err)
	f.d = d
	for _, id := range []domain.ID{f.first, f.second} {
		ask, err := f.l0.OpenAsk(f.ctx(), owner, kernel.AskRequest{
			Kind: domain.AskAuthorization, DossierIDs: []domain.ID{d.ID}, RootCauseKey: "side_effect_authorization:" + string(f.operation(id)),
			Question: "Publish the repository delivery?", Options: []string{"approve", "deny"},
		})
		check(t, err)
		_, err = f.l0.AnswerAsk(f.ctx(), owner, kernel.AskAnswer{AskID: ask.ID, Option: "approve"})
		check(t, err)
	}
	f.rt = &severalRuntime{t: t, text: map[domain.ID]string{f.first: "alice\n", f.second: "bob\n"}}
	cas := filepath.Join(filepath.Dir(f.path), "cas")
	f.agent = nodeagent.New(nodeagent.Config{NodeID: node.ID, CASRoot: cas,
		RepoRoots: map[domain.ID]string{f.first: f.a.root, f.second: f.b.root},
		Runtimes: []nodeagent.RuntimeSpec{{Name: m1Runtime, Command: "several", PoolID: "pool-both",
			ModelCapabilities: fixtureModels(domain.TierLow, domain.TierMid, domain.TierHigh)}},
	}, kernelClient{f: f.fleet, node: nodePrincipal(node.ID)}, f.rt,
		nodeagent.NewGitWorktreeManager(t.TempDir()), f.runner(node.ID), plugin.NewCommandVerifier(cas), f.clock)
	check(t, f.agent.Qualify(t.Context()))
	return f
}

func (f *severalFixture) operation(repo domain.ID) domain.ID {
	return domain.ID(domain.SideEffectOpID(f.d.ID, f.d.Intent.Rev, domain.ActionMerge, merge.RepositoryTarget(repo, "refs/heads/main")))
}

// until runs the node until done holds.
func (f *severalFixture) until(what string, done func() bool) {
	f.t.Helper()
	for range 12 {
		if f.d = f.dossier(f.d.ID); done() {
			return
		}
		f.sweep()
		worked, err := f.agent.RunOnce(f.ctx())
		check(f.t, err)
		if !worked {
			f.advance(time.Minute) // a wake waits for more triggers first
		}
	}
	for _, run := range f.runs(f.d.ID) {
		f.t.Logf("%s ended=%t outcome=%v error=%s", run.Role, run.EndedAt != nil, run.Outcome, run.ErrorMessage)
	}
	f.t.Fatalf("no %s; the item is %s, waiting on %s: %+v", what, f.d.State, f.d.WaitingOn, f.viewDossier(f.d.ID).Wait)
}

func (f *severalFixture) review() dispatch.DeliveryReviewStatus {
	f.t.Helper()
	var out dispatch.DeliveryReviewStatus
	f.view(func(r store.Reader) (err error) {
		out, err = dispatch.DeliveryReview(f.ctx(), r, f.d)
		return err
	})
	return out
}

func (f *severalFixture) deliveredAfter(old domain.Hash) func() bool {
	return func() bool {
		return f.d.State == domain.DossierDelivered && f.d.Delivery != nil && f.d.Delivery.ArtifactSHA256 != old
	}
}

// say sends the delivery back to its worker with note.
func (f *severalFixture) say(note string) {
	f.t.Helper()
	_, err := f.l0.ApplySteer(f.ctx(), owner, steer.Request{
		DossierID: f.d.ID, Scope: domain.SteerInfo, Kind: domain.SteerAppendOnly, Live: true,
		Payload: domain.SteerPayload{Note: &note, Rework: true},
	})
	check(f.t, err)
}

// TestRoundAfterPartialWithdrawalStartsClean: the worker takes back the commit of the second
// repository only. The next round finds neither commit of that delivery, and a conflict round that
// is interrupted and queued again keeps the new delivery and cannot withdraw it.
func TestRoundAfterPartialWithdrawalStartsClean(t *testing.T) {
	t.Parallel()
	for _, landed := range []bool{false, true} {
		t.Run(fmt.Sprintf("earlier delivery landed %t", landed), func(t *testing.T) {
			t.Parallel()
			f := newSeveralFixture(t,
				domain.Check{ID: "text", Kind: domain.CheckProbe, Required: true, Spec: "true"},
				domain.Check{ID: "human", Kind: domain.CheckHuman, Required: true, Spec: "alice accepts the result"})
			f.rt.verdict = "1-checkout/delivery.txt:1 and 2-checkout/delivery.txt:1 are right.\nReview-Disposition: approve"
			var before domain.Hash
			if landed {
				f.until("first delivery", f.deliveredAfter(""))
				before = f.d.Delivery.ArtifactSHA256
				f.until("both land", func() bool {
					return f.a.run("ls-tree", "--name-only", "main", "delivery.txt") != "" &&
						f.b.run("ls-tree", "--name-only", "main", "delivery.txt") != ""
				})
				f.rt.text = map[domain.ID]string{f.first: "alice extra\n", f.second: "bob extra\n"}
				f.say("Change both repositories")
			}
			f.until("delivery to withdraw", f.deliveredAfter(before))
			start := []string{f.a.run("rev-parse", "main"), f.b.run("rev-parse", "main")}
			withdrawn := f.d.Delivery.ArtifactSHA256
			f.say("Drop the change of the second repository")
			f.rt.reset = f.second
			f.until("withdrawal", func() bool { return f.d.Delivery == nil || f.d.Delivery.ArtifactSHA256 != withdrawn })

			f.rt.reset, f.rt.text = "", map[domain.ID]string{f.first: "alice new\n", f.second: "bob new\n"}
			rounds := len(f.rt.starts)
			if landed {
				f.say("Change both repositories in another way") // without a landing the coordinator goes on
			}
			f.until("new delivery", func() bool {
				return len(f.rt.starts) == rounds+2 && f.d.State == domain.DossierDelivered
			})
			equal(t, "start of the first repository", f.rt.starts[rounds], start[0])
			equal(t, "start of the second repository", f.rt.starts[rounds+1], start[1])
			delivery := *f.d.Delivery
			var delivered []string
			for _, part := range f.rt.works[rounds:] {
				delivered = append(delivered, gitRepo{t: t, root: part.CWD}.run("rev-parse", "HEAD"))
			}

			check(t, os.WriteFile(filepath.Join(f.b.root, "delivery.txt"), []byte("upstream\n"), 0o600))
			f.b.run("add", "delivery.txt")
			f.b.run("commit", "--quiet", "-m", "change the same file")
			conflictRounds := func() (runs []domain.Run) {
				for _, run := range f.runs(f.d.ID) {
					if run.Role == domain.RunWorker && run.Cause == domain.RunCauseConflict {
						runs = append(runs, run)
					}
				}
				return runs
			}
			f.until("conflict round", func() bool { return len(conflictRounds()) == 1 })
			lost := f.pullRole("node-both", domain.RunWorker)
			equal(t, "cause of the lost round", lost.Cause, domain.RunCauseConflict)
			f.advanceWithSweeps(lost.LeaseExpiresAt.Add(time.Second))
			f.heartbeat("node-both", nil)
			f.reportProbe("node-both", "pool-both", 50, true, "", nil)
			f.rt.reset = f.second
			rounds = len(f.rt.starts)
			f.until("round after the interruption", func() bool { return len(f.rt.starts) == rounds+2 })
			equal(t, "conflict rounds", len(conflictRounds()) >= 2, true)
			equal(t, "starts of the repeated round", strings.Join(f.rt.starts[rounds:], " "), strings.Join(delivered, " "))
			equal(t, "delivery after the reset", *f.d.Delivery, delivery)
		})
	}
}

func TestWithdrawAfterBothRepositoriesLanded(t *testing.T) {
	t.Parallel()
	f := newSeveralFixture(t,
		domain.Check{ID: "second", Kind: domain.CheckProbe, Required: true, Spec: "grep -rq bob ."},
		domain.Check{ID: "human", Kind: domain.CheckHuman, Required: true, Spec: "alice accepts the result"})
	f.rt.verdict = "1-checkout/delivery.txt:1 and 2-checkout/delivery.txt:1 are right.\nReview-Disposition: approve"
	f.until("first delivery", f.deliveredAfter(""))
	first := *f.d.Delivery
	f.until("both land", func() bool {
		return f.a.run("ls-tree", "--name-only", "main", "delivery.txt") != "" &&
			f.b.run("ls-tree", "--name-only", "main", "delivery.txt") != ""
	})
	f.rt.text[f.second] = "extra\n"
	f.say("Change only the second repository")
	f.until("second delivery", f.deliveredAfter(first.ArtifactSHA256))
	f.say("Drop the extra change and end without a commit")
	f.rt.reset = f.second
	f.until("withdrawal round", func() bool { return len(f.rt.works) == 6 })
	for _, run := range f.runs(f.d.ID) {
		if run.Role == domain.RunWorker {
			if run.Outcome == nil {
				t.Fatal("another worker queued")
			}
			equal(t, "worker outcome", *run.Outcome, domain.RunSucceeded)
		}
	}
	equal(t, "restored delivery", *f.d.Delivery, first)
	equal(t, "state", f.d.State, domain.DossierDelivered)
	_, err := f.l0.RecordVerdict(f.ctx(), owner, approval(f.d, "alice-accepts"))
	check(t, err)
	f.until("confirmation", func() bool { return f.d.State == domain.DossierConfirmed })
	equal(t, "second repository", f.b.run("show", "main:delivery.txt"), "bob")
}

func TestReviewSeveralRepositories(t *testing.T) {
	t.Parallel()
	t.Run("rejection, rework, approval and both merges", func(t *testing.T) {
		f := newSeveralFixture(t)
		mainA, mainB := f.a.run("rev-parse", "main"), f.b.run("rev-parse", "main")
		f.until("first delivery", f.deliveredAfter(""))
		first := f.d.Delivery.ArtifactSHA256

		// Both repositories are called checkout, so only their position tells them apart.
		f.rt.verdict = "Finding: ordinary | goal_unmet | 1 | 2-checkout/delivery.txt:1 | the text is wrong\nReview-Disposition: request_changes"
		f.until("first review", func() bool { return len(f.rt.reviews) == 1 })
		equal(t, "a rejected delivery is not cleared", f.review().Cleared, false)
		for _, want := range []string{
			"- 1-checkout: repository " + string(f.first) + ", merge target refs/heads/main\n- 2-checkout: repository " + string(f.second) + ", merge target refs/heads/main\n",
			"- 1-checkout/delivery.txt\n- 2-checkout/delivery.txt\n",
			"- 1-checkout: " + mainA + "\n", "- 2-checkout: " + mainB + "\n",
		} {
			if !strings.Contains(f.rt.reviews[0].Prompt, want) {
				t.Errorf("review prompt lacks %q:\n%s", want, f.rt.reviews[0].Prompt)
			}
		}

		f.rt.text[f.second] = "bob corrected\n"
		f.rt.verdict = "1-checkout/delivery.txt:1 and 2-checkout/delivery.txt:1 are right.\nReview-Disposition: approve"
		f.until("reworked delivery", f.deliveredAfter(first))
		equal(t, "the first repository landed before the approval", f.a.run("show", "main:delivery.txt"), "alice")
		f.until("confirmation", func() bool { return f.d.State == domain.DossierConfirmed })
		equal(t, "reviews", len(f.rt.reviews), 2)
		equal(t, "parts of both rounds", len(f.rt.works), 4)
		equal(t, "session of the first part after the rejection", f.rt.works[2].SessionID, "work-session-1")
		equal(t, "directory of the first part after the rejection", f.rt.works[2].CWD, f.rt.works[0].CWD)
		equal(t, "session of the second part after the rejection", f.rt.works[3].SessionID, "")
		equal(t, "session of the second review", f.rt.reviews[1].SessionID, "review-session")
		equal(t, "directory of the second review", f.rt.reviews[1].CWD, f.rt.reviews[0].CWD)
		for _, want := range []string{
			"the text is wrong (2-checkout/delivery.txt:1; ordinary, goal_unmet, fix_lines 1) Is it settled?\n",
			"\n- 1-checkout: nothing\n", "\n- 2-checkout: git diff ",
		} {
			if !strings.Contains(f.rt.reviews[1].Prompt, want) {
				t.Errorf("second review prompt lacks %q:\n%s", want, f.rt.reviews[1].Prompt)
			}
		}
		equal(t, "first repository", f.a.run("show", "main:delivery.txt"), "alice")
		equal(t, "second repository", f.b.run("show", "main:delivery.txt"), "bob corrected")
		var published []domain.ID
		for _, ev := range f.audit() {
			if ev.Kind == domain.EventSideEffectCommitted {
				published = append(published, ev.EntityID)
			}
		}
		// The second repository landed twice: its corrected entry is a publication of its own.
		if want := []domain.ID{f.operation(f.first), f.operation(f.second)}; len(published) != 3 || !slices.Equal(published[:2], want) {
			t.Fatalf("publication order = %v, want %v and the correction", published, want)
		}
	})

	t.Run("an approval covers one manifest", func(t *testing.T) {
		f := newSeveralFixture(t)
		f.rt.verdict = "1-checkout/delivery.txt:1 is right.\nReview-Disposition: approve"
		f.until("first approval", func() bool { return len(f.rt.reviews) == 1 && f.review().Cleared })
		approved := f.d.Delivery.ArtifactSHA256
		equal(t, "landed before the approval", f.a.run("show", "main:delivery.txt"), "alice")

		reject := approval(f.d, "owner-rejects")
		reject.Decision, reject.Reason = domain.DecisionReject, "bob's text is wrong"
		_, err := f.l0.RecordVerdict(f.ctx(), owner, reject)
		check(t, err)
		f.rt.text[f.second] = "bob corrected\n"
		f.until("second delivery", f.deliveredAfter(approved))
		commits := map[domain.ID]map[domain.Hash]bool{}
		for _, ev := range f.audit() {
			for _, change := range ev.Detail.Changes {
				if change.Field != "repo_deliveries" {
					continue
				}
				for _, r := range decodeJSON[[]domain.RepositoryDelivery](t, change.After) {
					if commits[r.RepoID] == nil {
						commits[r.RepoID] = map[domain.Hash]bool{}
					}
					commits[r.RepoID][r.CommitSHA256] = true
				}
			}
		}
		equal(t, "commits of the first repository", len(commits[f.first]), 1)
		equal(t, "commits of the second repository", len(commits[f.second]), 2)
		equal(t, "the earlier approval does not clear the new manifest", f.review().Cleared, false)
		f.until("confirmation", func() bool { return f.d.State == domain.DossierConfirmed })
		equal(t, "the new manifest got its own review", len(f.rt.reviews), 2)
	})
}

// TestBrokenBaseWithoutCommandCheck follows an item that only a person accepts from the scheduler
// to the node: its repositories are looked at before the merge, and the broken base is reported.
func TestBrokenBaseWithoutCommandCheck(t *testing.T) {
	t.Parallel()
	f := newSeveralFixture(t, domain.Check{ID: "owner", Kind: domain.CheckHuman, Required: true, Spec: "The owner accepts both"})
	for name, text := range map[string]string{
		"go.mod":    "module example.invalid/alice\n\ngo 1.21\n",
		"p_test.go": "package p\n\nimport \"testing\"\n\nfunc TestBroken(t *testing.T) { t.Fatal(\"broken\") }\n",
	} {
		check(t, os.WriteFile(filepath.Join(f.a.root, name), []byte(text), 0o600))
		f.a.run("add", name)
	}
	f.a.run("commit", "--quiet", "-m", "broken base")
	f.rt.file = "p.go"
	f.rt.text = map[domain.ID]string{f.first: "package p\n", f.second: "package p\n"}
	f.rt.verdict = "1-checkout/p.go:1 and 2-checkout/p.go:1 are right.\nReview-Disposition: approve"
	verifiers := func() (runs []domain.Run) {
		for _, run := range f.runs(f.d.ID) {
			if run.Role == domain.RunVerifier {
				runs = append(runs, run)
			}
		}
		return runs
	}
	merged := func(g gitRepo) bool { return g.run("ls-tree", "--name-only", "main", "p.go") != "" }
	f.until("merge of both and a finished check", func() bool {
		return merged(f.a) && merged(f.b) && slices.ContainsFunc(verifiers(), func(run domain.Run) bool { return run.EndedAt != nil })
	})
	equal(t, "verifier runs", len(verifiers()), 1)
	var broken []string
	for _, ev := range f.audit() {
		for _, change := range ev.Detail.Changes {
			if change.Field == domain.RepoPackagesBrokenOnBaseField {
				broken = append(broken, string(change.After))
			}
		}
	}
	if want := []string{`{"` + string(f.first) + `":["example.invalid/alice"]}`}; !slices.Equal(broken, want) {
		t.Fatalf("packages broken on base = %v, want %v", broken, want)
	}
}
