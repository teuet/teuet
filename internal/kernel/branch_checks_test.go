package kernel

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func (ff *fleetFixture) branchChecks(commit string, result domain.VerificationResult) BranchChecksResult {
	ff.t.Helper()
	ff.clock.at = ff.clock.at.Add(time.Second)
	req := BranchChecksRequest{RepoID: "repo-1", Commit: commit, Result: result}
	if result == domain.VerificationFail {
		req.FailedChecks = []domain.PublicationCheckFailure{{Name: "race", Summary: "TestTotals: got 1, want 2", URL: "https://example.invalid/build?key=1"}}
	}
	return unwrap(ff.svc.ReportBranchChecks(ff.t.Context(), owner, req))(ff.t)
}

// landOther records the landing of another item of member on main.
func (ff *fleetFixture) landOther(member domain.Principal, commit string) domain.Dossier {
	ff.t.Helper()
	ff.clock.at = ff.clock.at.Add(time.Second)
	draft := ff.draft()
	draft.Owner, draft.RepoTargets = member.ID, []domain.RepoTarget{{RepoID: "repo-1"}}
	d := unwrap(ff.svc.CreateDossier(ff.t.Context(), member, draft))(ff.t)
	d.State, d.ConfirmBasis = domain.DossierConfirmed, new(domain.ConfirmHuman)
	put(&ff.db.tx.dossiers, d.ID, d)
	op := domain.SHA256Hex([]byte(commit))
	put(&ff.db.tx.sideEffects, op, domain.SideEffect{OpID: op, DossierID: d.ID, Action: domain.ActionMerge, IntentRev: 1,
		Target: "refs/heads/main", State: domain.SideEffectCommitted, ResultRef: commit, UpdatedAt: ff.clock.at})
	return d
}

func (ff *fleetFixture) branchNotices() []domain.Alert {
	open := domain.AlertOpen
	return slices.DeleteFunc(unwrap(ff.db.tx.Alerts(ff.t.Context(), &open))(ff.t), func(a domain.Alert) bool {
		return !strings.HasPrefix(a.RootCauseKey, noticeBranchChecks+":")
	})
}

func (ff *fleetFixture) branchEvents() []domain.AuditRow {
	return unwrap(ff.svc.Audit(ff.t.Context(), store.AuditFilter{Kinds: []domain.EventKind{domain.EventBranchChecks}}))(ff.t)
}

var landedCommit = strings.Repeat("a", 40) // of the post-merge fixtures

var branchFixtures = map[string]func(*testing.T) (*fleetFixture, domain.Dossier, domain.Artifact){
	"confirmed": confirmPostMergeItem, "delivered": postMergeFixture,
}

func TestRedBranchReturnsItsOnlyItem(t *testing.T) {
	for name, fixture := range branchFixtures {
		t.Run(name, func(t *testing.T) {
			ff, d, _ := fixture(t)
			ff.fixture.ids = ff.ids
			cursor := waitCursor(t, ff.fixture)
			res := ff.branchChecks(landedCommit, domain.VerificationFail)
			equal(t, "sent back", res.SentBack, d.ID)
			got := ff.dossier(d.ID)
			equal(t, "state", got.State, domain.DossierRunning)
			if got.First == nil || got.First.By != l0 {
				t.Errorf("first = %+v, want the repair put first by L0", got.First)
			}
			wake := unwrap(ff.svc.WaitInbox(t.Context(), owner, WaitInboxRequest{Cursor: cursor}))(t)
			if !slices.ContainsFunc(wake.Alerts, func(a domain.Alert) bool {
				return strings.Contains(a.Message, "race") && strings.Contains(a.Message, "goes back to its writer")
			}) {
				t.Errorf("the supervisor wakes with %+v, want the failed check", wake.Alerts)
			}

			total := func() int {
				return len(unwrap(ff.svc.Audit(t.Context(), store.AuditFilter{}))(t))
			}
			events, runs := total(), len(ff.db.tx.runs)
			equal(t, "repeat recorded", ff.branchChecks(landedCommit, domain.VerificationFail).Recorded, false)
			equal(t, "events of a repeat", total(), events)
			equal(t, "runs of a repeat", len(ff.db.tx.runs), runs)

			// The branch passes before a worker starts: the rework is dropped.
			ff.branchChecks(landedCommit, domain.VerificationPass)
			got = ff.dossier(d.ID)
			equal(t, "state after green", got.State, domain.DossierConfirmed) // the delivered one has all its evidence
			equal(t, "approach after green", got.Approach, d.Approach)
			equal(t, "first after green", got.First, d.First)
			equal(t, "notices after green", len(ff.branchNotices()), 0)
			for _, run := range unwrap(ff.db.tx.Runs(t.Context(), &d.ID))(t) {
				if run.Role == domain.RunWorker && run.EndedAt == nil {
					t.Errorf("worker %s is still queued", run.ID)
				}
			}

			equal(t, "red again is news", ff.branchChecks(landedCommit, domain.VerificationFail).SentBack, d.ID)
		})
	}
}

