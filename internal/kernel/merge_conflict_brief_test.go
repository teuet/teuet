package kernel

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/store"
)

// gitSeedCommit creates a tiny real repository under t.TempDir() with one commit and returns
// its 40-hex git OID, so a test can assert a brief names something cherry-pickable rather
// than an opaque 64-hex content hash.
func gitSeedCommit(t *testing.T) (root, oid string) {
	t.Helper()
	ctx := t.Context()
	root = t.TempDir()
	_, err := merge.RunGit(ctx, root, "init", "--initial-branch=main")
	check(t, err)
	_, err = merge.RunGit(ctx, root, "-c", "user.email=teuet@example.com", "-c", "user.name=teuet",
		"commit", "--allow-empty", "-m", "seed")
	check(t, err)
	out, err := merge.RunGit(ctx, root, "rev-parse", "--verify", "HEAD^{commit}")
	check(t, err)
	oid = strings.TrimSpace(out)
	if !domain.ValidOID(oid) {
		t.Fatalf("seeded commit %q is not a valid OID", oid)
	}
	return root, oid
}

// casArtifact stores content in a real CAS store and returns the matching artifact metadata,
// for tests that wire a CAS store (so RecordReceipt verifies the artifact against it).
func casArtifact(t *testing.T, objects cas.Store, kind domain.ArtifactType, content string) domain.Artifact {
	t.Helper()
	body := []byte(string(kind) + "\x001\x00" + content)
	hash := domain.SHA256Hex(body)
	a := domain.Artifact{
		SHA256: hash, CASRef: "cas:sha256:" + string(hash), Type: kind, SchemaVer: 1,
		Size: int64(len(body)), RetentionClass: "evidence", SecretScan: domain.ScanClean,
	}
	check(t, objects.PutRaw(t.Context(), hash, body))
	return a
}

