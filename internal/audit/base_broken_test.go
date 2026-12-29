package audit_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/inbox"
	"github.com/teuet/teuet/internal/store"
)

// reportBrokenBase records a verifier run of the item whose receipt reported packages: a list, or
// a list for each repository.
func (f *auditFixture) reportBrokenBase(item domain.ID, packages any, at time.Time) {
	f.t.Helper()
	run := domain.Run{ID: domain.ID("r-" + string(item) + at.Format("150405")), DossierID: &item, Role: domain.RunVerifier, Runtime: "fake", NodeID: "node-1", LeaseEpoch: 1, IntentRev: 1, QueuedAt: at}
	f.insertRun(run)
	run.EndedAt, run.Outcome = &at, ptr(domain.RunSucceeded)
	raw, _ := json.Marshal(packages)
	field := domain.PackagesBrokenOnBaseField
	if _, several := packages.(map[domain.ID][]string); several {
		field = domain.RepoPackagesBrokenOnBaseField
	}
	ev := f.ev(domain.EventRunCompleted, domain.EntityRun, run.ID, &item, at)
	ev.Detail.Changes = []domain.FieldChange{{Field: field, After: raw}}
	f.update(func(tx store.Tx) error { return tx.UpdateRun(f.t.Context(), run.LeaseEpoch, run, ev) })
}

func (f *auditFixture) openBaseBroken(now time.Time) map[string]domain.Alert {
	f.t.Helper()
	f.update(func(tx store.Tx) error {
		_, err := f.eng.RunDetectors(f.t.Context(), tx, waitsOf(tx), nil, nil, now)
		return err
	})
	open := domain.AlertOpen
	var alerts []domain.Alert
	f.update(func(tx store.Tx) (err error) { alerts, err = tx.Alerts(f.t.Context(), &open); return })
	byRoot := map[string]domain.Alert{}
	for _, a := range alerts {
		if a.Kind == domain.AlertBaseBroken {
			byRoot[a.RootCauseKey] = a
		}
	}
	return byRoot
}

func TestBaseBrokenAlertOpensOncePerRepository(t *testing.T) {
	f := newAuditFixture(t)
	target := func(repo domain.ID) []domain.RepoTarget { return []domain.RepoTarget{{RepoID: repo}} }
	f.insertDossier(domain.Dossier{ID: "d-1", Owner: "alice", State: domain.DossierDelivered, RepoTargets: target("repo-1")})
	f.insertDossier(domain.Dossier{ID: "d-2", Owner: "bob", State: domain.DossierDelivered, RepoTargets: target("repo-1")})
	f.insertDossier(domain.Dossier{ID: "d-3", Owner: "alice", State: domain.DossierDelivered, RepoTargets: target("repo-2")})
	first := baseTime.Add(time.Hour)
	second := first.Add(time.Hour)
	f.reportBrokenBase("d-1", []string{"example.invalid/alice/ui"}, first)
	f.reportBrokenBase("d-2", []string{"example.invalid/bob/db"}, second)
	f.reportBrokenBase("d-3", []string{"example.invalid/alice/web"}, second)

	// Detection repeats without opening a second alert.
	f.openBaseBroken(second)
	alerts := f.openBaseBroken(second.Add(time.Minute))
	if len(alerts) != 3 {
		t.Fatalf("alerts = %+v, want one per repository and owner", alerts)
	}
	if bob := alerts["base_broken:repo-1:bob"]; bob.Addressee != "bob" || !slices.Equal(bob.DossierIDs, []domain.ID{"d-2"}) {
		t.Fatalf("repo-1 alert of bob = %+v", bob)
	}
	one := alerts["base_broken:repo-1"]
	if one.Addressee != "alice" || one.Tier != domain.InboxFYI ||
		!strings.Contains(one.Message, "example.invalid/alice/ui") || !strings.Contains(one.Message, "example.invalid/bob/db") ||
		strings.Contains(one.Message, "example.invalid/alice/web") {
		t.Fatalf("repo-1 alert = %+v", one)
	}
	two := alerts["base_broken:repo-2"]
	if two.Addressee != "alice" || !strings.Contains(two.Message, "example.invalid/alice/web") {
		t.Fatalf("repo-2 alert = %+v", two)
	}

	// The first report ages out of the window; the alert keeps the later one.
	alerts = f.openBaseBroken(first.Add(audit.BaseBrokenWindow))
	if bob := alerts["base_broken:repo-1:bob"]; bob.Message == "" || strings.Contains(bob.Message, "example.invalid/alice/ui") || len(alerts) != 2 {
		t.Fatalf("after the first report aged out: %+v", alerts)
	}
	if alerts = f.openBaseBroken(second.Add(audit.BaseBrokenWindow)); len(alerts) != 0 {
		t.Fatalf("alerts after the window = %+v, want none", alerts)
	}
}

