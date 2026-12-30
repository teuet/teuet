package kernel

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// TestSweepBatchSuiteCountsEachBranch lands merges by their recorded target and checks which
// branches get a run.
func TestSweepBatchSuiteCountsEachBranch(t *testing.T) {
	main1, main2 := domain.RepoBranch{RepoID: "repo-1", Branch: "refs/heads/main"}, domain.RepoBranch{RepoID: "repo-2", Branch: "refs/heads/main"}
	release := domain.RepoBranch{RepoID: "repo-1", Branch: "refs/heads/release"}
	one := []domain.RepoTarget{{RepoID: "repo-1"}}
	both := []domain.RepoTarget{{RepoID: "repo-1"}, {RepoID: "repo-2"}}
	delivery := "@" + string(domain.SHA256Hex([]byte("delivery")))
	type landing struct {
		targets []domain.RepoTarget
		target  string
		times   int
	}
	for _, tc := range []struct {
		name      string
		noScripts bool
		replay    bool
		landings  []landing
		prior     *domain.RunOutcome // of a run queued after the merges; "" while it is open
		want      []domain.RepoBranch
	}{
		{name: "no verifier scripts", noScripts: true, landings: []landing{{one, "refs/heads/main", 10}}},
		{name: "Go replay without verifier scripts", noScripts: true, replay: true, landings: []landing{{one, "refs/heads/main", 1}}, want: []domain.RepoBranch{main1}},
		{name: "one repository", landings: []landing{{one, "refs/heads/main" + delivery, 1}}, want: []domain.RepoBranch{main1}},
		{name: "every branch with a landing", landings: []landing{{both, "repo-2:refs/heads/main", 1}, {one, "refs/heads/main", 10}, {one, "refs/heads/release", 1}},
			want: []domain.RepoBranch{main1, release, main2}},
		{name: "an external change counts for its branch", landings: []landing{{one, "example.invalid/alice#release", 1}}, want: []domain.RepoBranch{release}},
		{name: "a run is open", landings: []landing{{one, "refs/heads/main", 10}}, prior: new(domain.RunOutcome(""))},
		{name: "tested already", landings: []landing{{one, "refs/heads/main", 10}}, prior: new(domain.RunSucceeded)},
		{name: "the run lost its lease", landings: []landing{{one, "refs/heads/main", 10}}, prior: new(domain.RunLeaseLost), want: []domain.RepoBranch{main1}},
		{name: "the run was cancelled", landings: []landing{{one, "refs/heads/main", 1}}, prior: new(domain.RunCancelled), want: []domain.RepoBranch{main1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ff := newFleetFixture(t)
			var queued []domain.RepoBranch
			ff.dispatch.enqueueFn = func(_ context.Context, _ store.Tx, req dispatch.EnqueueRequest) (dispatch.EnqueueResult, error) {
				if branch := (domain.Run{Role: req.Role, TriggerKind: req.TriggerKind}).Classified().BatchSuite(); branch.RepoID != "" {
					queued = append(queued, branch)
				}
				return dispatch.EnqueueResult{}, nil
			}
			if !tc.noScripts {
				pack := domain.PolicyPackPayload{VerifierScripts: []domain.VerifierScript{{ID: "full-suite", Name: "full suite", Spec: "go test ./..."}}}
				ff.db.tx.genomes[domain.TrackPolicyPack] = domain.GenomeVersion{
					Track: domain.TrackPolicyPack, Version: 2, Label: "phase1-v2", PayloadJSON: string(unwrap(json.Marshal(pack))(t)),
				}
			}
			for i, l := range tc.landings {
				d := unwrap(ff.svc.CreateDossier(t.Context(), owner, ff.draft()))(t)
				d.State, d.RepoTargets, d.ConfirmBasis = domain.DossierConfirmed, l.targets, new(domain.ConfirmHuman)
				put(&ff.db.tx.dossiers, d.ID, d)
				for n := range l.times {
					id := domain.SHA256Hex(fmt.Appendf(nil, "%d-%d", i, n))
					put(&ff.db.tx.sideEffects, id, domain.SideEffect{OpID: id, DossierID: d.ID, Action: domain.ActionMerge,
						Target: l.target, State: domain.SideEffectCommitted, UpdatedAt: ff.clock.at})
					if tc.replay {
						base := unwrap(json.Marshal(string(domain.SHA256Hex([]byte("base")))))(t)
						check(t, ff.db.tx.AppendEvent(t.Context(), domain.AuditRow{
							Kind: domain.EventSideEffectCommitted, EntityKind: domain.EntitySideEffect, EntityID: domain.ID(id),
							Detail: domain.EventDetail{Changes: []domain.FieldChange{{Field: batchGoLandingField, After: base}}},
						}))
					}
				}
			}
			ff.db.tx.repositories = []domain.Repository{{ID: "repo-1", Targets: []domain.PublicationTarget{
				{Branch: "refs/heads/main"}, {Branch: "refs/heads/release", PublishTo: "publisher=example.invalid/alice#release"},
			}}, {ID: "repo-2"}}
			ff.clock.at = ff.clock.at.Add(time.Minute)
			if tc.prior != nil {
				run := domain.Run{ID: "prior", Role: domain.RunVerifier, TriggerKind: domain.BatchSuiteKind(main1), QueuedAt: ff.clock.at}
				if *tc.prior != "" {
					run.Outcome, run.EndedAt = tc.prior, &ff.clock.at
				}
				put(&ff.db.tx.runs, run.ID, run)
			}
			check(t, ff.svc.Sweep(t.Context()))
			if !slices.Equal(queued, tc.want) {
				t.Fatalf("queued %v, want %v", queued, tc.want)
			}
		})
	}
}

