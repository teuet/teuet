package kernel

import (
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

// TestGoalSteerCanChangeRepoTargetsAndChecksInPlace verifies that a goal_acceptance steer can
// replace a live dossier's repository targets (paths_hint) and acceptance checks in the same
// item, as a new intent revision, instead of requiring a cancel-and-refile "retry" dossier.
// The dossier's handle and attempt history must survive the correction untouched (SPEC §2.7).
func TestGoalSteerCanChangeRepoTargetsAndChecksInPlace(t *testing.T) {
	f := newFixture(t)
	f.db.tx.repositories = []domain.Repository{{ID: "repo-a"}, {ID: "repo-b"}}
	draft := domain.DossierDraft{
		KRID: f.kr.ID, Owner: owner.ID,
		Intent: domain.IntentDraft{Goal: "Fix the write amplification", Acceptance: []domain.Check{
			{ID: "c1", Kind: domain.CheckHuman, Spec: "original check", Required: true},
		}},
		RepoTargets: []domain.RepoTarget{{RepoID: "repo-a", PathsHint: []string{"a/old.go"}}},
	}
	d := unwrap(f.svc.CreateDossier(f.t.Context(), owner, draft))(t)

	// Seed attempt history the way prior worker attempts would have left it: a correction in
	// place must not lose it.
	seeded := f.db.tx.dossiers[d.ID]
	seeded.Attempts = []domain.Attempt{{AttemptNo: 1, IntentRev: d.Intent.Rev, Approach: "first try"}}
	f.db.tx.dossiers[d.ID] = seeded
	d = f.dossier(d.ID)

	wantHandle := d.Handle.Handle
	wantAttempts := d.Attempts

	newChecks := []domain.Check{{ID: "c2", Kind: domain.CheckHuman, Spec: "revised check", Required: true}}
	newTargets := []domain.RepoTarget{{RepoID: "repo-b", PathsHint: []string{"b/new.go"}}}
	result := f.steer(d, domain.SteerGoalAcceptance, domain.SteerPayload{
		Intent:      &domain.IntentDraft{Goal: d.Intent.Goal, Acceptance: newChecks},
		RepoTargets: &newTargets,
	})
	equal(t, "outcome", result.Outcome, steer.Applied)

	after := f.dossier(d.ID)
	equal(t, "intent_rev advances", after.Intent.Rev, d.Intent.Rev+1)
	if !slices.Equal(after.Intent.Acceptance, newChecks) {
		t.Fatalf("acceptance checks = %+v, want %+v", after.Intent.Acceptance, newChecks)
	}
	if !domain.EqualRepoTargets(after.RepoTargets, newTargets) {
		t.Fatalf("repo targets = %+v, want %+v", after.RepoTargets, newTargets)
	}
	equal(t, "handle unchanged", after.Handle.Handle, wantHandle)
	if !reflect.DeepEqual(after.Attempts, wantAttempts) {
		t.Fatalf("attempts = %+v, want %+v (attempt history must be kept)", after.Attempts, wantAttempts)
	}
}

func TestGoalSteerChangesMinModelTier(t *testing.T) {
	ctx := t.Context()
	db := unwrap(store.OpenSQLite(ctx, ":memory:"))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	ids := &sequentialIDs{}
	svc := New(db, &manualClock{at: time.Unix(1, 0)}, ids, Config{}, steer.New(ids), nil)
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	objective := unwrap(svc.CreateObjective(ctx, alice, "Deliver a report", 1))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, alice, objective.ID, "Summarize results"))(t)
	for _, tc := range []struct {
		name string
		goal string
		tier *domain.ModelTier
		want *domain.ModelTier
		diff []domain.FieldChange
	}{
		{"set", "Write a longer report", ptr(domain.TierLow), ptr(domain.TierLow), []domain.FieldChange{
			{Field: "min_model_tier", Before: []byte(`"high"`), After: []byte(`"low"`)},
		}},
		{"remove", "Write a summary", ptr(domain.SteerClearModelTier), nil, []domain.FieldChange{
			{Field: "min_model_tier", Before: []byte(`"high"`), After: []byte(`null`)},
		}},
		{"keep", "Write a summary", nil, ptr(domain.TierHigh), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := unwrap(svc.CreateDossier(ctx, alice, domain.DossierDraft{
				KRID: kr.ID, Owner: alice.ID, Intent: domain.IntentDraft{Goal: "Write a report"}, MinModelTier: ptr(domain.TierHigh),
			}))(t)
			result := unwrap(svc.ApplySteer(ctx, alice, steer.Request{
				DossierID: d.ID, Scope: domain.SteerGoalAcceptance, Kind: domain.SteerStateMutating, BaseRev: &d.Rev,
				Payload: domain.SteerPayload{Intent: &domain.IntentDraft{Goal: tc.goal}, MinModelTier: tc.tier},
			}))(t)
			equal(t, "outcome", result.Outcome, steer.Applied)
			after := unwrap(svc.Dossier(ctx, d.ID))(t)
			if !reflect.DeepEqual(after.MinModelTier, tc.want) {
				t.Fatalf("minimum model tier = %v, want %v", after.MinModelTier, tc.want)
			}
			equal(t, "intent revision", after.Intent.Rev, d.Intent.Rev+1)
			rows := unwrap(svc.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventIntentRevised}}))(t)
			equal(t, "intent revision events", len(rows), 1)
			var diff []domain.FieldChange
			for _, change := range rows[0].Detail.Changes {
				if change.Field == "min_model_tier" {
					diff = append(diff, change)
				}
			}
			if !reflect.DeepEqual(diff, tc.diff) {
				t.Fatalf("minimum model tier audit changes = %+v, want %+v", diff, tc.diff)
			}
		})
	}
}

