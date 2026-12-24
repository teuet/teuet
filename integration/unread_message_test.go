package integration

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/testutil"
)

// TestUnreadMessageHoldsDelivery covers SPEC §2.7 for a runtime without inject: a message sent
// while a run works on the item changes what lands, whichever run that is.
func TestUnreadMessageHoldsDelivery(t *testing.T) {
	t.Parallel()
	const forReviewer = "For the reviewer: count the lines"
	for _, tc := range []struct {
		name   string
		during domain.RunRole
		author domain.Principal
		notes  []string
		again  bool // one more worker round
	}{
		{"worker", domain.RunWorker, owner, []string{"print 1 to 7, not 1 to 5"}, true},
		{"two messages", domain.RunWorker, owner, []string{"print 1 to 7, not 1 to 5", "one number per line"}, true},
		{"review", domain.RunReviewer, owner, []string{"print 1 to 7, not 1 to 5"}, true},
		{"check", domain.RunVerifier, owner, []string{"print 1 to 7, not 1 to 5"}, true},
		{"merge", domain.RunMerge, owner, []string{"print 1 to 7, not 1 to 5"}, true},
		{"reviewer not started", domain.RunWorker, owner, []string{forReviewer}, false},
		{"reviewer started", domain.RunReviewer, owner, []string{forReviewer}, true},
		{"remark during the work", domain.RunWorker, domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}, []string{"print more"}, false},
		{"remark during the review", domain.RunReviewer, domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}, []string{"print more"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFleet(t)
			f.setCap(1000)
			g, _, first := protectableRepo(t)
			g.run("checkout", "-q", "fleet/m1-delivery")
			check(t, os.WriteFile(filepath.Join(g.root, "delivery.txt"), []byte("1 to 7\n"), 0o600))
			g.run("commit", "-qam", "print 1 to 7")
			second := g.run("rev-parse", "HEAD")
			g.run("checkout", "-q", "main")
			repo := f.registerRepo(g)
			node := f.registerNode("node-1", []domain.ID{repo.ID})
			f.reportProbe(node.ID, "pool", 8, true, "", nil)
			f.heartbeat(node.ID, nil)
			d := f.openDossier("Print numbers", []domain.Check{{ID: "probe-1", Kind: domain.CheckProbe, Spec: "true", Required: true}},
				[]domain.RepoTarget{{RepoID: repo.ID}}, nil)

			say := func(author domain.Principal, note string) error {
				_, err := f.l0.ApplySteer(f.ctx(), author, steer.Request{
					DossierID: d.ID, Kind: domain.SteerAppendOnly, Scope: domain.SteerInfo, Live: true,
					Payload: domain.SteerPayload{Note: &note},
				})
				return err
			}
			pass := func(run domain.Run) {
				evidence := fixtureArtifact(domain.ArtifactAcceptanceReceipt, "pass "+string(run.ID))
				f.succeed(node.ID, run, []domain.Artifact{evidence}, nil, []kernel.ProbeEvidence{{
					DeliverySHA256: f.dossier(d.ID).Delivery.ArtifactSHA256, CheckID: "probe-1",
					EvidenceSHA256: evidence.SHA256, Result: domain.VerificationPass}}, 0)
			}
			said := false
			tip, workers, reviewBrief := first, 0, ""
			var mergeRun domain.Run
			for mergeRun.ID == "" {
				f.sweep()
				res := f.pull(node.ID)
				if !res.Leased {
					t.Fatalf("nothing to lease in state %+v", f.dossier(d.ID))
				}
				run := *res.Run
				if run.Role == domain.RunWorker {
					if workers++; workers == 2 {
						tip = second
						equal(t, "same session", run.SessionID, "alice-session")
						for _, note := range tc.notes {
							equal(t, "message in the brief and the resumed session", strings.Contains(res.Brief, note) && strings.Contains(run.ResumeBriefDelta, note), true)
						}
					}
				}
				if run.Role == tc.during && !said {
					said = true
					for _, note := range tc.notes {
						check(t, say(tc.author, note))
					}
					if run.Role != domain.RunWorker && tc.again {
						equal(t, "delivery taken back", f.dossier(d.ID).State, domain.DossierRunning)
						continue // the run has lost its lease
					}
				}
				switch run.Role {
				case domain.RunWorker:
					art, err := plugin.PutCommit(t.TempDir(), tip)
					check(t, err)
					f.receipt(node.ID, run, kernel.RunReceipt{Outcome: domain.RunSucceeded, SessionID: "alice-session", ContextTokens: new(int64(1000)),
						Artifacts: []domain.Artifact{art}, DeliverySHA256: &art.SHA256})
				case domain.RunReviewer:
					reviewBrief = res.Brief
					f.approveReview(node.ID, run, f.dossier(d.ID).Delivery.ArtifactSHA256, nil)
				case domain.RunVerifier:
					pass(run)
				case domain.RunMerge:
					mergeRun = run
				}
			}
			want, content := 1, "delivered\n"
			if tc.again {
				want, content = 2, "1 to 7\n"
			}
			equal(t, "worker rounds", workers, want)
			if tc.name == "reviewer not started" {
				equal(t, "message in the reviewer's brief", strings.Contains(reviewBrief, forReviewer), true)
			}

			_, err := f.runner(node.ID).Execute(f.leaseContext(mergeRun), g.root, mergeRun.ID, mergeRun.LeaseEpoch, "", mergeCandidate(d, mergeRun, tip))
			check(t, err)
			landed, err := os.ReadFile(filepath.Join(g.root, "delivery.txt"))
			check(t, err)
			equal(t, "what landed", string(landed), content)

			closed := func(when string) {
				t.Helper()
				if err := say(owner, "print 1 to 9"); err == nil || !strings.Contains(err.Error(), "closed") || !strings.Contains(err.Error(), "teuet reopen") {
					t.Fatalf("message %s: %v, want an answer that names teuet reopen", when, err)
				}
			}
			closed("before the merge receipt")
			f.succeed(node.ID, mergeRun, nil, nil, nil, 0)
			verifier, _ := f.pullRole(node.ID, domain.RunVerifier)
			pass(verifier)
			equal(t, "state", f.dossier(d.ID).State, domain.DossierConfirmed)
			closed("after the landing")
			check(t, say(domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}, "a remark is still kept"))
		})
	}
}

