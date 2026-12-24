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
	for _, name := range []string{"unchanged", "reviewer repair", "shifted lines", "migration number", "non-migration sql rename", "changed content", "changed sql text", "added path", "missing proof"} {
		t.Run(name, func(t *testing.T) {
			f := newFleet(t)
			f.setCap(1000)
			g, base, tip := protectableRepo(t)
			if name == "shifted lines" {
				g.run("checkout", base)
				check(t, os.WriteFile(filepath.Join(g.root, "delivery.txt"), []byte("header\nmiddle\nfooter\n"), 0o600))
				g.run("add", "delivery.txt")
				g.run("commit", "-m", "seed delivery.txt")
				base = g.run("rev-parse", "HEAD")
				g.run("checkout", "-b", "delivery-shift", base)
				check(t, os.WriteFile(filepath.Join(g.root, "delivery.txt"), []byte("header\nmiddle\nfooter\nalice\n"), 0o600))
				g.run("add", "delivery.txt")
				g.run("commit", "-m", "add alice")
				tip = g.run("rev-parse", "HEAD")
			} else if name == "migration number" {
				g.run("checkout", "-b", "delivery-mig", base)
				migDir := filepath.Join(g.root, "internal", "store", "migrations")
				check(t, os.MkdirAll(migDir, 0o755))
				check(t, os.WriteFile(filepath.Join(migDir, "0018_alice.sql"), []byte("CREATE TABLE alice (id TEXT);\n"), 0o600))
				g.run("add", ".")
				g.run("commit", "-m", "add migration 0018")
				tip = g.run("rev-parse", "HEAD")
			} else if name == "non-migration sql rename" {
				g.run("checkout", "-b", "delivery-sql-fixture", base)
				fixDir := filepath.Join(g.root, "testdata", "sql_fixtures")
				check(t, os.MkdirAll(fixDir, 0o755))
				check(t, os.WriteFile(filepath.Join(fixDir, "0018_alice.sql"), []byte("SELECT 1;\n"), 0o600))
				g.run("add", ".")
				g.run("commit", "-m", "add sql fixture 0018")
				tip = g.run("rev-parse", "HEAD")
			} else if name == "changed sql text" {
				g.run("checkout", "-b", "delivery-sql-text", base)
				check(t, os.WriteFile(filepath.Join(g.root, "delivery.txt"), []byte("snapshot=0018_report.sql\n"), 0o600))
				g.run("add", "delivery.txt")
				g.run("commit", "-m", "reference 0018_report.sql")
				tip = g.run("rev-parse", "HEAD")
			}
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
				if role == domain.RunReviewer || role == domain.RunVerifier {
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
			if name == "migration number" {
				paths = []string{"internal/store/migrations/0018_alice.sql"}
			} else if name == "non-migration sql rename" {
				paths = []string{"testdata/sql_fixtures/0018_alice.sql"}
			}
			var artifact domain.Hash
			if name == "reviewer repair" {
				judged := deliver(worker, base, strings.Repeat("a", 40), paths, false)
				reviewer, _ := f.pullRole(node.ID, domain.RunReviewer)
				art, err := plugin.PutCommit(t.TempDir(), tip)
				check(t, err)
				artifact = art.SHA256
				f.receipt(node.ID, reviewer, kernel.RunReceipt{
					Outcome: domain.RunSucceeded, Artifacts: []domain.Artifact{fixtureArtifact(domain.ArtifactLog, "delivery.txt:1 reviewed"), art}, DeliverySHA256: &artifact,
					PatchIdentity: merge.PatchIdentity(t.Context(), g.root, base, tip),
					Review: &kernel.ReviewDisposition{ArtifactSHA256: judged, Decision: domain.DecisionReject,
						Repair: []domain.FileStat{{Path: "delivery.txt", Added: 1}},
						Findings: []domain.ReviewFinding{{Location: "delivery.txt:1", Reach: domain.ReachOrdinary,
							Effect: domain.EffectGoalUnmet, FixLines: new(1), Scenario: "alice misses a line"}}},
				})
			} else {
				artifact = deliver(worker, base, tip, paths, true)
				reviewer, _ := f.pullRole(node.ID, domain.RunReviewer)
				f.approveReview(node.ID, reviewer, artifact, nil)
			}
			d = f.dossier(d.ID)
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
			var moved string
			switch name {
			case "shifted lines":
				check(t, os.WriteFile(filepath.Join(g.root, "delivery.txt"), []byte("bob1\nbob2\nheader\nmiddle\nfooter\n"), 0o600))
				g.run("add", "delivery.txt")
				g.run("commit", "-m", "shift lines in delivery.txt")
				moved = g.run("rev-parse", "HEAD")
			case "migration number":
				migDir := filepath.Join(g.root, "internal", "store", "migrations")
				check(t, os.MkdirAll(migDir, 0o755))
				check(t, os.WriteFile(filepath.Join(migDir, "0018_bob.sql"), []byte("CREATE TABLE bob (id TEXT);\n"), 0o600))
				g.run("add", ".")
				g.run("commit", "-m", "bob takes 0018")
				moved = g.run("rev-parse", "HEAD")
			case "non-migration sql rename":
				fixDir := filepath.Join(g.root, "testdata", "sql_fixtures")
				check(t, os.MkdirAll(fixDir, 0o755))
				check(t, os.WriteFile(filepath.Join(fixDir, "0018_bob.sql"), []byte("SELECT 2;\n"), 0o600))
				g.run("add", ".")
				g.run("commit", "-m", "bob takes fixture 0018")
				moved = g.run("rev-parse", "HEAD")
			default:
				moved = g.commit("unrelated upstream change")
			}
			g.run("checkout", "-b", "rebased", moved)
			switch name {
			case "migration number":
				migDir := filepath.Join(g.root, "internal", "store", "migrations")
				check(t, os.WriteFile(filepath.Join(migDir, "0019_alice.sql"), []byte("CREATE TABLE alice (id TEXT);\n"), 0o600))
				paths = []string{"internal/store/migrations/0019_alice.sql"}
				g.run("add", ".")
				g.run("commit", "-m", "renumber alice migration to 0019")
			case "non-migration sql rename":
				fixDir := filepath.Join(g.root, "testdata", "sql_fixtures")
				check(t, os.WriteFile(filepath.Join(fixDir, "0019_alice.sql"), []byte("SELECT 1;\n"), 0o600))
				paths = []string{"testdata/sql_fixtures/0019_alice.sql"}
				g.run("add", ".")
				g.run("commit", "-m", "rename sql fixture to 0019")
			default:
				g.run("cherry-pick", tip)
				switch name {
				case "changed content":
					check(t, os.WriteFile(filepath.Join(g.root, paths[0]), []byte("replacement\n"), 0o600))
					g.run("add", ".")
					g.run("commit", "--amend", "--no-edit")
				case "changed sql text":
					check(t, os.WriteFile(filepath.Join(g.root, paths[0]), []byte("snapshot=0019_report.sql\n"), 0o600))
					g.run("add", ".")
					g.run("commit", "--amend", "--no-edit")
				case "added path":
					paths = append(paths, "extra.txt")
					check(t, os.WriteFile(filepath.Join(g.root, "extra.txt"), []byte("extra\n"), 0o600))
					g.run("add", ".")
					g.run("commit", "--amend", "--no-edit")
				}
			}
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
			retained := name == "unchanged" || name == "reviewer repair" || name == "shifted lines" || name == "migration number"
			f.view(func(tx store.Reader) error {
				run, err := tx.Run(t.Context(), rework.Run.ID)
				check(t, err)
				equal(t, "flag lives on queue event", run.LowestEffort, false)
				reviewed, _, err := dispatch.DeliveryProgress(t.Context(), tx, current)
				check(t, err)
				equal(t, "approval inherited", reviewed, retained)
				return nil
			})
			equal(t, "fresh reviewer leased", pull(domain.RunReviewer).Leased, !retained)
			if retained {
				// Tested once, on the merged result: no pre-merge verifier, merge leased directly.
				equal(t, "no pre-merge verifier", pull(domain.RunVerifier).Leased, false)
				merge2 := pull(domain.RunMerge)
				equal(t, "merge leased directly", merge2.Leased, true)
				permit2, err := f.l0.CheckSideEffect(t.Context(), actor, kernel.CheckSideEffectRequest{
					OpID: op, DossierID: d.ID, RunID: merge2.Run.ID, LeaseEpoch: merge2.Run.LeaseEpoch,
					LeaseNonce: merge2.LeaseNonce, IntentRev: d.Intent.Rev, Action: domain.ActionMerge, Target: ref,
					Publish: &kernel.MergeRefUpdate{RepoID: repo.ID, OldOID: moved, NewOID: revision},
				})
				check(t, err)
				equal(t, "replayed merge permitted", permit2.Allowed, true)
				_, err = f.l0.RecordSideEffect(t.Context(), actor, kernel.RecordSideEffectRequest{
					OpID: op, RunID: merge2.Run.ID, LeaseEpoch: merge2.Run.LeaseEpoch, LeaseNonce: merge2.LeaseNonce,
					State: domain.SideEffectCommitted, ResultRef: revision,
				})
				check(t, err)
				f.receipt(node.ID, *merge2.Run, kernel.RunReceipt{Outcome: domain.RunSucceeded})
				equal(t, "post-merge verifier runs once on merged result", pull(domain.RunVerifier).Leased, true)
			}
		})
	}
}