func TestSteerChangesRequiredCapabilities(t *testing.T) {
	ctx := t.Context()
	db := unwrap(store.OpenSQLite(ctx, ":memory:"))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	ids := &sequentialIDs{}
	svc := New(db, &manualClock{at: time.Unix(1, 0)}, ids, Config{}, steer.New(ids), nil)
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	objective := unwrap(svc.CreateObjective(ctx, alice, "Deliver a report", 1))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, alice, objective.ID, "Summarize results"))(t)
	for _, tc := range []struct {
		name string
		goal string
		caps *[]string
		want []string
		diff []domain.FieldChange
	}{
		{"replace", "Write a longer report", ptr([]string{"bob-rt"}), []string{"bob-rt"}, []domain.FieldChange{
			{Field: "required_capabilities", Before: []byte(`["alice-rt","gpu"]`), After: []byte(`["bob-rt"]`)},
		}},
		{"clear", "Write a longer report", ptr([]string{}), nil, []domain.FieldChange{
			{Field: "required_capabilities", Before: []byte(`["alice-rt","gpu"]`), After: []byte(`null`)},
		}},
		{"keep", "Write a summary", nil, []string{"alice-rt", "gpu"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := unwrap(svc.CreateDossier(ctx, alice, domain.DossierDraft{
				KRID: kr.ID, Owner: alice.ID, Intent: domain.IntentDraft{Goal: "Write a report"},
				RequiredCapabilities: []string{"alice-rt", "gpu"},
			}))(t)
			result := unwrap(svc.ApplySteer(ctx, alice, steer.Request{
				DossierID: d.ID, Scope: domain.SteerGoalAcceptance, Kind: domain.SteerStateMutating, BaseRev: &d.Rev,
				Payload: domain.SteerPayload{Intent: &domain.IntentDraft{Goal: tc.goal}, RequiredCapabilities: tc.caps},
			}))(t)
			equal(t, "outcome", result.Outcome, steer.Applied)
			after := unwrap(svc.Dossier(ctx, d.ID))(t)
			if !reflect.DeepEqual(after.RequiredCapabilities, tc.want) {
				t.Fatalf("required capabilities = %v, want %v", after.RequiredCapabilities, tc.want)
			}
			equal(t, "intent revision", after.Intent.Rev, d.Intent.Rev+1)
			rows := unwrap(svc.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventIntentRevised}}))(t)
			equal(t, "intent revision events", len(rows), 1)
			var diff []domain.FieldChange
			for _, change := range rows[0].Detail.Changes {
				if change.Field == "required_capabilities" {
					diff = append(diff, change)
				}
			}
			if !reflect.DeepEqual(diff, tc.diff) {
				t.Fatalf("required capabilities audit changes = %+v, want %+v", diff, tc.diff)
			}
		})
	}
}