// TestUnreadMessageKeepsUnchangedBundle: a message that changes nothing lets the worker deliver
// the same bundle again.
func TestUnreadMessageKeepsUnchangedBundle(t *testing.T) {
	t.Parallel()
	f := newFleet(t)
	f.setCap(1000)
	node := f.registerNode("node-1", nil)
	f.reportProbe(node.ID, "pool", 8, true, "", nil)
	f.heartbeat(node.ID, nil)
	d := f.openDossier("Write a note", nil, nil, nil)
	f.sweep()
	worker, _ := f.pullRole(node.ID, domain.RunWorker)
	note := "thanks, this is what I need"
	_, err := f.l0.ApplySteer(f.ctx(), owner, steer.Request{DossierID: d.ID, Kind: domain.SteerAppendOnly,
		Scope: domain.SteerInfo, Live: true, Payload: domain.SteerPayload{Note: &note}})
	check(t, err)
	artifacts, files := testutil.Bundle(t, "the note")
	for range 2 {
		f.receipt(node.ID, worker, kernel.RunReceipt{Outcome: domain.RunSucceeded, Artifacts: artifacts,
			DeliverySHA256: &artifacts[0].SHA256, BundleFiles: files, ChangedPaths: []string{files[0].Path}})
		if f.dossier(d.ID).State == domain.DossierRunning {
			worker, _ = f.pullRole(node.ID, domain.RunWorker)
		}
	}
	equal(t, "delivered", f.dossier(d.ID).State, domain.DossierDelivered)
	f.pullRole(node.ID, domain.RunReviewer)
}

// lostRuns are the ways a run ends before its runtime has read the brief.
var lostRuns = []struct {
	name string
	end  func(*fleet, domain.ID, domain.Run)
}{
	{"lease expired", func(f *fleet, _ domain.ID, run domain.Run) {
		f.clock.at = run.LeaseExpiresAt.Add(time.Second)
	}},
	{"start failed", func(f *fleet, node domain.ID, run domain.Run) {
		f.receipt(node, run, kernel.RunReceipt{Outcome: domain.RunFailed, ErrorClass: "environment", ErrorMessage: "node restarted"})
		f.advance(time.Hour)
	}},
}