func TestSweepBatchSuiteAfterCompletedRun(t *testing.T) {
	for _, tc := range []struct {
		name    string
		outcome domain.RunOutcome
		result  domain.VerificationResult
		pending int
		want    int // a day after the run was queued
	}{
		{"green, many merges", domain.RunSucceeded, domain.VerificationPass, 30, 1},
		{"green, only the tested merge", domain.RunSucceeded, domain.VerificationPass, 0, 0},
		{"red", domain.RunSucceeded, domain.VerificationFail, 1, 1},
		{"no result", domain.RunOutcomeUnknown, "", 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ff := newFleetFixture(t)
			branch := domain.RepoBranch{RepoID: "repo-1", Branch: "refs/heads/main"}
			ff.db.tx.repositories = []domain.Repository{{ID: branch.RepoID}}
			pack := domain.PolicyPackPayload{VerifierScripts: []domain.VerifierScript{{ID: "full-suite", Name: "full suite", Spec: "go test ./..."}}}
			ff.db.tx.genomes[domain.TrackPolicyPack] = domain.GenomeVersion{
				Track: domain.TrackPolicyPack, Version: 2, PayloadJSON: string(unwrap(json.Marshal(pack))(t)),
			}
			d := unwrap(ff.svc.CreateDossier(t.Context(), owner, ff.draft()))(t)
			d.State, d.ConfirmBasis = domain.DossierConfirmed, new(domain.ConfirmHuman)
			d.RepoTargets = []domain.RepoTarget{{RepoID: branch.RepoID}}
			put(&ff.db.tx.dossiers, d.ID, d)

			run := (domain.Run{ID: "prior", Role: domain.RunVerifier, TriggerKind: domain.BatchSuiteKind(branch),
				QueuedAt: ff.clock.at, LeasedAt: new(ff.clock.at)}).Classified()
			put(&ff.db.tx.runs, run.ID, run)
			receipt := RunReceipt{Outcome: tc.outcome}
			merges := tc.pending
			if tc.result != "" {
				merges++ // Include the landing at the tested head.
			}
			for i := range merges {
				ff.clock.at = ff.clock.at.Add(time.Minute)
				id := domain.SHA256Hex(fmt.Appendf(nil, "merge-%d", i))
				head := string(domain.SHA256Hex(fmt.Appendf(nil, "commit-%d", i)))
				put(&ff.db.tx.sideEffects, id, domain.SideEffect{OpID: id, DossierID: d.ID, Action: domain.ActionMerge,
					Target: branch.Branch, State: domain.SideEffectCommitted, ResultRef: head, UpdatedAt: ff.clock.at})
				if i == 0 && tc.result != "" {
					receipt.Probes = []ProbeEvidence{{CheckID: "full-suite", Result: tc.result, TestedCommit: head}}
				}
			}
			ff.clock.at = ff.clock.at.Add(time.Second)
			runCmd(t, ff, func(c command) error {
				_, err := c.completeIsolatedRun(run, receipt, receiptEvidence{})
				return err
			})
			var queued int
			ff.dispatch.enqueueFn = func(_ context.Context, _ store.Tx, req dispatch.EnqueueRequest) (dispatch.EnqueueResult, error) {
				if req.TriggerKind == domain.BatchSuiteKind(branch) {
					queued++
				}
				return dispatch.EnqueueResult{}, nil
			}
			for _, step := range []struct {
				after time.Duration
				want  int
			}{{24*time.Hour - time.Second, 0}, {24 * time.Hour, tc.want}} {
				ff.clock.at = run.QueuedAt.Add(step.after)
				check(t, ff.svc.Sweep(t.Context()))
				equal(t, fmt.Sprintf("full suites queued %s after the last", step.after), queued, step.want)
			}
		})
	}
}

