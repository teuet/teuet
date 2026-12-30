package nodeagent

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/observer"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/work"
)

func TestUndeclaredScopedRetryFromReceipt(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"red base", "regression against repaired base", "inherited red base", "conflict with repaired base", "older commit", "other inconclusive"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			red := name != "other inconclusive"
			regression := name == "regression against repaired base"
			inherited := name == "inherited red base"
			conflict := name == "conflict with repaired base"
			stale := name == "older commit"
			root := t.TempDir()
			objects, err := cas.NewLocal(cas.LocalConfig{Root: root})
			if err != nil {
				t.Fatal(err)
			}
			x := newLedgerDrillWithCAS(t, objects)
			x.root = testRepository(t)
			baseFile := "package example\n"
			if red {
				baseFile += "var _ = missing\n"
			}
			old := x.main()
			base := x.commit(old, "go.mod=module example.invalid/m\n\ngo 1.24\n", "example.go="+baseFile)
			testGit(t, x.root, "merge", "--ff-only", base)
			x.repo, err = x.l0.RegisterRepositoryWithOptions(x.ctx, x.owner, work.RegisterRequest{Root: x.root, All: true})
			x.ok(err)
			observe := func(oid string) {
				repos, err := x.l0.Repositories(x.ctx)
				x.ok(err)
				x.ok(x.l0.Ingest(x.ctx, observer.Scan{RepoID: x.repo.ID, BaseRev: repos[0].Rev,
					Tips: []domain.GitTip{{Ref: "refs/heads/main", OID: oid}},
				}))
			}
			var remote string
			if regression {
				remote = t.TempDir()
				testGit(t, remote, "init", "--bare")
				testGit(t, x.root, "push", remote, base+":refs/heads/published")
				x.bind("git=" + remote + "#published")
			}
			observe(base)
			x.join("node-1")
			x.node = x.restart("node-1", root)
			x.node.cfg.Machine = scopedTestMachine
			x.node.worktrees = NewGitWorktreeManager(t.TempDir())
			commandVerifier := plugin.NewCommandVerifier(root)
			round := 0
			x.node.verifier = verifyFunc(func(ctx context.Context, req plugin.VerifyRequest) (plugin.VerifyResult, error) {
				if !red && round == 0 && req.Check.ID == domain.ScopedCheckID {
					req.Unavailable = "node cannot run the Go command"
				}
				req.Env["TEST_SCOPED_RETRY_FAILURE"] = ""
				if round == 0 || regression {
					req.Env["TEST_SCOPED_RETRY_FAILURE"] = "1"
				}
				return commandVerifier.Verify(ctx, req)
			})
			d := x.create("Check affected Go packages", domain.Check{ID: "named-probe", Kind: domain.CheckProbe, Required: true, Spec: "true"})
			files := []string{`example_test.go=package example
import ("os"; "testing")
func TestExample(t *testing.T) {
	if os.Getenv("TEST_SCOPED_RETRY_FAILURE") != "" {
		t.Fatal("example failure")
	}
}
`}
			switch {
			case inherited, stale:
				files = append(files, "other.go=package example\n")
			case conflict:
				files = append(files, "example.go=package example\nvar _ = stillMissing\n")
			case red:
				files = append(files, "example.go=package example\n")
			}
			commit := x.commit(base, files...)
			delivery, err := plugin.PutCommit(root, commit)
			x.ok(err)
			x.finish(x.pull(domain.RunWorker).Run, kernel.RunReceipt{Outcome: domain.RunSucceeded,
				Artifacts: []domain.Artifact{delivery}, DeliverySHA256: &delivery.SHA256})
			first := x.pull(domain.RunVerifier)
			receipt := x.node.executeRun(x.ctx, *first.Run, first)
			x.equal("initial verifier outcome", receipt.Outcome, domain.RunSucceeded)
			if len(receipt.Probes) != 2 {
				t.Fatalf("initial probes = %+v", receipt.Probes)
			}
			x.equal("named probe passes", receipt.Probes[0].Result, domain.VerificationPass)
			x.equal("scoped result has no verdict", receipt.Probes[1].Result, domain.VerificationInconclusive)
			x.finish(first.Run, receipt)
			round++
			before := x.dossier(d)
			if len(before.Attempts) != 1 {
				t.Fatalf("attempts = %+v, want one delivery attempt", before.Attempts)
			}
			x.equal("attempt still has no verdict", before.Attempts[0].Verification.Result, domain.VerificationInconclusive)
			x.idle(domain.RunVerifier)
			wantBase := base
			if red {
				x.clock.at = x.clock.at.Add(3 * time.Minute)
				x.idle(domain.RunVerifier)
				review := x.pull(domain.RunReviewer)
				x.idle(domain.RunVerifier)
				view, err := x.l0.DossierView(x.ctx, d.ID)
				x.ok(err)
				for _, run := range view.Runs {
					if run.ID == review.Run.ID && run.EndedAt != nil {
						t.Fatalf("review ended while the base was unchanged: %+v", run)
					}
				}
				x.equal("waiting item state", view.Dossier.State, domain.DossierDelivered)
				x.equal("waiting item rework count", view.Dossier.ReworkCount, before.ReworkCount)
				x.equal("waiting item attempt count", len(view.Dossier.Attempts), len(before.Attempts))
				if view.Wait == nil || view.Wait.Detail == nil || view.Wait.Detail.Token != domain.ScopedBaseRed {
					t.Fatalf("wait = %+v, want the red base reason", view.Wait)
				}

				body := []byte("reviewed example.go")
				log, err := objects.Put(x.ctx, domain.ArtifactLog, 1, "evidence", body)
				x.ok(err)
				x.finish(review.Run, kernel.RunReceipt{Outcome: domain.RunSucceeded, Artifacts: []domain.Artifact{log},
					Review: &kernel.ReviewDisposition{ArtifactSHA256: delivery.SHA256, Decision: domain.DecisionApprove}})
				if name == "red base" {
					waiting, err := x.l0.DossierView(x.ctx, d.ID)
					x.ok(err)
					audit, err := x.l0.Audit(x.ctx, store.AuditFilter{})
					x.ok(err)
					for range 20 {
						x.clock.at = x.clock.at.Add(time.Second)
						x.ok(x.l0.Sweep(x.ctx))
					}
					unchanged, err := x.l0.DossierView(x.ctx, d.ID)
					x.ok(err)
					if waiting.Wait == nil || unchanged.Wait == nil || !waiting.Wait.Since.Equal(unchanged.Wait.Since) {
						t.Fatalf("wait changed across sweeps: %+v to %+v", waiting.Wait, unchanged.Wait)
					}
					after, err := x.l0.Audit(x.ctx, store.AuditFilter{})
					x.ok(err)
					x.equal("sweeps leave the audit event count unchanged", len(after), len(audit))
				}
				x.clock.at = x.clock.at.Add(domain.IdleWaitLimit + time.Second)
				x.idle(domain.RunVerifier)
				x.idle(domain.RunVerifier)
				view, err = x.l0.DossierView(x.ctx, d.ID)
				x.ok(err)
				if len(view.Asks) != 1 {
					t.Fatalf("one supervisor waiting question wanted, got %d with wait %+v and detail %+v", len(view.Asks), view.Wait, view.Wait.Detail)
				}
				_, err = x.l0.AnswerAsk(x.ctx, x.owner, kernel.AskAnswer{AskID: view.Asks[0].ID, Option: "retry"})
				x.ok(err)
				wantBase = x.commit(base, "example.go=package example\n")
				if remote != "" {
					testGit(t, x.root, "push", remote, wantBase+":refs/heads/published")
					x.equal("local checkout before observing the push", x.main(), base)
				} else {
					testGit(t, x.root, "merge", "--ff-only", wantBase)
				}
			} else {
				x.clock.at = x.clock.at.Add(2 * time.Minute)
				x.ok(x.l0.Sweep(x.ctx))
			}
			wantResult := domain.VerificationFail
			if !regression {
				wantResult = domain.VerificationPass
			}
			if stale {
				wantResult = domain.VerificationInconclusive
			}
			// A pull without other work reports the moved branch, which queues the retry.
			retry, err := x.node.pullLease(x.ctx, kernel.PullLeaseRequest{NodeID: x.node.cfg.NodeID})
			x.ok(err)
			for retry.Leased && retry.Run.Role != domain.RunVerifier {
				x.kept = append(x.kept, retry)
				retry, err = x.node.pullLease(x.ctx, kernel.PullLeaseRequest{NodeID: x.node.cfg.NodeID})
				x.ok(err)
			}
			if !retry.Leased {
				t.Fatal("want a verifier, got no lease")
			}
			brief, err := decodeVerifyBrief(retry.Brief)
			x.ok(err)
			if len(brief.Checks) != 1 || brief.Checks[0].ID != domain.ScopedCheckID {
				t.Fatalf("retry checks = %+v", brief.Checks)
			}
			if stale {
				var payload map[string]json.RawMessage
				x.ok(json.Unmarshal([]byte(retry.Brief), &payload))
				brief.ScopedRetry.BaseOID = old
				payload["scoped_retry"], err = json.Marshal(brief.ScopedRetry)
				x.ok(err)
				raw, err := json.Marshal(payload)
				x.ok(err)
				retry.Brief = string(raw)
			}
			x.idle(domain.RunVerifier)
			receipt = x.node.executeRun(x.ctx, *retry.Run, retry)
			x.equal("retry outcome", receipt.Outcome, domain.RunSucceeded)
			if conflict {
				x.finish(retry.Run, receipt)
				x.finish(retry.Run, receipt) // A receipt replay must not send the item back again.
				view, err := x.l0.DossierView(x.ctx, d.ID)
				x.ok(err)
				x.equal("conflict sends the delivery to rework", view.Dossier.State, domain.DossierRunning)
				for _, probe := range view.ProbeResults {
					if probe.CheckID == domain.ScopedCheckID && (probe.Result == domain.VerificationFail || probe.RunID == retry.Run.ID) {
						t.Fatalf("conflict recorded a scoped verdict: %+v", probe)
					}
				}
				rows, err := x.l0.Audit(x.ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventReworkDecided}})
				x.ok(err)
				if len(rows) != 1 || rows[0].Detail.ReasonCode != "merge_conflict" || !slices.Contains(rows[0].Detail.ArtifactHashes, delivery.SHA256) {
					t.Fatalf("want one conflict rework that retains approval, got %+v", rows)
				}
				worker := x.pull(domain.RunWorker)
				for _, want := range []string{commit, wantBase, `Git reports conflicts in "example.go"`} {
					if !strings.Contains(worker.Brief, want) {
						t.Fatalf("rework brief lacks %q: %s", want, worker.Brief)
					}
				}
				return
			}
			if len(receipt.Probes) != 1 {
				t.Fatalf("retry probes = %+v", receipt.Probes)
			}
			x.equal("retry gives the scoped check a verdict", receipt.Probes[0].Result, wantResult)
			if stale {
				wantBase = base
			}
			x.equal("retry records the comparison base", receipt.Probes[0].ScopedBase, wantBase)
			x.finish(retry.Run, receipt)
			if regression {
				x.equal("regression sends the delivery to rework", x.dossier(d).State, domain.DossierRunning)
			} else if stale {
				x.clock.at = x.clock.at.Add(3 * time.Minute)
				x.idle(domain.RunVerifier)
				x.equal("delivery keeps waiting", x.dossier(d).State, domain.DossierDelivered)
				x.idle(domain.RunWorker)
			} else if red {
				x.approve(d)
				_, merge := x.merge()
				x.equal("merge outcome", merge.Outcome, domain.RunSucceeded)
				x.equal("delivery merged and confirmed", x.dossier(d).State, domain.DossierConfirmed)
			}
		})
	}
}