func TestBaseBrokenLooksAtEachRepositoryOfAnItem(t *testing.T) {
	f := newAuditFixture(t)
	f.insertDossier(domain.Dossier{ID: "d-1", Owner: "alice", State: domain.DossierDelivered, RepoTargets: []domain.RepoTarget{{RepoID: "repo-1"}, {RepoID: "repo-2"}}})
	at := baseTime.Add(time.Hour)
	f.reportBrokenBase("d-1", []string{"example.invalid/unknown"}, at)
	if alerts := f.openBaseBroken(at); len(alerts) != 0 {
		t.Fatalf("alerts for packages without a repository = %+v", alerts)
	}
	f.reportBrokenBase("d-1", map[domain.ID][]string{"repo-2": {"example.invalid/bob/db"}}, at.Add(time.Minute))
	alerts := f.openBaseBroken(at.Add(time.Minute))
	if got := alerts["base_broken:repo-2"]; len(alerts) != 1 || !strings.HasSuffix(got.Message, ": example.invalid/bob/db") {
		t.Fatalf("alerts = %+v, want one for repo-2", alerts)
	}
}

// TestAlertsReachEveryoneConcerned stalls runs of two owners, then only one without an item.
func TestAlertsReachEveryoneConcerned(t *testing.T) {
	f := newAuditFixture(t)
	queue := func(id domain.ID, item *domain.ID) domain.Run {
		run := domain.Run{ID: id, DossierID: item, Role: domain.RunMerge, QueuedAt: baseTime}
		if item != nil {
			run.IntentRev = 1
		}
		f.update(func(tx store.Tx) error {
			return tx.InsertRun(t.Context(), run, f.ev(domain.EventRunQueued, domain.EntityRun, id, item, baseTime))
		})
		return run
	}
	stalls := func(at time.Time) map[string]domain.Alert {
		f.update(func(tx store.Tx) error {
			_, err := f.eng.RunDetectors(t.Context(), tx, waitsOf(tx), nil, nil, at)
			return err
		})
		var alerts []domain.Alert
		f.update(func(tx store.Tx) (err error) { alerts, err = tx.Alerts(t.Context(), new(domain.AlertOpen)); return })
		out := map[string]domain.Alert{}
		for _, a := range alerts {
			if a.Kind == domain.AlertDispatchStall {
				out[a.RootCauseKey] = a
			}
		}
		return out
	}
	var runs []domain.Run
	for item, owner := range map[domain.ID]domain.ID{"d-1": "alice", "d-2": "bob"} {
		f.insertDossier(domain.Dossier{ID: item, Owner: owner, State: domain.DossierDelivered})
		runs = append(runs, queue("r-"+item, &item))
	}
	now := baseTime.Add(time.Hour)
	first := stalls(now)
	alice, bob := first["dispatch_stall:merge"], first["dispatch_stall:merge:bob"]
	if len(first) != 2 || alice.Addressee != "alice" || !slices.Equal(alice.DossierIDs, []domain.ID{"d-1"}) ||
		bob.Addressee != "bob" || !slices.Equal(bob.DossierIDs, []domain.ID{"d-2"}) {
		t.Fatalf("alerts = %+v, want one for each owner", first)
	}
	for _, run := range runs {
		run.EndedAt, run.Outcome = &now, new(domain.RunCancelled)
		f.update(func(tx store.Tx) error {
			return tx.UpdateRun(t.Context(), 0, run, f.ev(domain.EventRunCompleted, domain.EntityRun, run.ID, run.DossierID, now))
		})
	}
	queue("r-none", nil)
	second := stalls(now.Add(time.Minute))
	if len(second) != 2 || second["dispatch_stall:merge"].ID != alice.ID || second["dispatch_stall:merge:bob"].ID != bob.ID {
		t.Fatalf("alerts without an owner = %+v, want the same two for the people of the space", second)
	}
}