func TestGoalSteerClearsStaleApproach(t *testing.T) {
	f := newFixture(t)
	d := f.create()
	f.steer(d, domain.SteerApproach, domain.SteerPayload{Approach: ptr("Deliver unchanged")})
	d = f.dossier(d.ID)
	equal(t, "old approach", d.Approach, "Deliver unchanged")

	f.steer(d, domain.SteerGoalAcceptance, domain.SteerPayload{
		Intent: &domain.IntentDraft{Goal: "Amend the report"},
	})
	after := f.dossier(d.ID)
	equal(t, "intent revision", after.Intent.Rev, d.Intent.Rev+1)
	equal(t, "goal", after.Intent.Goal, "Amend the report")
	equal(t, "approach", after.Approach, "")

	f.steer(after, domain.SteerApproach, domain.SteerPayload{Approach: ptr("Revise the summary")})
	equal(t, "new approach", f.dossier(d.ID).Approach, "Revise the summary")
}

func TestCheckOnlySteerKeepsApproach(t *testing.T) {
	f := newFixture(t)
	d := f.create()
	approach := "Deliver unchanged"
	f.steer(d, domain.SteerApproach, domain.SteerPayload{Approach: &approach})
	d = f.dossier(d.ID)

	f.steer(d, domain.SteerGoalAcceptance, domain.SteerPayload{
		Intent: &domain.IntentDraft{Goal: d.Intent.Goal, Acceptance: []domain.Check{
			{ID: "c1", Kind: domain.CheckHuman, Spec: "Review the summary", Required: true},
		}},
	})
	after := f.dossier(d.ID)
	equal(t, "intent revision", after.Intent.Rev, d.Intent.Rev+1)
	equal(t, "approach", after.Approach, approach)
}

func TestGoalSteerReplacesDependencies(t *testing.T) {
	ctx := t.Context()
	db := unwrap(store.OpenSQLite(ctx, ":memory:"))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	ids := &sequentialIDs{}
	svc := New(db, &manualClock{at: time.Unix(1, 0)}, ids, Config{}, steer.New(ids), nil)
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	o := unwrap(svc.CreateObjective(ctx, alice, "Deliver a report", 1))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, alice, o.ID, "Summarize results"))(t)
	create := func(goal string, deps ...domain.ID) domain.Dossier {
		return unwrap(svc.CreateDossier(ctx, alice, domain.DossierDraft{
			KRID: kr.ID, Owner: bob.ID, Intent: domain.IntentDraft{Goal: goal}, DependsOn: deps,
		}))(t)
	}
	first := create("Gather results")
	second := create("Review results")
	for _, tc := range []struct {
		name string
		deps *[]domain.ID
		want []domain.ID
	}{
		{"replace", ptr([]domain.ID{second.ID, second.ID}), []domain.ID{second.ID}},
		{"clear", ptr([]domain.ID{}), []domain.ID{}},
		{"keep", nil, []domain.ID{first.ID}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := create("Write the report", first.ID)
			goal := d.Intent.Goal
			if tc.deps == nil {
				goal = "Write the summary"
			}
			result := unwrap(svc.ApplySteer(ctx, bob, steer.Request{
				DossierID: d.ID, Scope: domain.SteerGoalAcceptance, Kind: domain.SteerStateMutating, BaseRev: &d.Rev,
				Payload: domain.SteerPayload{Intent: &domain.IntentDraft{Goal: goal}, DependsOn: tc.deps},
			}))(t)
			equal(t, "outcome", result.Outcome, steer.Applied)
			after := unwrap(svc.Dossier(ctx, d.ID))(t)
			equal(t, "intent revision", after.Intent.Rev, d.Intent.Rev+1)
			if !slices.Equal(after.DependsOn, tc.want) {
				t.Fatalf("dependencies = %v, want %v", after.DependsOn, tc.want)
			}
			wait := domain.WaitDeps
			if len(tc.want) == 0 {
				wait = domain.WaitNone
			}
			equal(t, "wait", after.WaitingOn, wait)
		})
	}
	downstream := create("Publish results", first.ID)
	for _, id := range []domain.ID{first.ID, downstream.ID, "unknown"} {
		_, err := svc.ApplySteer(ctx, bob, steer.Request{
			DossierID: first.ID, Scope: domain.SteerGoalAcceptance, Kind: domain.SteerStateMutating, BaseRev: &first.Rev,
			Payload: domain.SteerPayload{Intent: &domain.IntentDraft{Goal: first.Intent.Goal}, DependsOn: ptr([]domain.ID{id})},
		})
		if !errors.Is(err, ErrInvalid) {
			t.Fatalf("dependency %s returned %v, want invalid", id, err)
		}
		equal(t, "revision after rejection", unwrap(svc.Dossier(ctx, first.ID))(t).Rev, first.Rev)
	}
}