func TestBatchSuiteRunsAfterNamedItemIsParked(t *testing.T) {
	ff := newFleetFixture(t)
	branch := domain.RepoBranch{RepoID: "repo-1", Branch: "refs/heads/main"}
	ff.db.tx.repositories = []domain.Repository{{ID: branch.RepoID}}
	const checkID = "full-suite"
	pack := domain.PolicyPackPayload{VerifierScripts: []domain.VerifierScript{{ID: checkID, Name: "full suite", Spec: "go test ./..."}}}
	ff.db.tx.genomes[domain.TrackPolicyPack] = domain.GenomeVersion{
		Track: domain.TrackPolicyPack, Version: 2, PayloadJSON: string(unwrap(json.Marshal(pack))(t)),
	}
	land := func(label string) (domain.Dossier, string) {
		t.Helper()
		ff.clock.at = ff.clock.at.Add(time.Second)
		d := unwrap(ff.svc.CreateDossier(t.Context(), owner, ff.draft()))(t)
		d.State, d.ConfirmBasis = domain.DossierConfirmed, new(domain.ConfirmHuman)
		d.RepoTargets = []domain.RepoTarget{{RepoID: branch.RepoID}}
		put(&ff.db.tx.dossiers, d.ID, d)
		id, commit := domain.SHA256Hex([]byte(label)), string(domain.SHA256Hex([]byte("commit "+label)))
		put(&ff.db.tx.sideEffects, id, domain.SideEffect{OpID: id, DossierID: d.ID, Action: domain.ActionMerge,
			IntentRev: d.Intent.Rev, Target: branch.Branch, State: domain.SideEffectCommitted, ResultRef: commit, UpdatedAt: ff.clock.at})
		check(t, ff.db.Update(t.Context(), func(tx store.Tx) error {
			return tx.AppendEvent(t.Context(), domain.AuditRow{EventID: domain.ID("landed " + label), Kind: domain.EventSideEffectCommitted,
				EntityKind: domain.EntitySideEffect, EntityID: domain.ID(id), DossierID: &d.ID, Actor: l0, At: ff.clock.at})
		}))
		return d, commit
	}
	var queued []domain.Run
	ff.dispatch.enqueueFn = func(ctx context.Context, tx store.Tx, req dispatch.EnqueueRequest) (dispatch.EnqueueResult, error) {
		run := (domain.Run{Role: req.Role, TriggerKind: req.TriggerKind, QueuedAt: req.Now}).Classified()
		if run.BatchSuite() == branch {
			run.ID = domain.ID(fmt.Sprintf("batch-%d", len(queued)))
			ev := domain.AuditRow{Kind: domain.EventRunQueued, EntityID: run.ID, EntityKind: domain.EntityRun, At: run.QueuedAt}
			if err := tx.InsertRun(ctx, run, ev); err != nil {
				return dispatch.EnqueueResult{}, err
			}
			queued = append(queued, run)
		}
		return dispatch.EnqueueResult{}, nil
	}
	report := func(run domain.Run, head string, result domain.VerificationResult, trace *BatchFailure) string {
		t.Helper()
		ff.clock.at = ff.clock.at.Add(time.Second)
		run.LeasedAt = new(run.QueuedAt)
		var output strings.Builder
		if trace != nil && (trace.Culprit != "" || trace.Reason == BatchFlaky) {
			for i := 1; i <= 6; i++ {
				fmt.Fprintf(&output, "--- FAIL: TestRed%d (0.01s)\n", i)
			}
		}
		framed, hash := cas.Envelope(domain.ArtifactAcceptanceReceipt, 1, []byte(output.String()))
		ff.svc.(*service).cfg.CAS = teamCAS{body: framed}
		req := RunReceipt{Outcome: domain.RunSucceeded, Probes: []ProbeEvidence{{
			CheckID: checkID, Result: result, TestedCommit: head, EvidenceSHA256: hash, BatchFailure: trace,
		}}}
		var notice string
		runCmd(t, ff, func(c command) error {
			evidence := receiptEvidence{artifacts: map[domain.Hash]domain.Artifact{
				hash: {SHA256: hash, Type: domain.ArtifactAcceptanceReceipt, SchemaVer: 1, Size: int64(len(framed))},
			}}
			var err error
			notice, err = c.batchSuiteResult(run, req, &evidence)
			if err != nil {
				return err
			}
			_, err = c.completeIsolatedRun(run, req, evidence)
			return err
		})
		return notice
	}
	sweep := func(want int) {
		t.Helper()
		check(t, ff.svc.Sweep(t.Context()))
		equal(t, "queued batches", len(queued), want)
	}
	_, green := land("green")
	ff.clock.at = ff.clock.at.Add(24 * time.Hour)
	sweep(1)
	wavering := report(queued[0], green, domain.VerificationPass, &BatchFailure{Reason: BatchFlaky})
	if !strings.Contains(wavering, "wavering checks passed on retry: full-suite (TestRed1, TestRed2, TestRed3, TestRed4, TestRed5 (+1))") {
		t.Errorf("wavering batch notice = %q, want five test names and a count", wavering)
	}
	d, red := land("red")
	bobs := unwrap(ff.svc.CreateDossier(t.Context(), bobMember, domain.DossierDraft{KRID: ff.kr.ID, Owner: bobMember.ID,
		RepoTargets: d.RepoTargets, DependsOn: []domain.ID{d.ID}, Intent: domain.IntentDraft{Goal: "Build on the red merge"}}))(t)
	ff.clock.at = ff.clock.at.Add(24 * time.Hour)
	sweep(2)
	hash := domain.SHA256Hex([]byte("log"))
	notice := report(queued[1], red, domain.VerificationFail, &BatchFailure{Culprit: red, Tests: []string{"example.invalid/batch TestRed1", "example.invalid/batch TestRed2", "example.invalid/batch TestRed3",
		"example.invalid/batch TestRed4", "example.invalid/batch TestRed5", "example.invalid/batch TestRed6"}, Trials: []BatchTrial{
		{Commit: red, Result: domain.VerificationFail, Evidence: hash},
		{Commit: green, Result: domain.VerificationPass, Evidence: hash},
		{Commit: green, Result: domain.VerificationPass, Evidence: hash},
	}})
	if !strings.Contains(notice, "TestRed5 (+1)") {
		t.Errorf("red batch notice = %q, want five test names and a count", notice)
	}
	view := unwrap(ff.svc.DossierView(t.Context(), d.ID))(t)
	if !slices.ContainsFunc(view.Actions, func(a domain.ItemAction) bool {
		return strings.Contains(a.Reason, "TestRed5 (+1)")
	}) {
		t.Errorf("item actions = %+v, want the batch finding with its test names", view.Actions)
	}
	d = unwrap(ff.db.tx.Dossier(t.Context(), d.ID))(t)
	equal(t, "named item reopens", d.State, domain.DossierRunning)
	if !slices.ContainsFunc(unwrap(ff.db.tx.Alerts(t.Context(), nil))(t), func(a domain.Alert) bool {
		return a.Kind == domain.AlertUpstreamChanged && a.Addressee == bobMember.ID && slices.Equal(a.DossierIDs, []domain.ID{bobs.ID}) &&
			strings.Contains(a.Message, string(d.ID)+"): reopened")
	}) {
		t.Error("the owner of the dependent item does not hear that the suite reopened the one below")
	}
	if note := ff.landedFailuresFor(t, bobs.ID, branch.Branch); !strings.Contains(note, "commit "+red[:12]) || !strings.Contains(note, "full-suite (TestRed1") {
		t.Errorf("a writer on the branch gets %q, want the red commit and its check", note)
	}
	ff.steer(d, domain.SteerPark, domain.SteerPayload{Park: &domain.ParkReason{Text: "Repair handled elsewhere"}})
	var head string
	for i := range 5 {
		_, head = land(fmt.Sprintf("later-%d", i))
	}
	sweep(2) // neither the red result nor the merges bring the next suite forward
	ff.clock.at = ff.clock.at.Add(24 * time.Hour)
	sweep(3)
	sweep(3)
	known := &BatchFailure{Reason: BatchKnown, Trials: []BatchTrial{{Commit: head, Result: domain.VerificationFail, Evidence: hash}}}
	equal(t, "repeat notice", report(queued[2], head, domain.VerificationFail, known), "")
	findings := unwrap(ff.svc.Audit(t.Context(), store.AuditFilter{Kinds: []domain.EventKind{domain.EventBatchCulprit}}))(t)
	equal(t, "only the original finding", len(findings), 1)
	if !strings.Contains(findings[0].Detail.ReasonCode, "TestRed5 (+1)") {
		t.Errorf("batch finding = %q, want five test names and a count", findings[0].Detail.ReasonCode)
	}

	// The landed repair repeats only the failed tests and clears them without a full suite.
	ff.clock.at = ff.clock.at.Add(time.Second)
	repaired := string(domain.SHA256Hex([]byte("commit repair")))
	op := domain.SHA256Hex([]byte("repair"))
	put(&ff.db.tx.sideEffects, op, domain.SideEffect{OpID: op, DossierID: d.ID, Action: domain.ActionMerge,
		IntentRev: d.Intent.Rev, Target: branch.Branch, State: domain.SideEffectCommitted, ResultRef: repaired, UpdatedAt: ff.clock.at})
	sweep(4)
	equal(t, "repair run", queued[3].TriggerKind, domain.RepairBatchSuiteKind(branch))
	runCmd(t, ff, func(c command) error {
		brief := unwrap(c.addBatchBaseline(queued[3], `{"checks":[{"id":"full-suite"},{"id":"other"}]}`))(t)
		var got struct{ Checks []domain.Check }
		check(t, json.Unmarshal([]byte(brief), &got))
		if len(got.Checks) != 1 || got.Checks[0].ID != checkID ||
			!strings.Contains(got.Checks[0].Spec, "(TestRed1|TestRed2|TestRed3|TestRed4|TestRed5|TestRed6)") {
			t.Fatalf("repair checks = %+v, want only the failed tests", got.Checks)
		}
		return nil
	})
	report(queued[3], repaired, domain.VerificationPass, nil)
	runCmd(t, ff, func(c command) error {
		_, base, known, _, err := c.batchHistory(branch, false)
		equal(t, "known failures after the repair", len(known), 0)
		equal(t, "last green full suite", base, green)
		return err
	})
	sweep(4)

	_, fixed := land("fixed elsewhere")
	ff.clock.at = ff.clock.at.Add(24 * time.Hour)
	sweep(5)
	report(queued[4], fixed, domain.VerificationPass, nil)
	alerts := unwrap(ff.db.tx.Alerts(t.Context(), nil))(t)
	if !slices.ContainsFunc(alerts, func(a domain.Alert) bool {
		return a.Addressee == d.Owner && slices.Equal(a.DossierIDs, []domain.ID{d.ID}) && strings.Contains(a.Message, fixed)
	}) {
		t.Fatal("the owner's linked green notice is missing")
	}
	stillParked := unwrap(ff.db.tx.Dossier(t.Context(), d.ID))(t)
	equal(t, "item stays parked", stillParked.State, domain.DossierParked)
	equal(t, "same repair revision", stillParked.Intent.Rev, d.Intent.Rev)
	runCmd(t, ff, func(c command) error {
		brief, err := c.addBatchBaseline(queued[4], "{}")
		if strings.Contains(brief, "batch_known_tests") || !strings.Contains(brief, fixed) {
			t.Fatalf("brief after green = %s", brief)
		}
		return err
	})
}