func TestMechanicalRebaseMutationCheckCloses(t *testing.T) {
	t.Parallel()
	for _, withProbe := range []bool{false, true} {
		name := "mutation only"
		if withProbe {
			name = "mutation and probe"
		}
		t.Run(name, func(t *testing.T) {
			f := newFleet(t)
			f.setCap(1000)
			g, base, tip := protectableRepo(t)
			repo := f.registerRepo(g)
			node := f.registerNode("node-mut", []domain.ID{repo.ID})
			f.reportProbe(node.ID, "pool", 8, true, "", nil)
			f.heartbeat(node.ID, nil)
			tier := domain.ComplexityM
			checks := []domain.Check{
				{ID: "mut", Kind: domain.CheckMutation, Spec: `{"command":"true","assertion":"alice"}`, Required: true},
			}
			if withProbe {
				checks = append(checks, domain.Check{ID: "probe", Kind: domain.CheckProbe, Spec: "true", Required: true})
			}
			d, err := f.l0.CreateDossier(t.Context(), owner, domain.DossierDraft{
				KRID: f.kr(), Owner: owner.ID, ComplexityTier: &tier,
				Intent:      domain.IntentDraft{Goal: "Replay with mutation check", Acceptance: checks},
				RepoTargets: []domain.RepoTarget{{RepoID: repo.ID}},
			})
			check(t, err)
			actor := nodePrincipal(node.ID)
			pull := func(role domain.RunRole) kernel.PullLeaseResult {
				req := kernel.PullLeaseRequest{NodeID: node.ID}
				if role == domain.RunReviewer || role == domain.RunVerifier {
					req.Target = &dispatch.AcceptanceTarget{Role: role, DossierID: d.ID, IntentRev: d.Intent.Rev, ArtifactSHA256: f.dossier(d.ID).Delivery.ArtifactSHA256}
				}
				res, err := f.l0.PullLease(t.Context(), actor, req)
				check(t, err)
				return res
			}
			deliver := func(run domain.Run, from, to string) domain.Hash {
				art, err := plugin.PutCommit(t.TempDir(), to)
				check(t, err)
				f.receipt(node.ID, run, kernel.RunReceipt{
					Outcome: domain.RunSucceeded, Artifacts: []domain.Artifact{art},
					DeliverySHA256: &art.SHA256, ChangedPaths: []string{"delivery.txt"},
					FileStats:     []domain.FileStat{{Path: "delivery.txt", Added: 1}},
					PatchIdentity: merge.PatchIdentity(t.Context(), g.root, from, to),
				})
				return art.SHA256
			}

			f.sweep()
			worker, _ := f.pullRole(node.ID, domain.RunWorker)
			art1 := deliver(worker, base, tip)
			reviewer, _ := f.pullRole(node.ID, domain.RunReviewer)
			f.approveReview(node.ID, reviewer, art1, nil)
			f.passRequiredChecks(node.ID, f.dossier(d.ID))

			m1, _ := f.pullRole(node.ID, domain.RunMerge)
			const ref = "refs/heads/main"
			op := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, ref)
			ask, err := f.l0.OpenAsk(t.Context(), owner, kernel.AskRequest{
				Kind: domain.AskAuthorization, DossierIDs: []domain.ID{d.ID}, RootCauseKey: "side_effect_authorization:" + string(op),
				Question: "Approve fixture publication?", Options: []string{"approve", "deny"},
			})
			check(t, err)
			_, err = f.l0.AnswerAsk(t.Context(), owner, kernel.AskAnswer{AskID: ask.ID, Option: "approve"})
			check(t, err)
			permit1, err := f.l0.CheckSideEffect(t.Context(), actor, kernel.CheckSideEffectRequest{
				OpID: op, DossierID: d.ID, RunID: m1.ID, LeaseEpoch: m1.LeaseEpoch, LeaseNonce: f.nonces[m1.ID],
				IntentRev: d.Intent.Rev, Action: domain.ActionMerge, Target: ref,
				Publish: &kernel.MergeRefUpdate{RepoID: repo.ID, OldOID: base, NewOID: tip},
			})
			check(t, err)
			equal(t, "original merge permitted", permit1.Allowed, true)

			g.run("checkout", "-b", "upstream", base)
			moved := g.commit("unrelated upstream change")
			g.run("checkout", "-b", "rebased", moved)
			g.run("cherry-pick", tip)
			rebased := g.run("rev-parse", "HEAD")

			_, err = f.l0.RecordSideEffect(t.Context(), actor, kernel.RecordSideEffectRequest{
				OpID: op, RunID: m1.ID, LeaseEpoch: m1.LeaseEpoch, LeaseNonce: f.nonces[m1.ID],
				State: domain.SideEffectFenceRejected, Reason: merge.ReasonRebaseConflict, ResultRef: moved,
			})
			check(t, err)
			f.receipt(node.ID, m1, kernel.RunReceipt{Outcome: domain.RunFailed})

			rework := pull(domain.RunWorker)
			equal(t, "rework leased", rework.Leased, true)
			deliver(*rework.Run, moved, rebased)

			equal(t, "no fresh reviewer", pull(domain.RunReviewer).Leased, false)
			equal(t, "no pre-merge verifier", pull(domain.RunVerifier).Leased, false)
			m2 := pull(domain.RunMerge)
			equal(t, "merge leased directly", m2.Leased, true)
			permit2, err := f.l0.CheckSideEffect(t.Context(), actor, kernel.CheckSideEffectRequest{
				OpID: op, DossierID: d.ID, RunID: m2.Run.ID, LeaseEpoch: m2.Run.LeaseEpoch, LeaseNonce: m2.LeaseNonce,
				IntentRev: d.Intent.Rev, Action: domain.ActionMerge, Target: ref,
				Publish: &kernel.MergeRefUpdate{RepoID: repo.ID, OldOID: moved, NewOID: rebased},
			})
			check(t, err)
			equal(t, "replayed merge permitted", permit2.Allowed, true)
			_, err = f.l0.RecordSideEffect(t.Context(), actor, kernel.RecordSideEffectRequest{
				OpID: op, RunID: m2.Run.ID, LeaseEpoch: m2.Run.LeaseEpoch, LeaseNonce: m2.LeaseNonce,
				State: domain.SideEffectCommitted, ResultRef: rebased,
			})
			check(t, err)
			f.receipt(node.ID, *m2.Run, kernel.RunReceipt{Outcome: domain.RunSucceeded})

			if withProbe {
				equal(t, "waiting for post-merge probe", f.dossier(d.ID).State, domain.DossierDelivered)
				f.passRequiredChecks(node.ID, f.dossier(d.ID))
			}
			equal(t, "replayed mutation item confirmed", f.dossier(d.ID).State, domain.DossierConfirmed)
		})
	}
}

