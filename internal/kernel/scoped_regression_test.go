package kernel

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func scopedReceipt(lease PullLeaseResult, commit domain.Artifact, evidence []domain.Artifact, probes ...ProbeEvidence) RunReceipt {
	return RunReceipt{
		RunID: lease.Run.ID, LeaseEpoch: lease.Run.LeaseEpoch, Outcome: domain.RunSucceeded,
		Artifacts: evidence, Probes: probes,
	}
}

func TestScopedRegressionSendsItemToRework(t *testing.T) {
	t.Run("failed scoped probe reworks although declared checks pass", func(t *testing.T) {
		ff, d, commit := preMergeFixture(t)
		lease := ff.leasePreMergeVerifier()
		ev := artifact(domain.ArtifactLog, "declared-pass")
		scoped := artifact(domain.ArtifactLog, "scoped-regression")
		unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, scopedReceipt(lease, commit, []domain.Artifact{ev, scoped},
			ProbeEvidence{DeliverySHA256: commit.SHA256, CheckID: "probe-1", EvidenceSHA256: ev.SHA256, Result: domain.VerificationPass},
			ProbeEvidence{DeliverySHA256: commit.SHA256, CheckID: domain.ScopedCheckID, EvidenceSHA256: scoped.SHA256, Result: domain.VerificationFail},
		)))(t)
		d = ff.dossier(d.ID)
		equal(t, "a scoped regression reworks the item", d.State, domain.DossierRunning)
	})
	t.Run("passing scoped probe records timing without changing acceptance", func(t *testing.T) {
		ff, d, commit := preMergeFixture(t)
		lease := ff.leasePreMergeVerifier()
		scoped := artifact(domain.ArtifactLog, "scoped-pass")
		dur := int64(750)
		unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, scopedReceipt(lease, commit, []domain.Artifact{scoped},
			ProbeEvidence{
				DeliverySHA256:   commit.SHA256,
				CheckID:          domain.ScopedCheckID,
				EvidenceSHA256:   scoped.SHA256,
				Result:           domain.VerificationPass,
				DurationMs:       &dur,
				PackageDurations: map[string]int64{"example.invalid/alice": 620},
			},
		)))(t)
		// Required probe-1 has not run yet, so a passing scoped probe must not confirm the item.
		equal(t, "passing scoped probe does not satisfy declared checks", ff.dossier(d.ID).State, domain.DossierDelivered)
		probes := unwrap(ff.db.tx.ProbeResults(t.Context(), d.ID))(t)
		equal(t, "scoped probe recorded", len(probes), 1)
		equal(t, "scoped check id", probes[0].CheckID, domain.ScopedCheckID)
		equal(t, "scoped duration", *probes[0].DurationMs, int64(750))
		equal(t, "scoped package duration", probes[0].PackageDurations["example.invalid/alice"], int64(620))
	})
	t.Run("undeclared check ids are rejected", func(t *testing.T) {
		for name, probe := range map[string]ProbeEvidence{
			"other id":            {CheckID: "bob-check", Result: domain.VerificationFail},
			"scoped inconclusive": {CheckID: domain.ScopedCheckID, Result: domain.VerificationInconclusive},
		} {
			ff, d, commit := preMergeFixture(t)
			lease := ff.leasePreMergeVerifier()
			ev := artifact(domain.ArtifactLog, "undeclared")
			probe.DeliverySHA256, probe.EvidenceSHA256 = commit.SHA256, ev.SHA256
			_, err := ff.svc.RecordReceipt(t.Context(), ff.nodeAct, scopedReceipt(lease, commit, []domain.Artifact{ev}, probe))
			if !errors.Is(err, ErrInvalid) {
				t.Fatalf("%s: err = %v, want ErrInvalid", name, err)
			}
			equal(t, name+": item unchanged", ff.dossier(d.ID).State, domain.DossierDelivered)
		}
	})
}

func TestBaseBrokenReportDoesNotAffectAcceptance(t *testing.T) {
	packages := []string{"example.invalid/alice/ui", "example.invalid/bob/db"}
	state := func(reported []string) (domain.DossierState, []domain.AuditRow) {
		ff, d, commit := preMergeFixture(t, domain.RepoTarget{RepoID: "repo-1"})
		lease := ff.leasePreMergeVerifier()
		r := preMergeProbeReceipt(lease, commit, artifact(domain.ArtifactLog, "probe-pass"), domain.VerificationPass)
		r.PackagesBrokenOnBase = reported
		unwrap(ff.svc.RecordReceipt(t.Context(), ff.nodeAct, r))(t)
		rows := unwrap(ff.svc.Audit(t.Context(), store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventRunCompleted}}))(t)
		return ff.dossier(d.ID).State, rows
	}
	plainState, plainRows := state(nil)
	gotState, rows := state(packages)
	equal(t, "the report leaves the item's state unchanged", gotState, plainState)
	recorded := func(rows []domain.AuditRow) (found []string) {
		for _, row := range rows {
			for _, c := range row.Detail.Changes {
				if c.Field == domain.PackagesBrokenOnBaseField {
					check(t, json.Unmarshal(c.After, &found))
				}
			}
		}
		return found
	}
	if got := recorded(rows); !slices.Equal(got, packages) {
		t.Fatalf("recorded packages = %v, want %v", got, packages)
	}
	if got := recorded(plainRows); got != nil {
		t.Fatalf("a receipt without a list recorded %v", got)
	}

	ff, _, commit := preMergeFixture(t)
	r := preMergeProbeReceipt(ff.leasePreMergeVerifier(), commit, artifact(domain.ArtifactLog, "probe-pass"), domain.VerificationPass)
	r.PackagesBrokenOnBase = make([]string, domain.MaxPackagesBrokenOnBase+1)
	if _, err := ff.svc.RecordReceipt(t.Context(), ff.nodeAct, r); !errors.Is(err, ErrInvalid) {
		t.Fatalf("an over-long list: err = %v, want ErrInvalid", err)
	}
}