func TestScopedRetryFollowsRecordedLandings(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	objects, err := cas.NewLocal(cas.LocalConfig{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	x := newLedgerDrillWithCAS(t, objects)
	x.root = testRepository(t)
	old := x.main()
	base := x.commit(old, "go.mod=module example.invalid/m\n\ngo 1.24\n", "example.go=package example\nvar _ = missing\n",
		"example_test.go=package example\nimport \"testing\"\nfunc TestExample(t *testing.T) {}\n")
	testGit(t, x.root, "merge", "--ff-only", base)
	registered := testRepository(t)
	testGit(t, registered, "fetch", x.root, base)
	testGit(t, registered, "reset", "--hard", old)

	x.repo, err = x.l0.RegisterRepositoryWithOptions(x.ctx, x.owner, work.RegisterRequest{Root: registered, All: true})
	x.ok(err)
	x.ok(x.l0.Ingest(x.ctx, observer.Scan{RepoID: x.repo.ID, BaseRev: x.repo.Rev,
		Tips: []domain.GitTip{{Ref: "refs/heads/main", OID: old}},
	}))
	x.join("node-1")
	x.node = x.restart("node-1", root)
	x.node.cfg.Machine = scopedTestMachine
	x.node.worktrees = NewGitWorktreeManager(t.TempDir())
	x.node.verifier = plugin.NewCommandVerifier(root)

	d := x.create("Check affected Go packages", domain.Check{ID: "named-probe", Kind: domain.CheckProbe, Required: true, Spec: "go version"})
	commit := x.commit(base, "other.go=package example\n")
	delivery, err := plugin.PutCommit(root, commit)
	x.ok(err)
	x.finish(x.pull(domain.RunWorker).Run, kernel.RunReceipt{Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{delivery}, DeliverySHA256: &delivery.SHA256, DeliveryBases: map[domain.ID]string{x.repo.ID: base}})
	_, landed := x.merge()
	x.equal("the delivery lands on the red base", landed.Outcome, domain.RunSucceeded)
	first := x.pull(domain.RunVerifier)
	receipt := x.node.executeRun(x.ctx, *first.Run, first)
	if len(receipt.Probes) != 2 {
		t.Fatalf("initial probes = %+v", receipt.Probes)
	}
	x.equal("initial scoped verdict", receipt.Probes[1].Result, domain.VerificationInconclusive)
	x.equal("initial comparison base", receipt.Probes[1].ScopedBase, base)
	x.finish(first.Run, receipt)
	assertNoVerifier := func() {
		t.Helper()
		x.ok(x.db.View(x.ctx, func(r store.Reader) error {
			runs, err := r.ActiveRuns(x.ctx)
			for _, run := range runs {
				if run.Role == domain.RunVerifier {
					t.Fatalf("unexpected verifier queued for an unchanged branch: %s", run.ID)
				}
			}
			return err
		}))
	}
	review := x.pull(domain.RunReviewer)
	x.equal("review item", *review.Run.DossierID, d.ID)

	// Its own landing moved the branch too. The branch then holds the delivery, so each retry
	// compares with the commit the delivery was written on.
	for _, landing := range []struct {
		file string
		want domain.VerificationResult
	}{
		{"", domain.VerificationInconclusive},
		{"docs/guide.md=An unrelated landing\n", domain.VerificationInconclusive},
		{"example.go=package example\n", domain.VerificationPass},
	} {
		x.clock.at = x.clock.at.Add(time.Second)
		if landing.file != "" {
			x.landChange(landing.file)
		}
		tip := x.main()
		x.equal("registered branch", testGit(t, registered, "rev-parse", "HEAD"), old)
		x.ok(x.db.View(x.ctx, func(r store.Reader) error {
			runs, err := r.ActiveRuns(x.ctx)
			verifiers := 0
			for _, run := range runs {
				if run.Role == domain.RunVerifier && run.LeasedAt == nil {
					verifiers++
				}
			}
			x.equal("landing queues one verifier before any scan or sweep", verifiers, 1)
			return err
		}))
		retry := x.pull(domain.RunVerifier)
		x.equal("retry item", *retry.Run.DossierID, d.ID)
		brief, err := decodeVerifyBrief(retry.Brief)
		x.ok(err)
		if len(brief.Checks) != 1 || brief.Checks[0].ID != domain.ScopedCheckID ||
			brief.ScopedRetry == nil || brief.ScopedRetry.BaseOID != tip {
			t.Fatalf("retry brief = %s, want only the scoped check against %s", retry.Brief, tip)
		}
		receipt = x.node.executeRun(x.ctx, *retry.Run, retry)
		if len(receipt.Probes) != 1 {
			t.Fatalf("retry probes = %+v", receipt.Probes)
		}
		if got := receipt.Probes[0]; got.Result != landing.want {
			body, _ := objects.Get(x.ctx, got.EvidenceSHA256)
			t.Fatalf("retry verdict = %s, want %s: %s", got.Result, landing.want, body)
		}
		x.equal("retry comparison base", receipt.Probes[0].ScopedBase, tip)
		x.finish(retry.Run, receipt)
		assertNoVerifier()
		x.equal("delivery still in review", x.dossier(d).State, domain.DossierDelivered)
	}
}

// landChange lands file through an item of its own.
func (x *externalDrill) landChange(file string) {
	x.t.Helper()
	x.create("Land a change on the target branch")
	artifact, err := plugin.PutCommit(x.node.cfg.CASRoot, x.commit(x.main(), file))
	x.ok(err)
	x.finish(x.pull(domain.RunWorker).Run, kernel.RunReceipt{Outcome: domain.RunSucceeded,
		Artifacts: []domain.Artifact{artifact}, DeliverySHA256: &artifact.SHA256})
	_, merged := x.merge()
	x.equal("landing outcome", merged.Outcome, domain.RunSucceeded)
}