// TestUnreadMessageSurvivesLostRun: a continuation that ends before its runtime has read the message
// leaves the message to its replacement, which starts a new session, since nobody knows the size of
// the old one, and changes what lands.
func TestUnreadMessageSurvivesLostRun(t *testing.T) {
	t.Parallel()
	for _, tc := range lostRuns {
		t.Run(tc.name, func(t *testing.T) {
			f := newFleet(t)
			f.setCap(1000)
			g, _, first := protectableRepo(t)
			g.run("checkout", "-q", "fleet/m1-delivery")
			check(t, os.WriteFile(filepath.Join(g.root, "delivery.txt"), []byte("1 to 7\n"), 0o600))
			g.run("commit", "-qam", "print 1 to 7")
			second := g.run("rev-parse", "HEAD")
			g.run("checkout", "-q", "main")
			repo := f.registerRepo(g)
			node := f.registerNode("node-1", []domain.ID{repo.ID})
			ready := func() {
				f.heartbeat(node.ID, nil)
				f.reportProbe(node.ID, "pool", 8, true, "", nil)
				f.sweep()
			}
			ready()
			d := f.openDossier("Print numbers", nil, []domain.RepoTarget{{RepoID: repo.ID}}, nil)
			f.sweep()
			deliver := func(run domain.Run, tip string) {
				art, err := plugin.PutCommit(t.TempDir(), tip)
				check(t, err)
				f.receipt(node.ID, run, kernel.RunReceipt{Outcome: domain.RunSucceeded, SessionID: "alice-session", ContextTokens: new(int64(1000)),
					Artifacts: []domain.Artifact{art}, DeliverySHA256: &art.SHA256})
			}
			run, _ := f.pullRole(node.ID, domain.RunWorker)
			f.advance(time.Second) // a lease is told apart by its time
			note := "print 1 to 7, not 1 to 5"
			_, err := f.l0.ApplySteer(f.ctx(), owner, steer.Request{DossierID: d.ID, Kind: domain.SteerAppendOnly,
				Scope: domain.SteerInfo, Live: true, Payload: domain.SteerPayload{Note: &note}})
			check(t, err)
			deliver(run, first)
			lost, _ := f.pullRole(node.ID, domain.RunWorker)
			tc.end(f, node.ID, lost)
			ready()

			next := f.pull(node.ID)
			run = *next.Run
			equal(t, "a new run", run.Role == domain.RunWorker && run.ID != lost.ID, true)
			equal(t, "new session", run.SessionID, "")
			equal(t, "message in the brief", strings.Contains(next.Brief, note), true)
			f.advance(time.Second)
			deliver(run, second)
			reviewer, _ := f.pullRole(node.ID, domain.RunReviewer)
			f.approveReview(node.ID, reviewer, f.dossier(d.ID).Delivery.ArtifactSHA256, nil)
			mergeRun, _ := f.pullRole(node.ID, domain.RunMerge)
			_, err = f.runner(node.ID).Execute(f.leaseContext(mergeRun), g.root, mergeRun.ID, mergeRun.LeaseEpoch, "", mergeCandidate(d, mergeRun, second))
			check(t, err)
			landed, err := os.ReadFile(filepath.Join(g.root, "delivery.txt"))
			check(t, err)
			equal(t, "what landed", string(landed), "1 to 7\n")
		})
	}
}

// TestUnreadMessageSurvivesLostReviewer: a message for the reviewer reaches the replacement of a
// reviewer that never read it, before the approval leads to a merge and without a worker round.
func TestUnreadMessageSurvivesLostReviewer(t *testing.T) {
	t.Parallel()
	for _, tc := range lostRuns {
		t.Run(tc.name, func(t *testing.T) {
			f := newFleet(t)
			f.setCap(1000)
			g, _, tip := protectableRepo(t)
			repo := f.registerRepo(g)
			node := f.registerNode("node-1", []domain.ID{repo.ID})
			ready := func() {
				f.heartbeat(node.ID, nil)
				f.reportProbe(node.ID, "pool", 8, true, "", nil)
				f.sweep()
			}
			ready()
			d := f.openDossier("Print numbers", nil, []domain.RepoTarget{{RepoID: repo.ID}}, nil)
			f.sweep()
			worker, _ := f.pullRole(node.ID, domain.RunWorker)
			f.advance(time.Second)
			note := "For the reviewer: count the lines"
			_, err := f.l0.ApplySteer(f.ctx(), owner, steer.Request{DossierID: d.ID, Kind: domain.SteerAppendOnly,
				Scope: domain.SteerInfo, Live: true, Payload: domain.SteerPayload{Note: &note}})
			check(t, err)
			art, err := plugin.PutCommit(t.TempDir(), tip)
			check(t, err)
			f.succeed(node.ID, worker, []domain.Artifact{art}, &art.SHA256, nil, 0)
			lost := f.pull(node.ID)
			equal(t, "first run after the delivery", lost.Run.Role, domain.RunReviewer)
			equal(t, "message in the first brief", strings.Contains(lost.Brief, note), true)
			tc.end(f, node.ID, *lost.Run)
			ready()

			next := f.pull(node.ID)
			equal(t, "replacement", next.Run.Role, domain.RunReviewer)
			equal(t, "message in the replacement's brief", strings.Contains(next.Brief, note), true)
			f.approveReview(node.ID, *next.Run, art.SHA256, nil)
			f.pullRole(node.ID, domain.RunMerge)
		})
	}
}