// The merge-conflict rework brief names the previous delivery's commit and the paths it
// conflicted on, instructing a rebase of that known-good work rather than a fresh attempt.
// The commit it names must be the real git OID the worker delivered, resolved from the
// artifact's CAS content, not the 64-hex content hash pinned on Delivery.ArtifactSHA256 --
// that hash cannot be cherry-picked. When the rebase lands with the same changed-path set as
// the delivery it replaced, the conflict resolution did not touch anything outside the
// conflicting hunks, so the reviewer that already cleared those lines does not run again;
// a rebase that touches other paths schedules the reviewer like any other delivery, alongside
// the pre-merge verifier the required probe still owes either way (dossier goal: review and
// the pre-merge verifier run concurrently).
func TestMergeConflictReworkBriefCarriesPreviousCommit(t *testing.T) {
	cases := []struct {
		name          string
		reworkPaths   []string
		wantReviewers int
		// wantVerifiers is 1 whenever the required probe has not passed yet: the pre-merge
		// verifier is queued whether or not the reviewer is skipped, since the two now run
		// concurrently (dossier goal: review and the pre-merge verifier run concurrently).
		wantVerifiers int
	}{
		{"same changed paths skips the reviewer", []string{"pkg/a.go"}, 0, 1},
		{"different changed paths schedules the reviewer", []string{"pkg/a.go", "pkg/b.go"}, 1, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ff := newFleetFixture(t)
			ctx := t.Context()

			repoRoot, oid := gitSeedCommit(t)
			casRoot := t.TempDir()
			commitArtifact, err := plugin.PutCommit(casRoot, oid)
			check(t, err)
			objects, err := cas.NewLocal(cas.LocalConfig{Root: casRoot})
			check(t, err)
			svc, ok := ff.svc.(*service)
			if !ok {
				t.Fatal("fleet fixture service is not *service")
			}
			svc.cfg.CAS = objects
			put(&ff.db.tx.artifacts, commitArtifact.SHA256, commitArtifact)

			draft := ff.draft()
			draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1", PathsHint: []string{"pkg/a.go"}}}
			draft.Intent.Acceptance = []domain.Check{{ID: "probe-1", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true}}
			d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)

			// The dossier already carries a delivery (as if reviewed and verified) that a merge run
			// is now trying, and failing, to land.
			d.State, d.WaitingOn = domain.DossierDelivered, domain.WaitL2
			d.Delivery = &domain.Delivery{ArtifactSHA256: commitArtifact.SHA256, IntentRev: d.Intent.Rev, DeliveredAt: ff.clock.at}
			put(&ff.db.tx.dossiers, d.ID, d)

			origRun := domain.Run{
				ID: ff.ids.NewID(), DossierID: &d.ID, Role: domain.RunWorker, Runtime: "fake", NodeID: ff.node.ID,
				LeaseEpoch: 1, IntentRev: d.Intent.Rev, StartedAt: ff.clock.at, EndedAt: &ff.clock.at,
				Outcome: ptr(domain.RunSucceeded),
			}
			put(&ff.db.tx.runs, origRun.ID, origRun)
			origPaths, err := json.Marshal([]string{"pkg/a.go"})
			check(t, err)
			check(t, ff.db.tx.AppendEvent(ctx, domain.AuditRow{
				EventID: ff.ids.NewID(), Kind: domain.EventRunCompleted, EntityKind: domain.EntityRun,
				EntityID: origRun.ID, DossierID: &d.ID, Actor: l0, At: ff.clock.at,
				Detail: domain.EventDetail{Changes: []domain.FieldChange{{Field: dispatch.ChangedPathsField, After: origPaths}}},
			}))

			// A merge run on this delivery hits a rebase conflict it could not resolve.
			mergeRun := domain.Run{
				ID: ff.ids.NewID(), DossierID: &d.ID, Role: domain.RunMerge, Runtime: "merge", NodeID: ff.node.ID,
				LeaseEpoch: 1, LeaseNonceHash: dispatch.LeaseNonceHash("nonce-1"), RouterStateVer: dispatch.RouterStateVer,
				PolicyPackVer: d.PolicyPackVer, IntentRev: d.Intent.Rev, StartedAt: ff.clock.at,
			}
			put(&ff.db.tx.runs, mergeRun.ID, mergeRun)
			opID := domain.Hash(strings.Repeat("a", 64))
			put(&ff.db.tx.sideEffects, opID, domain.SideEffect{
				OpID: opID, DossierID: d.ID, RunID: mergeRun.ID, LeaseEpoch: 1, IntentRev: d.Intent.Rev,
				Action: domain.ActionMerge, Target: "refs/heads/main", State: domain.SideEffectRequested,
				RequestedAt: ff.clock.at, UpdatedAt: ff.clock.at, LeaseNonceHash: mergeRun.LeaseNonceHash, NodeID: ff.node.ID,
			})
			base := strings.Repeat("c", 40)
			var briefs []string
			plain := *ff.dispatch
			ff.dispatch.enqueueFn = func(ctx context.Context, tx store.Tx, req dispatch.EnqueueRequest) (dispatch.EnqueueResult, error) {
				briefs = append(briefs, req.BriefOverride)
				return plain.Enqueue(ctx, tx, req)
			}
			unwrap(ff.svc.RecordSideEffect(ctx, ff.nodeAct, RecordSideEffectRequest{
				OpID: opID, RunID: mergeRun.ID, LeaseEpoch: 1, LeaseNonce: "nonce-1",
				State: domain.SideEffectFenceRejected, ResultRef: base, Reason: merge.ReasonRebaseConflict,
			}))(t)

			brief := briefs[len(briefs)-1]
			if strings.Contains(brief, string(commitArtifact.SHA256)) {
				t.Fatalf("rework brief %q names the 64-hex artifact hash, not a git commit", brief)
			}
			for _, want := range []string{"cherry-pick", oid, "onto " + base, "pkg/a.go", "keeping both sides' intent"} {
				if !strings.Contains(brief, want) {
					t.Fatalf("rework brief %q lacks %q", brief, want)
				}
			}
			// The named commit must actually exist in the test repo, i.e. be cherry-pickable.
			_, err = merge.RunGit(ctx, repoRoot, "cat-file", "-e", oid+"^{commit}")
			check(t, err)

			d = ff.dossier(d.ID)
			equal(t, "dossier back with a worker", d.State, domain.DossierRunning)

			var reworkRun domain.Run
			for _, run := range ff.db.tx.runs {
				if run.Role == domain.RunWorker && run.Provenance != nil && *run.Provenance == domain.RunFromRework {
					reworkRun = run
				}
			}
			if reworkRun.ID == "" {
				t.Fatal("no rework worker run was scheduled")
			}

			lease := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
			equal(t, "next lease is the rework worker", lease.Run.ID, reworkRun.ID)

			reworkCommit := casArtifact(t, objects, domain.ArtifactCommit, "rebased-delivery")
			req := receipt(*lease.Run, reworkCommit)
			req.ChangedPaths = tc.reworkPaths
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, req))(t)

			view := unwrap(ff.svc.DossierView(ctx, d.ID))(t)
			counts := make(map[domain.RunRole]int)
			for _, run := range view.Runs {
				counts[run.Role]++
			}
			equal(t, "reviewer scheduling", counts[domain.RunReviewer], tc.wantReviewers)
			equal(t, "verifier scheduling", counts[domain.RunVerifier], tc.wantVerifiers)
		})
	}
}
