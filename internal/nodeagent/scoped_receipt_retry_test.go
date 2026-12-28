package nodeagent

import (
	"context"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/observer"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/work"
)

func TestUndeclaredScopedRetryFromReceipt(t *testing.T) {
	for _, name := range []string{"red base", "regression against repaired base", "inherited red base", "conflict with repaired base", "other inconclusive"} {
		t.Run(name, func(t *testing.T) {
			red := name != "other inconclusive"
			regression := name == "regression against repaired base"
			inherited := name == "inherited red base"
			conflict := name == "conflict with repaired base"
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
			base := x.commit(x.main(), "go.mod=module example.invalid/m\n\ngo 1.24\n", "example.go="+baseFile)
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
			observe(base)
			x.join("node-1")
			x.node = x.restart("node-1", root)
			x.node.worktrees = NewGitWorktreeManager(t.TempDir())
			commandVerifier := plugin.NewCommandVerifier(root)
			round := 0
			x.node.verifier = verifyFunc(func(ctx context.Context, req plugin.VerifyRequest) (plugin.VerifyResult, error) {
				if !red && round == 0 && req.Check.ID == domain.ScopedCheckID {
					req.Unavailable = "node cannot run the Go command"
				}
				return commandVerifier.Verify(ctx, req)
			})
			d := x.create("Check affected Go packages", domain.Check{ID: "named-probe", Kind: domain.CheckProbe, Required: true, Spec: "go version"})
			t.Setenv("TEST_SCOPED_RETRY_FAILURE", "1")
			files := []string{`example_test.go=package example
import ("os"; "testing")
func TestExample(t *testing.T) {
	if os.Getenv("TEST_SCOPED_RETRY_FAILURE") != "" {
		t.Fatal("example failure")
	}
}
`}
			switch {
			case inherited:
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
				x.clock.at = x.clock.at.Add(audit.IdleDeliveredAfter)
				x.idle(domain.RunVerifier)
				x.idle(domain.RunVerifier)
				alerts := 0
				x.ok(x.db.View(x.ctx, func(r store.Reader) error {
					all, err := r.Alerts(x.ctx, nil)
					for _, a := range all {
						if a.Kind == domain.AlertIdleWait {
							alerts++
						}
					}
					return err
				}))
				x.equal("one supervisor waiting notice", alerts, 1)
				wantBase = x.commit(base, "example.go=package example\n")
				testGit(t, x.root, "merge", "--ff-only", wantBase)
				observe(wantBase)
			} else {
				x.clock.at = x.clock.at.Add(2 * time.Minute)
				x.ok(x.l0.Sweep(x.ctx))
			}
			wantResult := domain.VerificationFail
			if !regression {
				t.Setenv("TEST_SCOPED_RETRY_FAILURE", "")
				wantResult = domain.VerificationPass
			}
			if conflict {
				wantResult = domain.VerificationInconclusive
			}
			retry := x.pull(domain.RunVerifier)
			brief, err := decodeVerifyBrief(retry.Brief)
			x.ok(err)
			if len(brief.Checks) != 1 || brief.Checks[0].ID != domain.ScopedCheckID {
				t.Fatalf("retry checks = %+v", brief.Checks)
			}
			x.idle(domain.RunVerifier)
			receipt = x.node.executeRun(x.ctx, *retry.Run, retry)
			x.equal("retry outcome", receipt.Outcome, domain.RunSucceeded)
			if len(receipt.Probes) != 1 {
				t.Fatalf("retry probes = %+v", receipt.Probes)
			}
			x.equal("retry gives the scoped check a verdict", receipt.Probes[0].Result, wantResult)
			x.equal("retry records the comparison base", receipt.Probes[0].ScopedBase, wantBase)
			x.finish(retry.Run, receipt)
			if regression {
				x.equal("regression sends the delivery to rework", x.dossier(d).State, domain.DossierRunning)
			} else if conflict {
				x.clock.at = x.clock.at.Add(3 * time.Minute)
				x.idle(domain.RunVerifier)
				x.equal("conflicting delivery keeps waiting", x.dossier(d).State, domain.DossierDelivered)
			} else if red {
				x.approve(d)
				_, merge := x.merge()
				x.equal("merge outcome", merge.Outcome, domain.RunSucceeded)
				x.equal("delivery merged and confirmed", x.dossier(d).State, domain.DossierConfirmed)
			}
		})
	}
}
