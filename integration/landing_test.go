package integration

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/store"
)

const landingRejection = "Finding: ordinary | goal_unmet | 1 | work.txt:1 | the second line is missing\nReview-Disposition: request_changes"

// A delivery lands while its check and review are still queued. When either turns it down, the same
// item goes back to the same writer and session, whose next commit lands on top. L0 restarts before
// every step.
func TestDeliveryLandsBeforeItIsConfirmed(t *testing.T) {
	t.Parallel()
	for _, refusal := range []string{"failed check", "rejecting review"} {
		t.Run(refusal, func(t *testing.T) {
			t.Parallel()
			f := newFleet(t)
			f.setCap(1000)
			g, other := newGitRepo(t), newGitRepo(t)
			base := g.commit("base")
			other.commit("base")
			repo, otherRepo := f.registerRepo(g), f.registerRepo(other)
			node := f.registerNode("node-alice", []domain.ID{repo.ID, otherRepo.ID})
			f.reportProbe(node.ID, "pool-1", 99, true, "", nil)
			d := f.openDossier("Write two lines", []domain.Check{{ID: "lines", Kind: domain.CheckProbe, Required: true, Spec: "test -f ready.txt"}},
				[]domain.RepoTarget{{RepoID: repo.ID}}, nil)
			tier := domain.ComplexityM
			dependent := domain.DossierDraft{KRID: f.kr(), Owner: owner.ID, ComplexityTier: &tier, DependsOn: []domain.ID{d.ID},
				RepoTargets: []domain.RepoTarget{{RepoID: otherRepo.ID}}, Intent: domain.IntentDraft{Goal: "Read the two lines"}}
			dep, err := f.l0.CreateDossier(f.ctx(), owner, dependent)
			check(t, err)

			reviews := 0
			rt := &scriptRuntime{}
			rt.handler = func(ctx context.Context, req plugin.StartRequest, _ bool, emit func(plugin.Event) error) error {
				output := "work.txt:1 is right.\nReview-Disposition: approve"
				switch domain.RunRole(req.Env["TEUET_RUN_ROLE"]) {
				case domain.RunReviewer:
					if reviews++; reviews == 1 && refusal == "rejecting review" {
						output = landingRejection
					}
				case domain.RunWorker:
					script := "echo first > work.txt"
					if refusal == "rejecting review" {
						script += " && echo ok > ready.txt"
					}
					if strings.Contains(req.Prompt, "Read the two lines") {
						script = "echo read > read.txt"
					} else if len(rt.workerCalls()) > 1 {
						script = "echo second >> work.txt && echo ok > ready.txt"
					}
					check(t, runSh(ctx, req.CWD, script+" && git add . && git commit --quiet -m 'write it'"))
					check(t, emit(plugin.Event{SessionID: "alice-session"}))
					check(t, emit(plugin.Event{Usage: &plugin.Usage{Context: new(int64(1000))}}))
				}
				check(t, emit(plugin.Event{Output: output}))
				return emit(plugin.Event{Exit: &plugin.ExitEvent{}})
			}
			agent := newTransferAgent(t, f, node.ID, map[domain.ID]string{repo.ID: g.root, otherRepo.ID: other.root}, rt)
			step := func() {
				t.Helper()
				f.advance(coord.CoalesceWindow)
				f.reportProbe(node.ID, "pool-1", 99, true, "", nil)
				f.restart()
				_, err := agent.RunOnce(f.ctx())
				check(t, err)
			}
			waiting := func() string {
				var roles []string
				for _, run := range f.runs(d.ID) {
					if run.EndedAt == nil && run.LeaseEpoch == 0 {
						roles = append(roles, string(run.Role))
					}
				}
				slices.Sort(roles)
				return strings.Join(roles, " ")
			}

			step()
			equal(t, "all start with the delivery", waiting(), "merge reviewer verifier")
			equal(t, "the dependent waits for the landing", f.dossier(dep.ID).WaitingOn, domain.WaitDeps)
			step()
			landed := g.run("rev-parse", "main")
			equal(t, "the delivery is on main", g.run("rev-parse", "main^"), base)
			equal(t, "check and review go on", waiting(), "reviewer verifier")
			equal(t, "not confirmed", f.dossier(d.ID).State, domain.DossierDelivered)
			equal(t, "the dependent starts", f.dossier(dep.ID).WaitingOn, domain.WaitNone)

			mine := func() (calls []recordedInvocation) {
				for _, call := range rt.workerCalls() {
					if !strings.Contains(call.prompt, "Read the two lines") {
						calls = append(calls, call)
					}
				}
				return calls
			}
			for range 14 {
				if len(mine()) == 2 {
					break
				}
				equal(t, "nothing is reverted", g.run("rev-parse", "main"), landed)
				step()
			}
			calls := mine()
			equal(t, "rounds of the writer", len(calls), 2)
			equal(t, "same session", calls[1].sessionID, "alice-session")
			equal(t, "same directory", calls[1].cwd, calls[0].cwd)
			finding := "lines"
			if refusal == "rejecting review" {
				finding = "the second line is missing"
			}
			if !strings.Contains(calls[1].prompt, finding) {
				t.Errorf("the writer does not get the finding %q:\n%s", finding, calls[1].prompt)
			}
			for range 14 {
				if f.dossier(d.ID).State == domain.DossierConfirmed {
					break
				}
				step()
			}
			equal(t, "confirmed", f.dossier(d.ID).State, domain.DossierConfirmed)
			equal(t, "the second commit stands on the first", g.run("rev-parse", "main^"), landed)
			equal(t, "both lines", g.run("show", "main:work.txt"), "first\nsecond")
			equal(t, "questions", len(f.asks(&d.ID)), 0)
			f.view(func(tx store.Reader) error {
				items, err := tx.Dossiers(f.ctx())
				equal(t, "items", len(items), 2)
				return err
			})
			told := 0
			for _, ev := range f.audit() {
				if ev.EntityID == dep.ID && strings.HasPrefix(ev.Detail.ReasonCode, "upstream_changed:rework") {
					told++
				}
			}
			equal(t, "times the dependent hears of the rework", told, 1)
		})
	}
}