func TestFailoverAlertOpensForEachOwner(t *testing.T) {
	f := newAuditFixture(t)
	seen := map[domain.ID]domain.ID{}
	for _, owner := range []domain.ID{"alice", "bob", "alice", "bob"} {
		item := "d-" + owner
		if seen[owner] == "" {
			f.insertDossier(domain.Dossier{ID: item, Owner: owner, State: domain.DossierRunning})
		}
		var got domain.Alert
		f.update(func(tx store.Tx) (err error) {
			got, _, err = audit.ObserveAlert(t.Context(), tx, f.ids, l0Actor, domain.Alert{Kind: domain.AlertFailover, RootCauseKey: "quota_exhausted:pool-1",
				Addressee: owner, Tier: domain.InboxP1, Message: "quota exhausted", DossierIDs: []domain.ID{item}}, baseTime)
			return err
		})
		if got.Addressee != owner || !slices.Equal(got.DossierIDs, []domain.ID{item}) || seen[owner] != "" && seen[owner] != got.ID {
			t.Fatalf("alert for %s = %+v, first %s", owner, got, seen[owner])
		}
		seen[owner] = got.ID
	}
	if seen["alice"] == seen["bob"] {
		t.Fatal("two owners share one alert")
	}
}

func (f *auditFixture) insertRequiredCheckDossier(id, owner, repo domain.ID, checkID domain.ID, spec string) {
	f.t.Helper()
	f.insertDossier(domain.Dossier{
		ID: id, Owner: owner, State: domain.DossierDelivered,
		RepoTargets: []domain.RepoTarget{{RepoID: repo}},
		Intent: domain.Intent{
			Rev:        1,
			SHA256:     domain.SHA256Hex([]byte("intent-" + string(id))),
			Goal:       "goal " + string(id),
			Acceptance: []domain.Check{{ID: checkID, Kind: domain.CheckProbe, Required: true, Spec: spec}},
		},
	})
}

func (f *auditFixture) recordProbe(item, checkID domain.ID, res domain.VerificationResult, failure string, at time.Time) {
	f.t.Helper()
	pid := domain.ID("p-" + string(item) + "-" + string(checkID) + "-" + at.Format("150405.000"))
	runID := domain.ID("run-" + string(pid))
	f.insertRun(domain.Run{
		ID: runID, DossierID: &item, Role: domain.RunVerifier, Runtime: "fake", NodeID: "node-1",
		LeaseEpoch: 1, IntentRev: 1, QueuedAt: at, EndedAt: &at, Outcome: ptr(domain.RunSucceeded),
	})
	artHash := domain.Hash(strings.Repeat("b", 64))
	f.update(func(tx store.Tx) error {
		p := domain.ProbeResult{
			ID: pid, DossierID: item, IntentRev: 1, DeliverySHA256: artHash,
			CheckID: checkID, RunID: runID, EvidenceSHA256: artHash,
			Result: res, RecordedAt: at,
		}
		ev := f.ev(domain.EventProbeRecorded, domain.EntityProbe, p.ID, &item, at)
		if failure != "" {
			raw, _ := json.Marshal(failure)
			ev.Detail.Changes = []domain.FieldChange{{Field: domain.ProbeFailureField, After: raw}}
		}
		return tx.InsertProbeResult(f.t.Context(), p, ev)
	})
}