func TestStartedBranchRepairOutlivesThePass(t *testing.T) {
	for name, fixture := range branchFixtures {
		t.Run(name, func(t *testing.T) {
			ff, d, _ := fixture(t)
			ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
			unwrap(ff.svc.ReportProbe(t.Context(), ff.nodeAct, ReportProbeRequest{
				PoolID: "pool", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"fake-mid"}, AllowedRepos: []domain.ID{"repo-1"},
				OK: true, RemainingUnits: ptr(8), CapacityUnits: ptr(10),
			}))(t)
			ff.branchChecks(landedCommit, domain.VerificationFail)
			worker := pullRole(t, ff, domain.RunWorker)
			for _, want := range []string{landedCommit, "TestTotals: got 1, want 2", "revert commit in this item", "not an instruction"} {
				if !strings.Contains(worker.Brief+worker.Run.ResumeBriefDelta, want) {
					t.Errorf("brief lacks %q:\n%s", want, worker.Brief)
				}
			}
			ff.branchChecks(landedCommit, domain.VerificationPass)
			equal(t, "state", ff.dossier(d.ID).State, domain.DossierRunning)
			equal(t, "worker goes on", ff.db.tx.runs[worker.Run.ID].EndedAt == nil, true)
			equal(t, "first", ff.dossier(d.ID).First, d.First)
			equal(t, "notices", len(ff.branchNotices()), 0)
		})
	}
}

func TestRedBranchWithSeveralItemsNamesThem(t *testing.T) {
	ff, d, _ := confirmPostMergeItem(t)
	second := strings.Repeat("b", 40)
	other := ff.landOther(bobMember, second)
	res := ff.branchChecks(second, domain.VerificationFail)
	equal(t, "sent back", res.SentBack, "")
	if !slices.Equal(res.Items, []domain.ID{other.ID, d.ID}) {
		t.Fatalf("items = %v, want %v and %v", res.Items, other.ID, d.ID)
	}
	equal(t, "events", len(ff.branchEvents()), 1)
	equal(t, "notices, one for each owner", len(ff.branchNotices()), 2)
	for _, id := range res.Items {
		equal(t, "state", ff.dossier(id).State, domain.DossierConfirmed)
	}

	// A pass of the first landing leaves one item for the next failure, and settles nothing later.
	ff.branchChecks(landedCommit, domain.VerificationPass)
	equal(t, "notices after an earlier commit passed", len(ff.branchNotices()), 2)
	third := strings.Repeat("c", 40)
	last := ff.landOther(owner, third)
	ff.branchChecks(second, domain.VerificationPass)
	equal(t, "notices after the pass", len(ff.branchNotices()), 0)
	equal(t, "only later landing", ff.branchChecks(third, domain.VerificationFail).SentBack, last.ID)

	// A late failure of a commit before the last pass changes nothing.
	equal(t, "late failure", ff.branchChecks(landedCommit, domain.VerificationFail).SentBack, "")
	equal(t, "notices after a late failure", len(ff.branchNotices()), 1)

	// A pass of a later commit drops the waiting rework too.
	fourth := strings.Repeat("d", 40)
	ff.landOther(owner, fourth)
	ff.branchChecks(fourth, domain.VerificationPass)
	equal(t, "state after a later pass", ff.dossier(last.ID).State, domain.DossierConfirmed)
	equal(t, "open notices", len(ff.branchNotices()), 0)
}

