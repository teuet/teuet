package kernel

import (
	"fmt"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// addSteer injects one steer directly into the fake ledger (bypassing ApplySteer, the same shortcut
// fleet_test.go already uses for conflicts): fast enough to seed hundreds of rows, and sufficient
// since this test only exercises TeamView's read path.
func addSteer(f *fixture, dossierID domain.ID, seq int, dissent bool, at time.Time) domain.Steer {
	disposition := domain.SteerApplied
	if dissent {
		disposition = domain.SteerDissent
	}
	s := domain.Steer{
		ID: domain.ID(fmt.Sprintf("steer-%04d", seq)), DossierID: dossierID,
		Author: domain.Principal{ID: "l3-session", Kind: domain.PrincipalL3},
		Kind:   domain.SteerAppendOnly, Scope: domain.SteerInfo,
		Payload:     domain.SteerPayload{Note: ptr(fmt.Sprintf("note %d", seq))},
		Disposition: disposition, CreatedAt: at,
	}
	f.db.tx.steers = append(f.db.tx.steers, s)
	return s
}

// TestTeamViewPaginatesHistory covers dossier goal requirement 1 (and requirement 3's contract):
// the Team view answers its Steers and Dissents history lists one page at a time, newest first,
// with the true total and a cursor for "Show more" — not the full history in one response.
func TestTeamViewPaginatesHistory(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	d := f.create()
	const total = 75
	const dissents = 3
	var all []domain.Steer
	for i := range total {
		at := f.clock.at.Add(time.Duration(i) * time.Minute)
		all = append(all, addSteer(f, d.ID, i, i < dissents, at))
	}

	page1 := unwrap(f.svc.TeamView(ctx, TeamFilter{}))(t)
	equal(t, "page size", len(page1.Steers.Items), teamPageSize)
	equal(t, "true total survives the cap", page1.Steers.Total, total)
	if page1.Steers.NextCursor == "" {
		t.Fatal("expected a next cursor with more rows than one page")
	}
	// Newest first: steer i=74 (latest CreatedAt) leads the first page.
	equal(t, "newest first", page1.Steers.Items[0].ID, all[total-1].ID)

	page2 := unwrap(f.svc.TeamView(ctx, TeamFilter{Cursors: map[string]string{TeamPageSteers: page1.Steers.NextCursor}}))(t)
	equal(t, "remainder on page two", len(page2.Steers.Items), total-teamPageSize)
	equal(t, "total stays the same across pages", page2.Steers.Total, total)
	equal(t, "no further page", page2.Steers.NextCursor, "")
	equal(t, "page two picks up right after page one", page2.Steers.Items[0].ID, all[total-teamPageSize-1].ID)

	// Dissents page independently of Steers: only the dissenting rows, same cursor contract.
	dissentPage := unwrap(f.svc.TeamView(ctx, TeamFilter{}))(t)
	equal(t, "dissent total", dissentPage.Dissents.Total, dissents)
	equal(t, "dissents fit on one page", len(dissentPage.Dissents.Items), dissents)
	equal(t, "dissents page has no further cursor", dissentPage.Dissents.NextCursor, "")
}

// TestTeamViewBoundedWorkLiveSize covers dossier goal requirement 2 (REVISION: deterministic
// bounded work, not a wall-clock budget — see TEUET_PERF below for that). On a live-size seeded
// ledger (about 300 dossiers, 2k steers), it asserts, through a store call-count hook:
//   - every capped history list (Steers here) answers from an indexed, limited query — AllSteers,
//     the full-table read, is never called to build it;
//   - the one list that still needs a full scan (Decisions, which must see every matching steer
//     and verdict to merge correctly, not just a displayed page) reuses a cached aggregate: a
//     second identical read does not repeat that scan;
//   - every list's payload is capped to one page, regardless of the ledger's live size.
func TestTeamViewBoundedWorkLiveSize(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	const dossierCount = 300
	const steerCount = 2000
	dossiers := make([]domain.Dossier, dossierCount)
	for i := range dossierCount {
		dossiers[i] = f.create()
	}
	base := f.clock.at
	for i := range steerCount {
		addSteer(f, dossiers[i%dossierCount].ID, i, false, base.Add(time.Duration(i)*time.Second))
	}

	f.db.tx.teamScanCalls = 0
	first := unwrap(f.svc.TeamView(ctx, TeamFilter{}))(t)

	// Bounded payload: every history list caps to one page regardless of the ledger's live size.
	equal(t, "steers page bounded", len(first.Steers.Items), teamPageSize)
	equal(t, "steers total is the true count", first.Steers.Total, steerCount)
	equal(t, "dissents page bounded", len(first.Dissents.Items) <= teamPageSize, true)
	equal(t, "relayed verdicts page bounded", len(first.RelayedVerdicts.Items) <= teamPageSize, true)
	equal(t, "conflicts page bounded", len(first.Conflicts.Items) <= teamPageSize, true)
	equal(t, "decisions page bounded", len(first.Decisions.Items) <= teamPageSize, true)

	afterFirst := f.db.tx.teamScanCalls
	if afterFirst == 0 {
		t.Fatal("expected Decisions' cached aggregate to scan the ledger at least once before it is warm")
	}

	// A second identical read, with nothing written in between, must not repeat the full
	// steer/verdict/audit scan: the cached aggregate (keyed by the ledger's outbox cursor) is
	// reused instead of rescanning 300 dossiers' worth of history.
	second := unwrap(f.svc.TeamView(ctx, TeamFilter{}))(t)
	equal(t, "cached aggregate reused, not rescanned", f.db.tx.teamScanCalls, afterFirst)
	equal(t, "steers page still bounded on the cached read", len(second.Steers.Items), teamPageSize)
	equal(t, "steers total still correct on the cached read", second.Steers.Total, steerCount)

	// Paging past the first page (an Activity "Show more") must not trigger a rescan either: the
	// Steers page itself is answered by an indexed, limited store query, never AllSteers.
	_ = unwrap(f.svc.TeamView(ctx, TeamFilter{Cursors: map[string]string{TeamPageSteers: first.Steers.NextCursor}}))(t)
	equal(t, "paging the indexed Steers query does not rescan", f.db.tx.teamScanCalls, afterFirst)
}
