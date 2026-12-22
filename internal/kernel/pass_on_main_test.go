package kernel

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// regressionAsks returns d's post_merge_regression Asks for checkID in the given state.
func (ff *fleetFixture) regressionAsks(d domain.Dossier, checkID domain.ID, state domain.AskState) []domain.Ask {
	ff.t.Helper()
	var out []domain.Ask
	for _, ask := range unwrap(ff.db.tx.Asks(ff.t.Context(), &d.ID))(ff.t) {
		if strings.HasPrefix(ask.RootCauseKey, "post_merge_regression:"+string(checkID)+":") && ask.State == state {
			out = append(out, ask)
		}
	}
	return out
}

// requestRerun answers ask with rerun_check, which queues one more verifier run through the
// real scheduler, after copying the Ask as n still-open Asks (later regressions of the same check open such Asks).
func (ff *fleetFixture) requestRerun(ask domain.Ask, n int) {
	ff.t.Helper()
	ff.useScheduler()
	for i := range n {
		sibling := ask
		sibling.ID += domain.ID("-again-" + strconv.Itoa(i))
		sibling.RootCauseKey += "-again-" + strconv.Itoa(i)
		put(&ff.db.tx.asks, sibling.ID, sibling)
	}
	unwrap(ff.svc.AnswerAsk(ff.t.Context(), owner, AskAnswer{AskID: ask.ID, Option: "rerun_check"}))(ff.t)
}

// useScheduler replaces the fixture's fake dispatch by the real scheduler, so a repetition goes
// through its enqueue and pull checks (open Asks included).
func (ff *fleetFixture) useScheduler() {
	ff.t.Helper()
	ctx := ff.t.Context()
	ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
	unwrap(ff.svc.SetRollingCap(ctx, owner, SetRollingCapRequest{Scope: "team", DailyCapUSD: 100}))(ff.t)
	unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-a", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"fake-model"}, AllowedRepos: []domain.ID{"repo-1"}, OK: true,
	}))(ff.t)
}

// postMergeResults records one published verifier run that reports its result for each check,
// ids, tested on tested when it is not empty.
func (ff *fleetFixture) postMergeResults(commit domain.Artifact, tested string, results map[domain.ID]domain.VerificationResult) {
	ff.t.Helper()
	lease := ff.leasePublishedVerifier(strings.Repeat("a", 40))
	evidence := artifact(domain.ArtifactLog, "post-merge-result-"+string(lease.Run.ID))
	receipt := RunReceipt{
		RunID: lease.Run.ID, LeaseEpoch: lease.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{evidence},
	}
	for id, result := range results {
		receipt.Probes = append(receipt.Probes, ProbeEvidence{
			DeliverySHA256: commit.SHA256, CheckID: id, EvidenceSHA256: evidence.SHA256, Result: result, TestedCommit: tested,
		})
	}
	unwrap(ff.svc.RecordReceipt(ff.t.Context(), ff.nodeAct, receipt))(ff.t)
}

// TestPassOnMainConfirmsAndClosesAsks: a check that passes after failing twice closes every open
// regression Ask of that check as obsolete, records the commit it was tested on and confirms the
// item; a second check that still fails keeps its Ask.
func TestPassOnMainConfirmsAndClosesAsks(t *testing.T) {
	mainHead := strings.Repeat("b", 40)
	fail, pass := domain.VerificationFail, domain.VerificationPass

	t.Run("confirms and closes both Asks", func(t *testing.T) {
		ff, d, commit := postMergeFixture(t)
		for range 2 {
			ff.postMergeResults(commit, "", map[domain.ID]domain.VerificationResult{"probe-1": fail})
		}
		ff.requestRerun(ff.regressionAsks(d, "probe-1", domain.AskOpen)[0], 2)
		equal(t, "two open Asks for the check", len(ff.regressionAsks(d, "probe-1", domain.AskOpen)), 2)

		ff.postMergeResults(commit, mainHead, map[domain.ID]domain.VerificationResult{"probe-1": pass})

		equal(t, "no open Ask is left", len(ff.regressionAsks(d, "probe-1", domain.AskOpen)), 0)
		withdrawn := ff.regressionAsks(d, "probe-1", domain.AskWithdrawn)
		equal(t, "both Asks closed as withdrawn", len(withdrawn), 2)
		for _, ask := range withdrawn {
			if ask.AnswerOption != nil || ask.AnswerVerdict != nil {
				t.Fatalf("ask %s closed as an answer: %+v", ask.ID, ask)
			}
		}
		equal(t, "the pass confirms the item", ff.dossier(d.ID).State, domain.DossierConfirmed)

		rows := unwrap(ff.db.tx.Audit(t.Context(), store.AuditFilter{
			DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventProbeRecorded, domain.EventDossierStateChanged},
		}))(t)
		var onProbe, onConfirm int
		for _, row := range rows {
			if got := auditTestedCommit(row); got != "" {
				equal(t, "recorded commit", got, mainHead)
				if row.Kind == domain.EventProbeRecorded {
					onProbe++
				} else {
					onConfirm++
				}
			}
		}
		equal(t, "the probe result names the commit", onProbe, 1)
		equal(t, "the confirmation evidence names the commit", onConfirm, 1)

		view := unwrap(ff.svc.DossierView(t.Context(), d.ID))(t)
		raw, _ := json.Marshal(view.ProbeCommits)
		if !strings.Contains(string(raw), mainHead) {
			t.Fatalf("dossier view probe commits = %s, want %s", raw, mainHead)
		}
	})

	t.Run("a check that still fails keeps its Ask", func(t *testing.T) {
		ff, d, commit := postMergeFixtureChecks(t, "probe-1", "probe-2")
		both := map[domain.ID]domain.VerificationResult{"probe-1": fail, "probe-2": fail}
		ff.postMergeResults(commit, "", both)
		ff.postMergeResults(commit, "", both)
		ff.requestRerun(ff.regressionAsks(d, "probe-1", domain.AskOpen)[0], 1)
		equal(t, "probe-1 has an Ask", len(ff.regressionAsks(d, "probe-1", domain.AskOpen)), 1)

		ff.postMergeResults(commit, mainHead, map[domain.ID]domain.VerificationResult{"probe-1": pass, "probe-2": fail})

		equal(t, "the passing check's Ask is closed", len(ff.regressionAsks(d, "probe-1", domain.AskOpen)), 0)
		equal(t, "the failing check keeps its Asks", len(ff.regressionAsks(d, "probe-2", domain.AskOpen)) > 0, true)
		equal(t, "the item stays delivered", ff.dossier(d.ID).State, domain.DossierDelivered)
	})
}