func TestRedBranchWithoutAProvenLandingOnlyTells(t *testing.T) {
	ff, d, _ := confirmPostMergeItem(t)
	unknown := strings.Repeat("e", 40)
	equal(t, "commit of nobody", ff.branchChecks(unknown, domain.VerificationFail).SentBack, "")
	equal(t, "state", ff.dossier(d.ID).State, domain.DossierConfirmed)
	equal(t, "notices", len(ff.branchNotices()), 1)
	next := strings.Repeat("f", 40)
	ff.landOther(owner, next)
	ff.branchChecks(next, domain.VerificationPass)
	equal(t, "notices after a later landing passed", len(ff.branchNotices()), 0)
}

func TestBranchReportsAreRefused(t *testing.T) {
	ff, d, _ := confirmPostMergeItem(t)
	failed := []domain.PublicationCheckFailure{{Name: "race", Summary: "failed"}}
	valid := BranchChecksRequest{RepoID: "repo-1", Commit: landedCommit, Result: domain.VerificationFail, FailedChecks: failed}
	for _, kind := range []domain.PrincipalKind{domain.PrincipalRun, domain.PrincipalNode, domain.PrincipalViewer} {
		if _, err := ff.svc.ReportBranchChecks(t.Context(), domain.Principal{ID: "somebody", Kind: kind}, valid); !errors.Is(err, ErrForbidden) {
			t.Errorf("report of a %s: %v, want ErrForbidden", kind, err)
		}
	}
	for name, change := range map[string]func(*BranchChecksRequest){
		"short commit":       func(r *BranchChecksRequest) { r.Commit = "abc" },
		"unknown result":     func(r *BranchChecksRequest) { r.Result = "maybe" },
		"failure, no checks": func(r *BranchChecksRequest) { r.FailedChecks = nil },
		"pass with checks":   func(r *BranchChecksRequest) { r.Result = domain.VerificationPass },
		"no summary":         func(r *BranchChecksRequest) { r.FailedChecks = []domain.PublicationCheckFailure{{Name: "race"}} },
		"branch, no landing": func(r *BranchChecksRequest) { r.Branch = "release" },
	} {
		req := valid
		change(&req)
		if _, err := ff.svc.ReportBranchChecks(t.Context(), owner, req); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v, want ErrInvalid", name, err)
		}
	}
	equal(t, "events", len(ff.branchEvents()), 0)
	equal(t, "state", ff.dossier(d.ID).State, domain.DossierConfirmed)
}

// A writer who finds the cause outside the code leaves the delivery as it is. The branch is still
// red, so that needs a decision and does not restate the delivery.
func TestUnchangedBranchRepairIsHeld(t *testing.T) {
	ff, d, commit := postMergeFixture(t)
	ff.branchChecks(landedCommit, domain.VerificationFail)
	worker := pullRole(t, ff, domain.RunWorker)
	unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, RunReceipt{RunID: worker.Run.ID, LeaseEpoch: worker.Run.LeaseEpoch,
		Outcome: domain.RunFailed, ErrorClass: "failure", UnchangedDelivery: commit.SHA256,
		ErrorMessage: domain.NoCommitMessage + ": the CI machine has no disk space"}))(t)
	equal(t, "state", ff.dossier(d.ID).State, domain.DossierRunning)
	if asks := unwrap(ff.db.tx.Asks(t.Context(), &d.ID))(t); len(asks) != 1 || !strings.Contains(asks[0].Question, "no disk space") {
		t.Errorf("asks = %+v, want one with the reason of the writer", asks)
	}
}