func TestMechanicalRebaseMultiRepoReview(t *testing.T) {
	t.Parallel()
	for _, same := range []bool{true, false} {
		name := "identical"
		if !same {
			name = "changed one repo"
		}
		t.Run(name, func(t *testing.T) {
			f := newFleet(t)
			f.setCap(1000)
			gA, baseA, midA := protectableRepo(t)
			gA.run("checkout", midA)
			check(t, os.WriteFile(filepath.Join(gA.root, "second.txt"), []byte("second commit\n"), 0o600))
			gA.run("add", "second.txt")
			gA.run("commit", "-m", "second commit in repoA")
			tipA := gA.run("rev-parse", "HEAD")
			gB, baseB, tipB := protectableRepo(t)
			repoA := f.registerRepo(gA)
			repoB := f.registerRepo(gB)
			node := f.registerNode("node-multi", []domain.ID{repoA.ID, repoB.ID})
			f.reportProbe(node.ID, "pool", 8, true, "", nil)
			f.heartbeat(node.ID, nil)
			tier := domain.ComplexityM
			d, err := f.l0.CreateDossier(t.Context(), owner, domain.DossierDraft{
				KRID: f.kr(), Owner: owner.ID, ComplexityTier: &tier,
				Intent: domain.IntentDraft{Goal: "Multi-repo replay", Acceptance: []domain.Check{
					{ID: "probe", Kind: domain.CheckProbe, Spec: "true", Required: true},
				}},
				RepoTargets: []domain.RepoTarget{{RepoID: repoA.ID}, {RepoID: repoB.ID}},
			})
			check(t, err)
			actor := nodePrincipal(node.ID)
			pull := func(role domain.RunRole) kernel.PullLeaseResult {
				req := kernel.PullLeaseRequest{NodeID: node.ID}
				if role == domain.RunReviewer || role == domain.RunVerifier {
					req.Target = &dispatch.AcceptanceTarget{Role: role, DossierID: d.ID, IntentRev: d.Intent.Rev, ArtifactSHA256: f.dossier(d.ID).Delivery.ArtifactSHA256}
				}
				res, err := f.l0.PullLease(t.Context(), actor, req)
				check(t, err)
				return res
			}
			deliverManifest := func(run domain.Run, patchA domain.Hash, toA, fromB, toB string) domain.Hash {
				casDir := t.TempDir()
				artA, err := plugin.PutCommit(casDir, toA)
				check(t, err)
				artB, err := plugin.PutCommit(casDir, toB)
				check(t, err)
				entries := []domain.RepositoryDelivery{
					{RepoID: repoA.ID, CommitSHA256: artA.SHA256},
					{RepoID: repoB.ID, CommitSHA256: artB.SHA256},
				}
				manifest, err := plugin.PutDelivery(casDir, entries)
				check(t, err)
				repoPatches := map[domain.ID]domain.Hash{
					repoA.ID: patchA,
					repoB.ID: merge.PatchIdentity(t.Context(), gB.root, fromB, toB),
				}
				patch := merge.ManifestPatchIdentity(repoPatches)
				if patch == "" {
					t.Fatal("missing multi-repo patch identity")
				}
				f.receipt(node.ID, run, kernel.RunReceipt{
					Outcome: domain.RunSucceeded, Artifacts: []domain.Artifact{artA, artB, manifest},
					DeliverySHA256: &manifest.SHA256, RepoDeliveries: entries,
					FileStats:           []domain.FileStat{{Path: "1-repo/delivery.txt", Added: 1}, {Path: "2-repo/delivery.txt", Added: 1}},
					PatchIdentity:       patch,
					RepoPatchIdentities: repoPatches,
				})
				return manifest.SHA256
			}

			f.sweep()
			worker, _ := f.pullRole(node.ID, domain.RunWorker)
			fullPatchA := merge.PatchIdentity(t.Context(), gA.root, baseA, tipA)
			lastOnlyPatchA := merge.PatchIdentity(t.Context(), gA.root, midA, tipA)
			if fullPatchA == "" || fullPatchA == lastOnlyPatchA {
				t.Fatalf("expected two-commit patch identity %q to differ from tip^..tip %q", fullPatchA, lastOnlyPatchA)
			}
			m1Hash := deliverManifest(worker, fullPatchA, tipA, baseB, tipB)
			reviewer, _ := f.pullRole(node.ID, domain.RunReviewer)
			f.approveReview(node.ID, reviewer, m1Hash, nil)
			f.passRequiredChecks(node.ID, f.dossier(d.ID))

			m1, _ := f.pullRole(node.ID, domain.RunMerge)
			const ref = "refs/heads/main"
			opA := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, string(repoA.ID)+":"+ref)
			opB := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, string(repoB.ID)+":"+ref)
			for _, op := range []domain.Hash{opA, opB} {
				ask, err := f.l0.OpenAsk(t.Context(), owner, kernel.AskRequest{
					Kind: domain.AskAuthorization, DossierIDs: []domain.ID{d.ID}, RootCauseKey: "side_effect_authorization:" + string(op),
					Question: "Approve fixture publication?", Options: []string{"approve", "deny"},
				})
				check(t, err)
				_, err = f.l0.AnswerAsk(t.Context(), owner, kernel.AskAnswer{AskID: ask.ID, Option: "approve"})
				check(t, err)
			}
			permitA, err := f.l0.CheckSideEffect(t.Context(), actor, kernel.CheckSideEffectRequest{
				OpID: opA, DossierID: d.ID, RunID: m1.ID, LeaseEpoch: m1.LeaseEpoch, LeaseNonce: f.nonces[m1.ID],
				IntentRev: d.Intent.Rev, Action: domain.ActionMerge, Target: string(repoA.ID) + ":" + ref,
				Publish: &kernel.MergeRefUpdate{RepoID: repoA.ID, OldOID: baseA, NewOID: tipA},
			})
			check(t, err)
			equal(t, "repoA merge permitted", permitA.Allowed, true)
			_, err = f.l0.RecordSideEffect(t.Context(), actor, kernel.RecordSideEffectRequest{
				OpID: opA, RunID: m1.ID, LeaseEpoch: m1.LeaseEpoch, LeaseNonce: f.nonces[m1.ID],
				State: domain.SideEffectCommitted, ResultRef: tipA,
			})
			check(t, err)

			gB.run("checkout", "-b", "upstream", baseB)
			movedB := gB.commit("unrelated upstream change")
			gB.run("checkout", "-b", "rebased", movedB)
			gB.run("cherry-pick", tipB)
			if !same {
				check(t, os.WriteFile(filepath.Join(gB.root, "delivery.txt"), []byte("changed\n"), 0o600))
				gB.run("add", "delivery.txt")
				gB.run("commit", "--amend", "--no-edit")
			}
			rebasedB := gB.run("rev-parse", "HEAD")

			permitB, err := f.l0.CheckSideEffect(t.Context(), actor, kernel.CheckSideEffectRequest{
				OpID: opB, DossierID: d.ID, RunID: m1.ID, LeaseEpoch: m1.LeaseEpoch, LeaseNonce: f.nonces[m1.ID],
				IntentRev: d.Intent.Rev, Action: domain.ActionMerge, Target: string(repoB.ID) + ":" + ref,
				Publish: &kernel.MergeRefUpdate{RepoID: repoB.ID, OldOID: baseB, NewOID: tipB},
			})
			check(t, err)
			equal(t, "repoB merge permitted", permitB.Allowed, true)
			_, err = f.l0.RecordSideEffect(t.Context(), actor, kernel.RecordSideEffectRequest{
				OpID: opB, RunID: m1.ID, LeaseEpoch: m1.LeaseEpoch, LeaseNonce: f.nonces[m1.ID],
				State: domain.SideEffectFenceRejected, Reason: merge.ReasonRebaseConflict, ResultRef: movedB,
			})
			check(t, err)
			f.receipt(node.ID, m1, kernel.RunReceipt{Outcome: domain.RunFailed})

			rework := pull(domain.RunWorker)
			equal(t, "rework leased", rework.Leased, true)
			equal(t, "landed multi-commit patch identity preserved on rework lease", rework.DeliveryPatchIdentities[repoA.ID], fullPatchA)
			deliverManifest(*rework.Run, rework.DeliveryPatchIdentities[repoA.ID], tipA, movedB, rebasedB)

			f.view(func(tx store.Reader) error {
				reviewed, _, err := dispatch.DeliveryProgress(t.Context(), tx, f.dossier(d.ID))
				check(t, err)
				equal(t, "multi-repo approval inherited", reviewed, same)
				return nil
			})
			equal(t, "fresh reviewer leased", pull(domain.RunReviewer).Leased, !same)
			if same {
				equal(t, "no pre-merge verifier", pull(domain.RunVerifier).Leased, false)
				m2 := pull(domain.RunMerge)
				equal(t, "merge leased directly", m2.Leased, true)
				permitB2, err := f.l0.CheckSideEffect(t.Context(), actor, kernel.CheckSideEffectRequest{
					OpID: opB, DossierID: d.ID, RunID: m2.Run.ID, LeaseEpoch: m2.Run.LeaseEpoch, LeaseNonce: m2.LeaseNonce,
					IntentRev: d.Intent.Rev, Action: domain.ActionMerge, Target: string(repoB.ID) + ":" + ref,
					Publish: &kernel.MergeRefUpdate{RepoID: repoB.ID, OldOID: movedB, NewOID: rebasedB},
				})
				check(t, err)
				equal(t, "replayed repoB merge permitted", permitB2.Allowed, true)
				_, err = f.l0.RecordSideEffect(t.Context(), actor, kernel.RecordSideEffectRequest{
					OpID: opB, RunID: m2.Run.ID, LeaseEpoch: m2.Run.LeaseEpoch, LeaseNonce: m2.LeaseNonce,
					State: domain.SideEffectCommitted, ResultRef: rebasedB,
				})
				check(t, err)
				f.receipt(node.ID, *m2.Run, kernel.RunReceipt{Outcome: domain.RunSucceeded})
				equal(t, "post-merge verifier runs once on merged result", pull(domain.RunVerifier).Leased, true)
			}
		})
	}
}
