package integration

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

func TestMechanicalRebaseReviewAcrossReload(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"unchanged", "changed content", "added path", "missing proof"} {
		t.Run(name, func(t *testing.T) {
			f := newFleet(t)
			f.setCap(1000)
			g, base, tip := protectableRepo(t)
			repo := f.registerRepo(g)
			node := f.registerNode("node-review", []domain.ID{repo.ID})
			f.reportProbe(node.ID, "pool", 8, true, "", nil)
			f.heartbeat(node.ID, nil)
			tier := domain.ComplexityM
			d, err := f.l0.CreateDossier(t.Context(), owner, domain.DossierDraft{
				KRID: f.kr(), Owner: owner.ID, ComplexityTier: &tier,
				Intent: domain.IntentDraft{Goal: "Review the delivery", Acceptance: []domain.Check{
					{ID: "probe", Kind: domain.CheckProbe, Spec: "true", Required: true},
				}},
				RepoTargets: []domain.RepoTarget{{RepoID: repo.ID}},
			})
			check(t, err)
			actor := nodePrincipal(node.ID)
			pull := func(role domain.RunRole) kernel.PullLeaseResult {
				req := kernel.PullLeaseRequest{NodeID: node.ID}
				if role == domain.RunReviewer {
					req.Target = &dispatch.AcceptanceTarget{Role: role, DossierID: d.ID, IntentRev: d.Intent.Rev, ArtifactSHA256: f.dossier(d.ID).Delivery.ArtifactSHA256}
				}
				res, err := f.l0.PullLease(t.Context(), actor, req)
				check(t, err)
				return res
			}
			deliver := func(run domain.Run, from, to string, paths []string, proof bool) domain.Hash {
				art, err := plugin.PutCommit(t.TempDir(), to)
				check(t, err)
				req := kernel.RunReceipt{Outcome: domain.RunSucceeded, Artifacts: []domain.Artifact{art},
					DeliverySHA256: &art.SHA256, ChangedPaths: paths}
				for _, path := range paths {
					req.FileStats = append(req.FileStats, domain.FileStat{Path: path, Added: 1})
				}
				if proof {
					req.PatchIdentity = merge.PatchIdentity(t.Context(), g.root, from, to)
					if req.PatchIdentity == "" {
						t.Fatal("missing Git file transition proof")
					}
				}
				f.receipt(node.ID, run, req)
				return art.SHA256
			}
			reload := func() {
				check(t, f.db.Close())
				f.db = openTestLedger(t, f.path)
				gm := genome.New(f.ids)
				f.configure(kernel.Config{Dispatch: dispatch.NewWithGenome(f.ids, gm), Genome: gm})
			}

			f.sweep()
			worker, _ := f.pullRole(node.ID, domain.RunWorker)
			paths := []string{"delivery.txt"}
			artifact := deliver(worker, base, tip, paths, true)
			d = f.dossier(d.ID)
			reviewer, _ := f.pullRole(node.ID, domain.RunReviewer)
			f.approveReview(node.ID, reviewer, artifact, nil)
			f.passRequiredChecks(node.ID, d)
			m, _ := f.pullRole(node.ID, domain.RunMerge)
			const ref = "refs/heads/main"
			op := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, ref)
			req := kernel.CheckSideEffectRequest{OpID: op, DossierID: d.ID, RunID: m.ID,
				LeaseEpoch: m.LeaseEpoch, LeaseNonce: f.nonces[m.ID], IntentRev: d.Intent.Rev,
				Action: domain.ActionMerge, Target: ref, Publish: &kernel.MergeRefUpdate{RepoID: repo.ID, OldOID: base, NewOID: tip}}
			ask, err := f.l0.OpenAsk(t.Context(), owner, kernel.AskRequest{
				Kind: domain.AskAuthorization, DossierIDs: []domain.ID{d.ID}, RootCauseKey: "side_effect_authorization:" + string(op),
				Question: "Approve fixture publication?", Options: []string{"approve", "deny"},
			})
			check(t, err)
			_, err = f.l0.AnswerAsk(t.Context(), owner, kernel.AskAnswer{AskID: ask.ID, Option: "approve"})
			check(t, err)
			permit, err := f.l0.CheckSideEffect(t.Context(), actor, req)
			check(t, err)
			if !permit.Allowed {
				t.Fatalf("original publication denied: %s", permit.Reason)
			}

			g.run("checkout", "-b", "upstream", base)
			moved := g.commit("unrelated upstream change")
			g.run("checkout", "-b", "rebased", moved)
			g.run("cherry-pick", tip)
			switch name {
			case "changed content":
				check(t, os.WriteFile(filepath.Join(g.root, paths[0]), []byte("replacement\n"), 0o600))
			case "added path":
				paths = append(paths, "extra.txt")
				check(t, os.WriteFile(filepath.Join(g.root, "extra.txt"), []byte("extra\n"), 0o600))
			}
			g.run("add", ".")
			g.run("commit", "--amend", "--no-edit")
			revision := g.run("rev-parse", "HEAD")
			_, err = f.l0.RecordSideEffect(t.Context(), actor, kernel.RecordSideEffectRequest{
				OpID: op, RunID: m.ID, LeaseEpoch: m.LeaseEpoch, LeaseNonce: req.LeaseNonce,
				State: domain.SideEffectFenceRejected, Reason: merge.ReasonRebaseConflict, ResultRef: moved,
			})
			check(t, err)
			f.receipt(node.ID, m, kernel.RunReceipt{Outcome: domain.RunFailed})

			decision := "Keep the wire format"
			_, err = f.l0.ApplySteer(t.Context(), owner, steer.Request{
				DossierID: d.ID, Scope: domain.SteerInfo, Kind: domain.SteerAppendOnly,
				Payload: domain.SteerPayload{Note: &decision, Decision: true},
			})
			check(t, err)
			reload()
			rework := pull(domain.RunWorker)
			if !rework.Leased || !rework.Run.LowestEffort {
				t.Fatal("mechanical rework flag was lost after queue reload")
			}
			if lease, err := json.Marshal(rework); err != nil || strings.Contains(string(lease), decision) {
				t.Fatalf("a mechanical rebase got a decision: %s, %v", lease, err)
			}
			next := deliver(*rework.Run, moved, revision, paths, name != "missing proof")
			reload()
			current := f.dossier(d.ID)
			equal(t, "replacement artifact", current.Delivery.ArtifactSHA256, next)
			equal(t, "same intent", current.Intent.Rev, d.Intent.Rev)
			f.view(func(tx store.Reader) error {
				run, err := tx.Run(t.Context(), rework.Run.ID)
				check(t, err)
				equal(t, "flag lives on queue event", run.LowestEffort, false)
				reviewed, _, err := dispatch.DeliveryProgress(t.Context(), tx, current)
				check(t, err)
				equal(t, "approval inherited", reviewed, name == "unchanged")
				return nil
			})
			equal(t, "fresh reviewer leased", pull(domain.RunReviewer).Leased, name != "unchanged")
			if name == "unchanged" {
				for _, run := range f.runs(d.ID) {
					if run.Role == domain.RunMerge && run.EndedAt == nil {
						t.Fatal("new delivery needs fresh probe")
					}
				}
				f.passRequiredChecks(node.ID, current)
				equal(t, "merge leased after fresh probe", pull(domain.RunMerge).Leased, true)
			}
		})
	}
}