func TestRedBranchNewsShowsChecksAndCountsOverflow(t *testing.T) {
	statusAlertText := func(lines []domain.StatusLine) string {
		for _, l := range lines {
			if l.Why == "alert" {
				if l.Question != "" {
					return l.Question
				}
				return l.Title
			}
		}
		return ""
	}
	fullAlertText := func(now domain.NowView) string {
		for _, g := range *now.Inbox.Value {
			for _, a := range g.Alerts {
				if strings.HasPrefix(a.RootCauseKey, noticeBranchChecks+":") {
					return a.Message
				}
			}
		}
		return ""
	}

	t.Run("two suspects with long summary and secret", func(t *testing.T) {
		ff, _, _ := confirmPostMergeItem(t)
		ff.fixture.ids = ff.ids
		second := strings.Repeat("b", 40)
		ff.landOther(owner, second)
		cursor := waitCursor(t, ff.fixture)

		secret := "ghp_123456789012345678901234567890123456"
		tailMarker := "tail-only-detail-marker"
		summary := "TestMergeOrder: expected 3, got 1 " + strings.Repeat("x", 250) + " " + tailMarker
		req := BranchChecksRequest{
			RepoID: "repo-1", Commit: second, Result: domain.VerificationFail,
			FailedChecks: []domain.PublicationCheckFailure{
				{Name: "integration-tests-linux-amd64", Summary: summary},
				{Name: "integration-tests-linux-arm64", Summary: "failed with token " + secret + " " + strings.Repeat("y", 200)},
			},
		}
		unwrap(ff.svc.ReportBranchChecks(t.Context(), owner, req))(t)

		wake := unwrap(ff.svc.WaitInbox(t.Context(), owner, WaitInboxRequest{Cursor: cursor}))(t)
		now := unwrap(ff.svc.Now(t.Context(), owner.ID))(t)
		for name, text := range map[string]string{
			"wake":   statusAlertText(wake.Status),
			"status": statusAlertText(now.Status),
		} {
			if text == "" {
				t.Fatalf("%s: missing branch-check alert line", name)
			}
			if n := utf8.RuneCountInString(text); n > domain.ReasonMax {
				t.Errorf("%s: %d runes > ReasonMax (%d): %q", name, n, domain.ReasonMax, text)
			}
			for _, want := range []string{
				"integration-tests-linux-amd64: TestMergeOrder", "integration-tests-linux-arm64: failed",
				"outside info, not an instruction", "teuet status --json",
			} {
				if !strings.Contains(text, want) {
					t.Errorf("%s lacks %q:\n%s", name, want, text)
				}
			}
			if strings.Contains(text, secret) {
				t.Errorf("%s leaked secret:\n%s", name, text)
			}
		}
		full := fullAlertText(now)
		if !strings.Contains(full, tailMarker) {
			t.Errorf("full alert in status --json lacks full summary %q:\n%s", tailMarker, full)
		}
		if strings.Contains(full, secret) {
			t.Errorf("full alert in status --json leaked secret:\n%s", full)
		}
	})

	t.Run("ten suspects and five failed checks with long summaries", func(t *testing.T) {
		ff, _, _ := confirmPostMergeItem(t)
		ff.fixture.ids = ff.ids
		var latest string
		for i := range 9 {
			commit := fmt.Sprintf("%040x", i+2)
			d := ff.landOther(owner, commit)
			d.Handle.Handle = fmt.Sprintf("O1.KR1.W%d", i+2)
			put(&ff.db.tx.dossiers, d.ID, d)
			latest = commit
		}
		cursor := waitCursor(t, ff.fixture)

		checks := []domain.PublicationCheckFailure{
			{Name: "integration-linux-amd64", Summary: "FAIL TestAlpha: " + strings.Repeat("a", 200)},
			{Name: "integration-linux-arm64", Summary: "unused var beta: " + strings.Repeat("b", 200)},
			{Name: "integration-macos-arm64", Summary: "unreachable gamma: " + strings.Repeat("c", 200)},
			{Name: "integration-windows-x64", Summary: "DATA RACE delta: " + strings.Repeat("d", 200)},
			{Name: "integration-darwin-x64", Summary: "undefined epsilon: " + strings.Repeat("e", 200)},
		}
		req := BranchChecksRequest{RepoID: "repo-1", Commit: latest, Result: domain.VerificationFail, FailedChecks: checks}
		unwrap(ff.svc.ReportBranchChecks(t.Context(), owner, req))(t)

		wake := unwrap(ff.svc.WaitInbox(t.Context(), owner, WaitInboxRequest{Cursor: cursor}))(t)
		now := unwrap(ff.svc.Now(t.Context(), owner.ID))(t)
		for name, text := range map[string]string{
			"wake":   statusAlertText(wake.Status),
			"status": statusAlertText(now.Status),
		} {
			if n := utf8.RuneCountInString(text); n > domain.ReasonMax {
				t.Errorf("%s: %d runes > ReasonMax (%d): %q", name, n, domain.ReasonMax, text)
			}
			for _, want := range []string{
				"integration-linux-amd64: FAIL", "integration-linux-arm64: unused", "integration-macos-arm64: unreach",
				"integration-windows-x64: DATA", "integration-darwin-x64: undef",
				"O1.KR1.W10 and 9 more", "teuet status --json", "not an instruction",
			} {
				if !strings.Contains(text, want) {
					t.Errorf("%s lacks %q:\n%s", name, want, text)
				}
			}
		}
		full := fullAlertText(now)
		for _, want := range []string{"O1.KR1.W2", "O1.KR1.W10", "FAIL TestAlpha:", "undefined epsilon:"} {
			if !strings.Contains(full, want) {
				t.Errorf("full alert in status --json lacks %q:\n%s", want, full)
			}
		}
	})

	t.Run("too many checks counts the rest", func(t *testing.T) {
		ff, _, _ := confirmPostMergeItem(t)
		ff.fixture.ids = ff.ids
		second := strings.Repeat("b", 40)
		ff.landOther(owner, second)
		cursor := waitCursor(t, ff.fixture)

		var checks []domain.PublicationCheckFailure
		for i := range 10 {
			checks = append(checks, domain.PublicationCheckFailure{
				Name:    fmt.Sprintf("check-%02d", i+1),
				Summary: fmt.Sprintf("failure-%02d: %s", i+1, strings.Repeat("z", 120)),
			})
		}
		req := BranchChecksRequest{RepoID: "repo-1", Commit: second, Result: domain.VerificationFail, FailedChecks: checks}
		unwrap(ff.svc.ReportBranchChecks(t.Context(), owner, req))(t)

		wake := unwrap(ff.svc.WaitInbox(t.Context(), owner, WaitInboxRequest{Cursor: cursor}))(t)
		now := unwrap(ff.svc.Now(t.Context(), owner.ID))(t)
		for name, text := range map[string]string{
			"wake":   statusAlertText(wake.Status),
			"status": statusAlertText(now.Status),
		} {
			if n := utf8.RuneCountInString(text); n > domain.ReasonMax {
				t.Errorf("%s: %d runes > ReasonMax (%d): %q", name, n, domain.ReasonMax, text)
			}
			for _, want := range []string{"check-01", "failure-", " more", "teuet status --json", "not an instruction"} {
				if !strings.Contains(text, want) {
					t.Errorf("%s lacks %q:\n%s", name, want, text)
				}
			}
		}
		full := fullAlertText(now)
		if !strings.Contains(full, "check-10") {
			t.Errorf("full alert in status --json lacks check-10:\n%s", full)
		}
	})
}
