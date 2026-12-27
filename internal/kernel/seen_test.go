package kernel

import (
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil"
)

// nodeProcess is the instance of the running `teuet node run`.
const nodeProcess = "node-process"

var ownerL3 = domain.Principal{ID: owner.ID, Kind: domain.PrincipalL3}

// reportFixture files an item that writes a report, as change left its draft, lets a worker deliver
// files, and returns the item with its review queued.
func reportFixture(t *testing.T, change func(*domain.DossierDraft), files ...string) (*fleetFixture, domain.Dossier) {
	t.Helper()
	ff, d := filedReport(t, change)
	return ff, ff.deliverReport(d.ID, "first", files...)
}

// filedReport files the item of reportFixture on a node whose process runs.
func filedReport(t *testing.T, change func(*domain.DossierDraft)) (*fleetFixture, domain.Dossier) {
	t.Helper()
	ff := newFleetFixture(t)
	ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
	ctx := t.Context()
	unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"fake-mid"}, AllowedRepos: []domain.ID{"repo-1"},
		OK: true, RemainingUnits: ptr(8), CapacityUnits: ptr(10),
	}))(t)
	unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, HeartbeatRequest{NodeID: ff.node.ID, Instance: nodeProcess}))(t)
	unwrap(ff.svc.CreateGrant(ctx, owner, CreateGrantRequest{GranteeID: owner.ID, Scope: "acceptance"}))(t)
	draft := ff.repoDraft()
	draft.TaskType, draft.RepoTargets[0].PathsHint = dispatch.TaskReport, []string{"reports/march/a.md", "reports/march/a.tsv"}
	draft.Intent.Acceptance = []domain.Check{
		{ID: "check", Kind: domain.CheckProbe, Spec: "test -d reports", Required: true},
		{ID: "read", Kind: domain.CheckReview, Spec: "Review the delivery", Required: true},
	}
	change(&draft)
	return ff, unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
}

// deliverReport lets the node's process deliver files; without files, a bundle.
func (ff *fleetFixture) deliverReport(id domain.ID, content string, files ...string) domain.Dossier {
	ff.t.Helper()
	return ff.deliverReportAs(id, nodeProcess, "worker-session", content, files...)
}

// deliverReportAs leases the queued worker for instance and delivers under the session name.
func (ff *fleetFixture) deliverReportAs(id domain.ID, instance, session, content string, files ...string) domain.Dossier {
	ff.t.Helper()
	check(ff.t, ff.svc.Sweep(ff.t.Context()))
	run := *unwrap(ff.svc.PullLease(ff.t.Context(), ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID, Instance: instance}))(ff.t).Run
	equal(ff.t, "role", run.Role, domain.RunWorker)
	req := workReceipt(ff.t, ff.dossier(id), run, content)
	req.SessionID = session
	for _, file := range files {
		req.ChangedPaths = append(req.ChangedPaths, file)
		req.FileStats = append(req.FileStats, domain.FileStat{Path: file, Added: 3})
	}
	unwrap(ff.svc.RecordReceipt(ff.t.Context(), ff.nodeAct, req))(ff.t)
	return ff.dossier(id)
}

func (ff *fleetFixture) approveAsL3(d domain.Dossier) domain.Verdict {
	ff.t.Helper()
	req := verdict(d, "seen-"+string(d.Delivery.ArtifactSHA256), domain.DecisionApprove)
	req.Provenance = domain.VerdictL3Delegated
	return unwrap(ff.svc.RecordVerdict(ff.t.Context(), ownerL3, req))(ff.t)
}

// reviews counts the live reviews and audits of the item.
func (ff *fleetFixture) reviews(id domain.ID) (n int) {
	for _, run := range ff.db.tx.runs {
		if *run.DossierID == id && run.EndedAt == nil && (run.Role == domain.RunReviewer || run.Role == domain.RunAuditor) {
			n++
		}
	}
	return n
}

func noRepo(draft *domain.DossierDraft) { draft.RepoTargets = []domain.RepoTarget{} }

