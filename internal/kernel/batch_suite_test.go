package kernel

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func TestBatchSuiteDue(t *testing.T) {
	policy := BatchSuitePolicy{MergeThreshold: 5, IdleWindow: 15 * time.Minute}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		merges int
		after  time.Duration
		want   bool
	}{
		{"no merges pending", 0, time.Hour, false},
		{"below threshold and within window", 2, time.Minute, false},
		{"merge threshold reached", 5, time.Minute, true},
		{"idle window elapsed with one merge pending", 1, 15 * time.Minute, true},
		{"idle window not yet elapsed", 1, 14 * time.Minute, false},
	} {
		if got := BatchSuiteDue(slices.Repeat([]time.Time{base}, tc.merges), base.Add(tc.after), policy); got != tc.want {
			t.Errorf("%s: due = %v, want %v", tc.name, got, tc.want)
		}
	}
}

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
		landings  []landing
		prior     *domain.RunOutcome // of a run queued after the merges; "" while it is open
		want      []domain.RepoBranch
	}{
		{name: "no verifier scripts", noScripts: true, landings: []landing{{one, "refs/heads/main", 5}}},
		{name: "one repository", landings: []landing{{one, "refs/heads/main", 4}, {one, "refs/heads/main" + delivery, 1}}, want: []domain.RepoBranch{main1}},
		{name: "merges of two repositories do not add up", landings: []landing{{both, "repo-1:refs/heads/main", 3}, {both, "repo-2:refs/heads/main", 3}}},
		{name: "nor do those of two branches", landings: []landing{{one, "refs/heads/main", 3}, {one, "refs/heads/release", 3}}},
		{name: "every branch with enough", landings: []landing{{both, "repo-2:refs/heads/main", 5}, {one, "refs/heads/main", 5}, {one, "refs/heads/release", 5}},
			want: []domain.RepoBranch{main1, release, main2}},
		{name: "an external change counts for its branch", landings: []landing{{one, "example.invalid/alice#release", 5}}, want: []domain.RepoBranch{release}},
		{name: "a run is open", landings: []landing{{one, "refs/heads/main", 5}}, prior: new(domain.RunOutcome(""))},
		{name: "tested already", landings: []landing{{one, "refs/heads/main", 5}}, prior: new(domain.RunSucceeded)},
		{name: "the run lost its lease", landings: []landing{{one, "refs/heads/main", 5}}, prior: new(domain.RunLeaseLost), want: []domain.RepoBranch{main1}},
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
	lease := ff.leasePreMergeVerifier()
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