func TestGoalSteerKeepsOmittedFields(t *testing.T) {
	f := newFixture(t)
	f.db.tx.repositories = []domain.Repository{{ID: "repo-a"}, {ID: "repo-b"}}
	c1 := domain.Check{ID: "c1", Kind: domain.CheckHuman, Spec: "review prose", Required: true}
	c2 := domain.Check{ID: "c2", Kind: domain.CheckHuman, Spec: "sign off", Required: true}
	reworded := c1
	reworded.Spec = "review tables"
	kept := domain.RepoTarget{RepoID: "repo-a", PathsHint: []string{"a.go"}, PreserveDirtyCheckout: true}
	for _, tc := range []struct {
		name           string
		payload        domain.SteerPayload
		want           func(*domain.Dossier)
		added, removed []domain.Check
		keepsIntent    bool
	}{
		{name: "goal", payload: domain.SteerPayload{Intent: &domain.IntentDraft{Goal: "Revise"}},
			want: func(d *domain.Dossier) { d.Intent.Goal, d.Intent.DesignFirst = "Revise", false }},
		{name: "title", payload: domain.SteerPayload{Intent: &domain.IntentDraft{Title: "Annual"}},
			want: func(d *domain.Dossier) { d.Intent.Title = "Annual" }, keepsIntent: true},
		{name: "tier", payload: domain.SteerPayload{MinModelTier: ptr(domain.TierLow)},
			want: func(d *domain.Dossier) { d.MinModelTier = ptr(domain.TierLow) }, keepsIntent: true},
		{name: "reworded check", payload: domain.SteerPayload{Intent: &domain.IntentDraft{Acceptance: []domain.Check{reworded, c2}}},
			want: func(d *domain.Dossier) {
				d.Intent.Acceptance, d.Intent.DesignFirst = []domain.Check{reworded, c2}, false
			},
			added: []domain.Check{reworded}, removed: []domain.Check{c1}},
		{name: "no checks", payload: domain.SteerPayload{Intent: &domain.IntentDraft{Acceptance: []domain.Check{}}},
			want:    func(d *domain.Dossier) { d.Intent.Acceptance, d.Intent.DesignFirst = []domain.Check{}, false },
			removed: []domain.Check{c1, c2}},
		{name: "another repository", payload: domain.SteerPayload{RepoTargets: &[]domain.RepoTarget{{RepoID: "repo-a"}, {RepoID: "repo-b"}}},
			want: func(d *domain.Dossier) {
				d.RepoTargets, d.Intent.DesignFirst = []domain.RepoTarget{kept, {RepoID: "repo-b", PathsHint: []string{}}}, false
			}},
		{name: "no paths", payload: domain.SteerPayload{RepoTargets: &[]domain.RepoTarget{{RepoID: "repo-a", PathsHint: []string{}}}},
			want: func(d *domain.Dossier) {
				d.RepoTargets, d.Intent.DesignFirst = []domain.RepoTarget{{RepoID: "repo-a", PathsHint: []string{}, PreserveDirtyCheckout: true}}, false
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := unwrap(f.svc.CreateDossier(t.Context(), owner, domain.DossierDraft{
				KRID: f.kr.ID, Owner: owner.ID, RepoTargets: []domain.RepoTarget{kept}, MinModelTier: ptr(domain.TierHigh),
				Intent: domain.IntentDraft{Goal: "Write", Title: "Report", Acceptance: []domain.Check{c1, c2}, DesignFirst: true},
			}))(t)
			result := f.steer(d, domain.SteerGoalAcceptance, tc.payload)
			equal(t, "outcome", result.Outcome, steer.Applied)
			var changes steer.CheckChanges
			if result.Checks != nil {
				changes = *result.Checks
			}
			if !slices.Equal(changes.Added, tc.added) || !slices.Equal(changes.Removed, tc.removed) || len(changes.Kept) != 0 {
				t.Fatalf("checks = %+v, want +%v -%v", changes, tc.added, tc.removed)
			}
			got, want := f.dossier(d.ID), d
			tc.want(&want)
			equal(t, "intent kept", got.Intent.Rev == d.Intent.Rev, tc.keepsIntent)
			if !reflect.DeepEqual(got.Intent.IntentDraft, want.Intent.IntentDraft) || !reflect.DeepEqual(got.RepoTargets, want.RepoTargets) ||
				!reflect.DeepEqual(got.MinModelTier, want.MinModelTier) {
				t.Fatalf("item = %+v, want %+v", got, want)
			}
		})
	}
}