// SPEC §4.4: the approval of a supervisor who read a report replaces its review.
func TestL3ApprovalReplacesReviewOfReport(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*domain.DossierDraft)
		files  []string
	}{
		{"commit in the named paths", func(*domain.DossierDraft) {}, []string{"reports/march/a.md", "reports/march/a.tsv"}},
		{"bundle", noRepo, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			ff, d := reportFixture(t, tc.change, tc.files...)
			run := ff.start(d, domain.RunAuditor)
			equal(t, "review and audit", ff.reviews(d.ID), 2)

			v := ff.approveAsL3(d)
			equal(t, "provenance", v.Provenance, domain.VerdictL3Delegated)
			equal(t, "open reason", v.OpenReason, "waiting for required check check")
			equal(t, "review and audit after the approval", ff.reviews(d.ID), 0)
			equal(t, "audit", *ff.db.tx.runs[run.ID].Outcome, domain.RunCancelled)
			equal(t, "same request again", ff.approveAsL3(d).ID, v.ID)

			step := stageOnBoard(t, ff.svc, d.ID, domain.StageReview)
			equal(t, "review stage", string(step.Status)+" "+step.SkipReason+string(step.ReviewDecision), "skipped seen_by_l3")
			equal(t, "item view", unwrap(ff.svc.DossierView(ctx, d.ID))(t).SeenByL3, true)

			verifier := *pullReviewFixtureRole(t, ff, domain.RunVerifier).Run
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, probeReceipt(verifier, d, domain.VerificationPass)))(t)
			ff.svc.(*service).cfg.Audit = ff.svc.(*service).cfg.Audit.(testutil.QuietAudit).Engine
			check(t, ff.svc.Sweep(ctx))
			equal(t, "review and audit once the check passed", ff.reviews(d.ID), 0)
			if tc.files == nil {
				equal(t, "state", ff.dossier(d.ID).State, domain.DossierConfirmed)
				equal(t, "outcome", *unwrap(ff.svc.DossierView(ctx, d.ID))(t).Outcome, domain.Outcome{Kind: domain.OutcomeSeen})
			} else {
				equal(t, "next run", pullReviewFixtureRole(t, ff, domain.RunMerge).Run.Role, domain.RunMerge)
			}
		})
	}
}

// Whatever is not certainly a report that somebody else wrote keeps its review, and the answer says why.
func TestL3ApprovalKeepsReview(t *testing.T) {
	report := []string{"reports/march/a.md"}
	keep := func(*domain.DossierDraft) {}
	for _, tc := range []struct {
		name   string
		change func(*domain.DossierDraft)
		files  []string
		before func(*fleetFixture, domain.Dossier)
		why    string
	}{
		{"code in the paths of an ordinary item", func(d *domain.DossierDraft) {
			d.TaskType, d.RepoTargets[0].PathsHint = "", []string{"pkg"}
		}, []string{"pkg/login.go"}, nil, "not filed with task type report"},
		{"code under a named report directory", func(d *domain.DossierDraft) {
			d.RepoTargets[0].PathsHint = []string{"reports/march"}
		}, []string{"reports/march/generate.go", "reports/march/report.tsv"}, nil, "changes reports/march/generate.go"},
		{"a file outside the named paths", keep, []string{"reports/march/a.md", "reports/march-data.json"}, nil, "changes reports/march-data.json"},
		{"no named path", func(d *domain.DossierDraft) { d.RepoTargets[0].PathsHint = nil }, report, nil, "did not name the paths"},
		{"the whole repository named", func(d *domain.DossierDraft) { d.RepoTargets[0].PathsHint = []string{"."} }, report, nil, "did not name the paths"},
		{"files unknown", keep, nil, nil, "not known"},
		{"a person has to approve", func(d *domain.DossierDraft) {
			d.Intent.Acceptance = append(d.Intent.Acceptance, domain.Check{ID: "h", Kind: domain.CheckHuman, Spec: "alice has read it", Required: true})
		}, report, nil, "a person has to approve"},
		{"written in the supervisor's session", noRepo, nil, func(ff *fleetFixture, _ domain.Dossier) {
			ev := processorEvent(ff.ids, domain.EventHostedTokenUsage, domain.EntityMember, owner.ID, nil, ff.clock.at)
			ev.Detail.HostedTokenUsage = &domain.HostedTokenUsage{Session: "worker-session"}
			check(ff.t, ff.db.tx.AppendEvent(ff.t.Context(), ev))
		}, "own session wrote it"},
		{"no session named", noRepo, nil, func(ff *fleetFixture, _ domain.Dossier) {
			for id, run := range ff.db.tx.runs {
				run.SessionID = ""
				ff.db.tx.runs[id] = run
			}
		}, "names no session"},
		{"no worker run delivered it", noRepo, nil, func(ff *fleetFixture, d domain.Dossier) {
			for i := range ff.db.tx.links {
				if ff.db.tx.links[i].ArtifactSHA256 == d.Delivery.ArtifactSHA256 {
					ff.db.tx.links[i].RunID = nil
				}
			}
		}, "no worker run"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ff, d := reportFixture(t, tc.change, tc.files...)
			if tc.before != nil {
				tc.before(ff, d)
			}
			v := ff.approveAsL3(d)
			if !strings.Contains(v.OpenReason, "waiting for the review; this approval does not replace the review: ") || !strings.Contains(v.OpenReason, tc.why) {
				t.Errorf("open reason = %q, want %q", v.OpenReason, tc.why)
			}
			equal(t, "item view", unwrap(ff.svc.DossierView(t.Context(), d.ID))(t).SeenByL3, false)
			if d.Intent.HasRequiredCommandCheck() {
				probe := pullCurrentVerifier(t, ff, d)
				unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, probeReceipt(*probe.Run, d, domain.VerificationPass)))(t)
			}
			pullReviewFixtureRole(t, ff, domain.RunReviewer)
		})
	}
}