func TestPackagesBrokenOnBaseOfSeveralRepositories(t *testing.T) {
	run := domain.Run{ID: "verifier", Role: domain.RunVerifier, LeaseEpoch: 1}
	many := make([]string, domain.MaxPackagesBrokenOnBase)
	if _, err := validateReceipt(run, RunReceipt{RunID: run.ID, LeaseEpoch: 1, Outcome: domain.RunSucceeded,
		RepoPackagesBrokenOnBase: map[domain.ID][]string{"repo-1": many, "repo-2": {"one"}}}); err == nil {
		t.Fatal("a receipt with more than 20 packages together was accepted")
	}
	ff, d, commit := preMergeFixture(t, domain.RepoTarget{RepoID: "repo-1"})
	d.RepoTargets = append(d.RepoTargets, domain.RepoTarget{RepoID: "repo-2"})
	put(&ff.db.tx.dossiers, d.ID, d)
	lease := pullRole(t, ff, domain.RunVerifier)
	r := preMergeProbeReceipt(lease, commit, artifact(domain.ArtifactLog, "probe-pass"), domain.VerificationPass)
	r.PackagesBrokenOnBase = []string{"example.invalid/unknown"}
	r.RepoPackagesBrokenOnBase = map[domain.ID][]string{"repo-3": {"example.invalid/bob"}}
	if _, err := ff.svc.RecordReceipt(t.Context(), ff.nodeAct, r); err == nil {
		t.Fatal("a repository the item does not change was accepted")
	}
	r.RepoPackagesBrokenOnBase = map[domain.ID][]string{"repo-2": {"example.invalid/bob"}}
	unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, r))(t)
	got := map[string]string{}
	for _, row := range unwrap(ff.svc.Audit(t.Context(), store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventRunCompleted}}))(t) {
		for _, ch := range row.Detail.Changes {
			if ch.Field == domain.PackagesBrokenOnBaseField || ch.Field == domain.RepoPackagesBrokenOnBaseField {
				got[ch.Field] = string(ch.After)
			}
		}
	}
	if want := map[string]string{domain.RepoPackagesBrokenOnBaseField: `{"repo-2":["example.invalid/bob"]}`}; !maps.Equal(got, want) {
		t.Fatalf("recorded %v, want %v", got, want)
	}
}

