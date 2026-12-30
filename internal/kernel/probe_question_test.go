package kernel

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
)

func TestInconclusiveProbeQuestion(t *testing.T) {
	for _, name := range []string{"same output", "different output", "red base", "change acceptance"} {
		t.Run(name, func(t *testing.T) {
			ff := newFleetFixture(t)
			ctx := t.Context()
			reportPool := func() {
				unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
					PoolID: "review-pool", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"fake-mid"}, OK: true,
				}))(t)
			}
			if name != "red base" {
				ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
				reportPool()
			}
			draft := ff.draft()
			draft.Intent.Acceptance = []domain.Check{{ID: "check", Kind: domain.CheckProbe, Spec: "./compare", Required: true}}
			if name == "red base" {
				ff.db.tx.repositories = append(ff.db.tx.repositories, domain.Repository{ID: "repo-1"})
				draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
			}
			d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
			check(t, ff.svc.Sweep(ctx))
			worker := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
			req := bundleReceipt(t, *worker.Run, "work")
			if name == "red base" {
				req = workReceipt(t, d, *worker.Run, "work")
			}
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)
			if name == "red base" {
				ff.passReview()
				ff.land(d.ID, "refs/heads/main", strings.Repeat("a", 40))
			}
			objects := unwrap(cas.NewLocal(cas.LocalConfig{Root: t.TempDir()}))(t)
			ff.svc.(*service).cfg.CAS = objects

			verifiers := func() int {
				view := unwrap(ff.svc.DossierView(ctx, d.ID))(t)
				n := 0
				for _, run := range view.Runs {
					if run.Role == domain.RunVerifier {
						n++
					}
				}
				return n
			}
			advance := func(by time.Duration) {
				ff.clock.at = ff.clock.at.Add(by)
				if name != "red base" {
					reportPool()
				}
				check(t, ff.svc.Sweep(ctx))
			}
			record := func(body string, result domain.VerificationResult) {
				t.Helper()
				lease := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, acceptancePull(ff.node.ID, ff.dossier(d.ID), domain.RunVerifier)))(t)
				if !lease.Leased || lease.Run.Role != domain.RunVerifier {
					t.Fatalf("wanted verifier, got %+v", lease)
				}
				req := probeReceipt(*lease.Run, ff.dossier(d.ID), result)
				evidence := casArtifact(t, objects, domain.ArtifactAcceptanceReceipt, body)
				req.Artifacts[0], req.Probes[0].EvidenceSHA256 = evidence, evidence.SHA256
				if name == "red base" {
					req.Probes = append(req.Probes, ProbeEvidence{
						CheckID: domain.ScopedCheckID, DeliverySHA256: req.Probes[0].DeliverySHA256,
						Result: domain.VerificationInconclusive, EvidenceSHA256: evidence.SHA256, ScopedBase: strings.Repeat("a", 40),
					})
				}
				unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)
			}
			question := func(tail string) domain.Ask {
				t.Helper()
				view := unwrap(ff.svc.DossierView(ctx, d.ID))(t)
				asks := slices.DeleteFunc(view.Asks, func(ask domain.Ask) bool { return ask.State != domain.AskOpen })
				equal(t, "open questions", len(asks), 1)
				for _, want := range []string{"check", "126", "revise the item's acceptance", tail} {
					if !strings.Contains(asks[0].Question, want) {
						t.Errorf("question %q lacks %q", asks[0].Question, want)
					}
				}
				for _, run := range view.Runs {
					if run.EndedAt == nil && (run.Role == domain.RunReviewer || run.Role == domain.RunVerifier) {
						t.Errorf("active %s while the question is open", run.Role)
					}
				}
				return asks[0]
			}
			probe := func(output string) {
				record(fmt.Sprintf(`{"exit_code":126,"stdout":%q}`, output), domain.VerificationInconclusive)
			}

			if name == "red base" {
				record(`{"exit_code":1,"scoped":{"skipped_broken_base":["example.invalid/alice"],"reason":"red on the base already, skipped: example.invalid/alice (no verdict: no tests named)"}}`, domain.VerificationPass)
				advance(domain.IdleWaitLimit - time.Second)
				equal(t, "waiting for the branch to move", ff.dossier(d.ID).WaitingOn, domain.WaitExternal)
				equal(t, "no early question", len(unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)), 0)
				advance(time.Second)
				equal(t, "waiting for the supervisor", ff.dossier(d.ID).WaitingOn, domain.WaitL3)
				asks := unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)
				if len(asks) != 1 || !asks[0].Is(domain.AboutEscalation) || !strings.Contains(asks[0].Question, domain.ScopedBaseRed) {
					t.Fatalf("expected one escalation for the red base, got %+v", asks)
				}
				equal(t, "no verifier retry", verifiers(), 1)
				return
			}

			probe("compared in 68 s, packet 22")
			advance(environmentRetryBackoff[0] - time.Second)
			equal(t, "first backoff", verifiers(), 1)
			advance(time.Second)
			if name == "different output" {
				probe("no comparison available")
				advance(environmentRetryBackoff[1] - time.Second)
				equal(t, "second backoff", verifiers(), 2)
				advance(time.Second)
				probe("comparison did not start")
				equal(t, "held on node", ff.dossier(d.ID).WaitingOn, domain.WaitNode)
				advance(nodeHoldRetry - time.Second)
				equal(t, "hold retry interval", verifiers(), 3)
				advance(time.Second)
				probe("could not load comparison")
				ask := question("could not load comparison")
				advance(6 * time.Hour)
				equal(t, "only one hold retry", verifiers(), 4)
				unwrap(ff.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: ask.ID, Option: "park"}))(t)
				equal(t, "parked through the question", ff.dossier(d.ID).State, domain.DossierParked)
				return
			}

			probe("compared in 64 s, packet 21")
			ask := question("compared in 64 s, packet 21")
			if name == "change acceptance" {
				current := ff.dossier(d.ID)
				result := unwrap(ff.svc.ApplySteer(ctx, owner, steer.Request{
					DossierID: d.ID, BaseRev: &current.Rev, AskID: &ask.ID,
					Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
					Payload: domain.SteerPayload{Intent: &domain.IntentDraft{Acceptance: []domain.Check{
						{ID: "check", Kind: domain.CheckProbe, Spec: "./compare --local", Required: true},
					}}},
				}))(t)
				equal(t, "solicited acceptance change", result.Steer.Unsolicited, false)
				closed := unwrap(ff.db.tx.Ask(ctx, ask.ID))(t)
				equal(t, "question ended by revision", closed.State, domain.AskWithdrawn)
				return
			}
			advance(6 * time.Hour)
			equal(t, "no retry while waiting", verifiers(), 2)
			equal(t, "same open question", question("packet 21").ID, ask.ID)
			unwrap(ff.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: ask.ID, Option: domain.RerunCheckOption}))(t)
			equal(t, "one explicit rerun", verifiers(), 3)
			probe("compared in 63 s, packet 20")
			question("packet 20")

			ff.clock.at = ff.clock.at.Add(time.Second)
			unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, HeartbeatRequest{NodeID: ff.node.ID, Build: "new"}))(t)
			check(t, ff.svc.Sweep(ctx))
			equal(t, "one retry after new build", verifiers(), 4)
			probe("compared in 62 s, packet 19")
			ask = question("packet 19")

			unwrap(ff.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: ask.ID, Option: domain.RerunCheckOption}))(t)
			equal(t, "one final rerun", verifiers(), 5)
			record(`{"exit_code":0}`, domain.VerificationPass)
			review := pullRole(t, ff, domain.RunReviewer)
			if !review.Leased || review.Run.Role != domain.RunReviewer {
				t.Fatalf("wanted review after the check passed, got %+v", review)
			}
		})
	}
}