// The session name in a receipt is what its sender says, so it cannot prove another author.
func TestL3ApprovalKeepsReviewOfOwnReport(t *testing.T) {
	for _, tc := range []struct {
		name, instance, hosted, why string
	}{
		{"not hosted, with the node's token", "", "", "author could not be established"},
		{"hosted, no usage reading", "", "supervisor-session", "own session wrote it"},
		{"hosted, no usage reading, run started by the node", nodeProcess, "supervisor-session", "own session wrote it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ff, d := filedReport(t, noRepo)
			if tc.hosted != "" {
				check(t, ff.db.tx.RecordHostedL3Heartbeat(t.Context(), domain.HostedL3Heartbeat{MemberID: owner.ID, NodeID: ff.node.ID, Epoch: 1, SessionID: tc.hosted}))
			}
			d = ff.deliverReportAs(d.ID, tc.instance, "supervisor-session", "own")
			if v := ff.approveAsL3(d); !strings.Contains(v.OpenReason, tc.why) {
				t.Errorf("open reason = %q, want %q", v.OpenReason, tc.why)
			}
			equal(t, "item view", unwrap(ff.svc.DossierView(t.Context(), d.ID))(t).SeenByL3, false)
			if d.Intent.HasRequiredCommandCheck() {
				probe := pullCurrentVerifier(t, ff, d)
				unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, probeReceipt(*probe.Run, d, domain.VerificationPass)))(t)
			}
			pullReviewFixtureRole(t, ff, domain.RunReviewer)
		})
	}
}

// A denial, a new delivery and a changed goal end the approval, and the review is owed again.
func TestReviewIsOwedAgainAfterL3Approval(t *testing.T) {
	ctx := t.Context()
	t.Run("denied", func(t *testing.T) {
		ff, d := reportFixture(t, noRepo)
		v := ff.approveAsL3(d)
		unwrap(ff.svc.DenyVerdict(ctx, owner, DenyVerdictRequest{VerdictID: v.ID, Reason: "alice wants a review"}))(t)
		equal(t, "reviews", ff.reviews(d.ID), 1)
	})
	t.Run("new delivery", func(t *testing.T) {
		ff, d := reportFixture(t, noRepo)
		ff.approveAsL3(d)
		req := verdict(d, "reject", domain.DecisionReject)
		req.Reason = "bob's numbers are missing"
		unwrap(ff.svc.RecordVerdict(ctx, owner, req))(t)
		d = ff.deliverReport(d.ID, "second")
		equal(t, "reviews", ff.reviews(d.ID), 1)
	})
	t.Run("changed goal", func(t *testing.T) {
		ff, d := reportFixture(t, noRepo)
		ff.approveAsL3(d)
		ff.steer(ff.dossier(d.ID), domain.SteerGoalAcceptance, domain.SteerPayload{Intent: &domain.IntentDraft{Goal: "Report on April", Acceptance: d.Intent.Acceptance}})
		d = ff.deliverReport(d.ID, "second")
		equal(t, "reviews", ff.reviews(d.ID), 1)
	})
}

// An approval that answers a review without a conclusion leaves no review to wait for.
func TestL3ApprovalClosesReportWithUnfinishedReviews(t *testing.T) {
	ctx := t.Context()
	ff, d := reportFixture(t, func(draft *domain.DossierDraft) {
		noRepo(draft)
		draft.Intent.Acceptance = slices.Clone(draft.Intent.Acceptance[1:])
	})
	for range 4 {
		if ff.dossier(d.ID).State != domain.DossierDelivered {
			break
		}
		run := *pullReviewFixtureRole(t, ff, domain.RunReviewer).Run
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunSucceeded}))(t)
	}
	held := ff.dossier(d.ID)
	equal(t, "held", held.State, domain.DossierRunning)
	equal(t, "open reason", ff.approveAsL3(held).OpenReason, "")
	equal(t, "state", ff.dossier(d.ID).State, domain.DossierConfirmed)
}