// The second repository fails its check after both have landed. The item goes back once, and only
// the corrected repository lands again.
func TestSeveralRepositoriesFailTheirCheckAfterLanding(t *testing.T) {
	t.Parallel()
	f := newSeveralFixture(t, domain.Check{ID: "both", Kind: domain.CheckProbe, Required: true, Spec: "grep -rq corrected ."})
	f.rt.verdict = "1-checkout/delivery.txt:1 and 2-checkout/delivery.txt:1 are right.\nReview-Disposition: approve"
	content := func() [2]string {
		read := func(g gitRepo) string {
			if g.run("ls-tree", "--name-only", "main", "delivery.txt") == "" {
				return ""
			}
			return g.run("show", "main:delivery.txt")
		}
		return [2]string{read(f.a), read(f.b)}
	}
	f.until("landing of both", func() bool { return content() == [2]string{"alice", "bob"} })
	equal(t, "landed and not confirmed", f.d.State, domain.DossierDelivered)
	firstA, firstB := f.a.run("rev-parse", "main"), f.b.run("rev-parse", "main")
	f.restart()
	f.until("rework", func() bool { return f.d.State == domain.DossierRunning })
	f.rt.text[f.second] = "bob corrected\n"
	f.until("confirmation", func() bool { return f.d.State == domain.DossierConfirmed })
	equal(t, "content", content(), [2]string{"alice", "bob corrected"})
	equal(t, "the first repository did not land again", f.a.run("rev-parse", "main"), firstA)
	equal(t, "the correction stands on the first landing", f.b.run("rev-parse", "main^"), firstB)
	equal(t, "same goal", f.d.Intent.Rev, domain.Revision(1))
}

// Several repositories owe a verifier run even without a command check. Landing and review do not
// replace it.
func TestSeveralRepositoriesAwaitTheirVerifier(t *testing.T) {
	t.Parallel()
	f := newSeveralFixture(t, domain.Check{ID: "review", Kind: domain.CheckReview, Required: true, Spec: "The change is right"})
	f.rt.verdict = "1-checkout/delivery.txt:1 and 2-checkout/delivery.txt:1 are right.\nReview-Disposition: approve"
	f.until("confirmation", func() bool { return f.d.State == domain.DossierConfirmed })
	if !slices.ContainsFunc(f.runs(f.d.ID), func(run domain.Run) bool {
		return run.Role == domain.RunVerifier && run.Outcome != nil && *run.Outcome == domain.RunSucceeded
	}) {
		t.Fatal("confirmed before a verifier run completed")
	}
}