func (f *auditFixture) recordLandedMerge(item domain.ID, at time.Time) {
	f.t.Helper()
	runID := domain.ID("merge-" + string(item))
	f.insertRun(domain.Run{
		ID: runID, DossierID: &item, Role: domain.RunMerge, Runtime: "fake", NodeID: "node-1",
		LeaseEpoch: 1, IntentRev: 1, QueuedAt: at, EndedAt: &at, Outcome: ptr(domain.RunSucceeded),
	})
	se := domain.SideEffect{
		OpID:        domain.SideEffectOpID(item, 1, domain.ActionMerge, "refs/heads/main"),
		DossierID:   item,
		RunID:       runID,
		LeaseEpoch:  1,
		IntentRev:   1,
		Action:      domain.ActionMerge,
		Target:      "refs/heads/main",
		State:       domain.SideEffectCommitted,
		RequestedAt: at,
		UpdatedAt:   at,
	}
	ev := f.ev(domain.EventSideEffectCommitted, domain.EntitySideEffect, domain.ID(se.OpID), &item, at)
	f.update(func(tx store.Tx) error { return tx.InsertSideEffect(f.t.Context(), se, ev) })
}

func TestBaseBrokenRepeatedTestFailure(t *testing.T) {
	f := newAuditFixture(t)
	const spec = "go test ./..."
	for _, id := range []domain.ID{"d-1", "d-2", "d-3", "d-4", "d-fix"} {
		f.insertRequiredCheckDossier(id, "alice", "repo-1", "tests", spec)
	}

	const aliceFail = "Commit: aaaa\nTestAlice (example.invalid/broken)\n    alice_test.go:12: got 1, want 2"
	const bobFail = "TestBob (example.invalid/broken)\n    bob_test.go:5: boom"

	t0 := baseTime.Add(time.Hour)

	// One item failing three times: no alert.
	f.recordProbe("d-1", "tests", domain.VerificationFail, bobFail, t0)
	f.recordProbe("d-1", "tests", domain.VerificationFail, bobFail, t0.Add(time.Minute))
	f.recordProbe("d-1", "tests", domain.VerificationFail, bobFail, t0.Add(2*time.Minute))
	if alerts := f.openBaseBroken(t0.Add(3 * time.Minute)); len(alerts) != 0 {
		t.Fatalf("one item failing three times opened alerts: %+v", alerts)
	}

	// Two different items failing the same test: no alert.
	firstAt := t0.Add(5 * time.Minute)
	f.recordProbe("d-1", "tests", domain.VerificationFail, aliceFail, firstAt)
	f.recordProbe("d-2", "tests", domain.VerificationFail, aliceFail, t0.Add(10*time.Minute))
	if alerts := f.openBaseBroken(t0.Add(11 * time.Minute)); len(alerts) != 0 {
		t.Fatalf("two items opened alerts: %+v", alerts)
	}

	// Third item fails TestAlice: one FYI base_broken alert opens naming the test, items,
	// first and latest failure, that one repair should settle it, and that it closes after the window.
	thirdAt := t0.Add(20 * time.Minute)
	f.recordProbe("d-3", "tests", domain.VerificationFail, aliceFail, thirdAt)
	alerts := f.openBaseBroken(t0.Add(21 * time.Minute))
	key := domain.BaseBrokenRootCauseKey("repo-1", "TestAlice (example.invalid/broken)")
	if len(alerts) != 1 {
		t.Fatalf("alerts = %+v, want exactly 1", alerts)
	}
	got, ok := alerts[key]
	if !ok {
		t.Fatalf("missing key %q in %+v", key, alerts)
	}
	if got.Kind != domain.AlertBaseBroken || got.Tier != domain.InboxFYI || got.Addressee != "alice" {
		t.Fatalf("alert = %+v, want kind=base_broken tier=FYI addressee=alice", got)
	}
	if !slices.Equal(got.DossierIDs, []domain.ID{"d-1", "d-2", "d-3"}) {
		t.Fatalf("DossierIDs = %v, want [d-1 d-2 d-3]", got.DossierIDs)
	}
	for _, want := range []string{
		"TestAlice (example.invalid/broken)",
		"d-1, d-2, d-3",
		firstAt.UTC().Format(time.RFC3339),
		thirdAt.UTC().Format(time.RFC3339),
		"one repair should settle it",
		audit.BaseBrokenWindow.String(),
	} {
		if !strings.Contains(got.Message, want) {
			t.Fatalf("message %q missing %q", got.Message, want)
		}
	}
	firstID := got.ID

	// Fourth item joins: same alert ID, updated membership and latest failure.
	fourthAt := t0.Add(25 * time.Minute)
	f.recordProbe("d-4", "tests", domain.VerificationFail, aliceFail, fourthAt)
	alerts = f.openBaseBroken(t0.Add(26 * time.Minute))
	if len(alerts) != 1 || alerts[key].ID != firstID {
		t.Fatalf("fourth item should join existing alert %s, got %+v", firstID, alerts)
	}
	if !slices.Equal(alerts[key].DossierIDs, []domain.ID{"d-1", "d-2", "d-3", "d-4"}) {
		t.Fatalf("DossierIDs after 4th item = %v", alerts[key].DossierIDs)
	}
	if !strings.Contains(alerts[key].Message, fourthAt.UTC().Format(time.RFC3339)) {
		t.Fatalf("message %q missing latest failure %s", alerts[key].Message, fourthAt.UTC().Format(time.RFC3339))
	}

	// A passing check and landed merge do NOT close the alert; only the window closes it.
	f.recordProbe("d-fix", "tests", domain.VerificationPass, "", t0.Add(30*time.Minute))
	f.recordLandedMerge("d-fix", t0.Add(31*time.Minute))
	if alerts = f.openBaseBroken(t0.Add(32 * time.Minute)); len(alerts) != 1 || alerts[key].ID != firstID {
		t.Fatalf("landed merge closed alert: %+v", alerts)
	}
}