func TestSweepBatchSuiteSkipsHistoryBeforeFullBatchWithoutShortRun(t *testing.T) {
	ff := newFleetFixture(t)
	branch := domain.RepoBranch{RepoID: "repo-1", Branch: "refs/heads/main"}
	ff.db.tx.repositories = []domain.Repository{{ID: branch.RepoID}}
	pack := domain.PolicyPackPayload{VerifierScripts: []domain.VerifierScript{{ID: "full-suite", Name: "full suite", Spec: "pytest"}}}
	ff.db.tx.genomes[domain.TrackPolicyPack] = domain.GenomeVersion{
		Track: domain.TrackPolicyPack, Version: 2, Label: "phase1-v2", PayloadJSON: string(unwrap(json.Marshal(pack))(t)),
	}
	d := unwrap(ff.svc.CreateDossier(t.Context(), owner, ff.draft()))(t)
	d.State, d.ConfirmBasis = domain.DossierConfirmed, new(domain.ConfirmHuman)
	d.RepoTargets = []domain.RepoTarget{{RepoID: branch.RepoID}}
	put(&ff.db.tx.dossiers, d.ID, d)
	for i := range 10 {
		ff.clock.at = ff.clock.at.Add(time.Second)
		id := domain.SHA256Hex(fmt.Appendf(nil, "old-merge-%d", i))
		put(&ff.db.tx.sideEffects, id, domain.SideEffect{
			OpID: id, DossierID: d.ID, Action: domain.ActionMerge, Target: branch.Branch,
			State: domain.SideEffectCommitted, RequestedAt: ff.clock.at.Add(-time.Second), UpdatedAt: ff.clock.at,
		})
	}
	ff.clock.at = ff.clock.at.Add(time.Minute)
	done := domain.RunSucceeded
	ended := ff.clock.at
	put(&ff.db.tx.runs, "full-1", domain.Run{
		ID: "full-1", Role: domain.RunVerifier, TriggerKind: domain.BatchSuiteKind(branch),
		QueuedAt: ff.clock.at, EndedAt: &ended, Outcome: &done,
	})
	ff.clock.at = ff.clock.at.Add(time.Minute)

	var filters []store.AuditFilter
	s := ff.svc.(*service)
	s.db = &auditFilterRecorder{Store: ff.db, filters: &filters}
	check(t, ff.svc.Sweep(t.Context()))
	for _, f := range filters {
		if slices.Equal(f.Kinds, []domain.EventKind{domain.EventSideEffectCommitted}) {
			t.Fatalf("sweep read %d historical merge commits before the completed full batch run", len(f.EntityIDs))
		}
	}
}