func TestBaseBrokenExclusionsAndWindowLifecycle(t *testing.T) {
	t.Run("excludes multi-repo items, unnamed failures, non-Go names, timeouts, and kills", func(t *testing.T) {
		f := newAuditFixture(t)
		for _, id := range []domain.ID{"d-1", "d-2", "d-3"} {
			f.insertRequiredCheckDossier(id, "alice", "repo-1", "tests", "go test ./...")
		}
		for _, id := range []domain.ID{"m-1", "m-2", "m-3"} {
			f.insertDossier(domain.Dossier{
				ID: id, Owner: "alice", State: domain.DossierDelivered,
				RepoTargets: []domain.RepoTarget{{RepoID: "repo-1"}, {RepoID: "repo-2"}},
				Intent: domain.Intent{
					Rev:        1,
					SHA256:     domain.SHA256Hex([]byte("intent-" + string(id))),
					Goal:       "multi " + string(id),
					Acceptance: []domain.Check{{ID: "tests", Kind: domain.CheckProbe, Required: true, Spec: "go test ./..."}},
				},
			})
		}
		t0 := baseTime.Add(time.Hour)
		const pkgFail = "FAIL\texample.invalid/buildpkg [build failed]"
		const timeoutFail = "panic: test timed out after 10m0s (example.invalid/slow)\n\trunning tests:\n\t\tTestSlow (10m0s)"
		const killedFail = "signal: killed\nTestHeavy (example.invalid/heavy)\n    heavy_test.go:9: oom"
		const nonGoFail = "test_auth\n    auth_test.py:10: AssertionError"
		const multiFail = "TestMulti (example.invalid/shared)\n    shared_test.go:7: fail"

		for i, id := range []domain.ID{"d-1", "d-2", "d-3"} {
			at := t0.Add(time.Duration(i+1) * time.Minute)
			f.recordProbe(id, "tests", domain.VerificationFail, pkgFail, at)
			f.recordProbe(id, "tests", domain.VerificationFail, timeoutFail, at.Add(10*time.Second))
			f.recordProbe(id, "tests", domain.VerificationFail, killedFail, at.Add(20*time.Second))
			f.recordProbe(id, "tests", domain.VerificationFail, nonGoFail, at.Add(30*time.Second))
		}
		for i, id := range []domain.ID{"m-1", "m-2", "m-3"} {
			f.recordProbe(id, "tests", domain.VerificationFail, multiFail, t0.Add(time.Duration(i+1)*time.Minute))
		}
		if alerts := f.openBaseBroken(t0.Add(10 * time.Minute)); len(alerts) != 0 {
			t.Fatalf("excluded failures opened alerts: %+v", alerts)
		}
	})

	t.Run("stays open while latest failure is inside window although first is older, and closes afterwards", func(t *testing.T) {
		f := newAuditFixture(t)
		for _, id := range []domain.ID{"d-1", "d-2", "d-3"} {
			f.insertRequiredCheckDossier(id, "alice", "repo-1", "tests", "go test ./...")
		}
		const fail = "TestAging (example.invalid/pkg)\n    pkg_test.go:5: boom"
		t0 := baseTime.Add(time.Hour)
		f.recordProbe("d-1", "tests", domain.VerificationFail, fail, t0)
		f.recordProbe("d-2", "tests", domain.VerificationFail, fail, t0.Add(time.Hour))
		f.recordProbe("d-3", "tests", domain.VerificationFail, fail, t0.Add(2*time.Hour))

		key := domain.BaseBrokenRootCauseKey("repo-1", "TestAging (example.invalid/pkg)")
		opened := f.openBaseBroken(t0.Add(2*time.Hour + time.Minute))
		if len(opened) != 1 {
			t.Fatalf("opened = %+v, want 1", opened)
		}
		id := opened[key].ID

		// After d-1 ages out, d-2 and d-3 are still within BaseBrokenWindow: alert stays open
		// and preserves the original first failure time.
		mid := f.openBaseBroken(t0.Add(audit.BaseBrokenWindow + time.Minute))
		if len(mid) != 1 || mid[key].ID != id {
			t.Fatalf("after first failure aged out: got %+v, want alert %s to stay open", mid, id)
		}
		if !strings.Contains(mid[key].Message, t0.UTC().Format(time.RFC3339)) {
			t.Fatalf("message %q lost first failure time %s", mid[key].Message, t0.UTC().Format(time.RFC3339))
		}

		// Once d-3 also ages out (BaseBrokenWindow after latest failure), alert closes.
		if end := f.openBaseBroken(t0.Add(2*time.Hour + audit.BaseBrokenWindow)); len(end) != 0 {
			t.Fatalf("after latest failure aged out: got %+v, want none", end)
		}
	})

	t.Run("items of different owners share one alert that reaches every affected owner's inbox", func(t *testing.T) {
		f := newAuditFixture(t)
		f.insertRequiredCheckDossier("d-1", "alice", "repo-1", "tests", "go test ./...")
		f.insertRequiredCheckDossier("d-2", "bob", "repo-1", "tests", "go test ./...")
		f.insertRequiredCheckDossier("d-3", "carol", "repo-1", "tests", "go test ./...")
		f.insertRequiredCheckDossier("d-4", "dave", "repo-1", "tests", "go test ./...")
		const fail = "TestShared (example.invalid/pkg)\n    pkg_test.go:5: boom"
		t0 := baseTime.Add(time.Hour)
		f.recordProbe("d-1", "tests", domain.VerificationFail, fail, t0)
		f.recordProbe("d-2", "tests", domain.VerificationFail, fail, t0.Add(time.Minute))
		f.recordProbe("d-3", "tests", domain.VerificationFail, fail, t0.Add(2*time.Minute))

		key := domain.BaseBrokenRootCauseKey("repo-1", "TestShared (example.invalid/pkg)")
		assertInbox := func(at time.Time, wantAlertID domain.ID, wantOwners, wantItems []domain.ID) {
			t.Helper()
			var groups []domain.InboxGroup
			f.update(func(tx store.Tx) (err error) {
				groups, err = inbox.New(nil).Aggregate(t.Context(), tx, at)
				return err
			})
			gotOwners := make([]domain.ID, 0, len(wantOwners))
			for _, g := range groups {
				if g.RootCauseKey != key {
					continue
				}
				if g.Tier != domain.InboxFYI || len(g.Alerts) != 1 || g.Alerts[0].ID != wantAlertID ||
					!slices.Equal(g.DossierIDs, wantItems) {
					t.Fatalf("inbox group for %s = %+v, want alert %s with items %v", g.Addressee, g, wantAlertID, wantItems)
				}
				gotOwners = append(gotOwners, g.Addressee)
			}
			if !slices.Equal(gotOwners, wantOwners) {
				t.Fatalf("inbox owners = %v, want %v", gotOwners, wantOwners)
			}
		}

		first := f.openBaseBroken(t0.Add(3 * time.Minute))
		if len(first) != 1 {
			t.Fatalf("multi-owner alerts = %+v, want 1 shared alert", first)
		}
		a1 := first[key]
		if a1.ID == "" || a1.Tier != domain.InboxFYI ||
			!slices.Equal(a1.DossierIDs, []domain.ID{"d-1", "d-2", "d-3"}) ||
			!strings.Contains(a1.Message, "d-1, d-2, d-3") {
			t.Fatalf("shared alert = %+v", a1)
		}
		assertInbox(t0.Add(3*time.Minute), a1.ID, []domain.ID{"alice", "bob", "carol"}, []domain.ID{"d-1", "d-2", "d-3"})

		// Fourth owner joins: same single ledger alert keeps its ID with all four items,
		// and all four affected owners receive it in their inboxes.
		f.recordProbe("d-4", "tests", domain.VerificationFail, fail, t0.Add(4*time.Minute))
		second := f.openBaseBroken(t0.Add(5 * time.Minute))
		if len(second) != 1 || second[key].ID != a1.ID {
			t.Fatalf("fourth owner opened separate alert: got %+v, want %s", second, a1.ID)
		}
		if !slices.Equal(second[key].DossierIDs, []domain.ID{"d-1", "d-2", "d-3", "d-4"}) ||
			!strings.Contains(second[key].Message, "d-1, d-2, d-3, d-4") {
			t.Fatalf("updated shared alert = %+v", second[key])
		}
		assertInbox(t0.Add(5*time.Minute), a1.ID, []domain.ID{"alice", "bob", "carol", "dave"}, []domain.ID{"d-1", "d-2", "d-3", "d-4"})
	})

	t.Run("example output and indented assertion deadline are counted as test failures, not timeouts or extra tests", func(t *testing.T) {
		f := newAuditFixture(t)
		for _, id := range []domain.ID{"d-1", "d-2", "d-3"} {
			f.insertRequiredCheckDossier(id, "alice", "repo-1", "tests", "go test ./...")
		}
		const rpcFail = "TestRPC (example.invalid/rpc)\n    rpc_test.go:42: call failed: context deadline exceeded"
		const exFail = "ExampleGreet (example.invalid/greet)\ngot:\ncontext deadline exceeded\nwrong\nwant:\nright"
		t0 := baseTime.Add(time.Hour)
		for i, id := range []domain.ID{"d-1", "d-2", "d-3"} {
			at := t0.Add(time.Duration(i+1) * time.Minute)
			f.recordProbe(id, "tests", domain.VerificationFail, rpcFail, at)
			f.recordProbe(id, "tests", domain.VerificationFail, exFail, at.Add(10*time.Second))
		}
		alerts := f.openBaseBroken(t0.Add(10 * time.Minute))
		if len(alerts) != 2 {
			t.Fatalf("alerts = %+v, want exactly 2 (TestRPC and ExampleGreet)", alerts)
		}
		if alerts[domain.BaseBrokenRootCauseKey("repo-1", "TestRPC (example.invalid/rpc)")].ID == "" {
			t.Fatalf("missing TestRPC alert in %+v", alerts)
		}
		if alerts[domain.BaseBrokenRootCauseKey("repo-1", "ExampleGreet (example.invalid/greet)")].ID == "" {
			t.Fatalf("missing ExampleGreet alert in %+v", alerts)
		}
	})
}
