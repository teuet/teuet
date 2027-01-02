package integration

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/observer"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil"
	"github.com/teuet/teuet/internal/work"
)

// TestUnreadMessageHoldsDelivery covers SPEC §2.7 for a runtime without inject: a message sent
// while a run works on the item changes what lands, whichever run that is.
func TestSayDuringDeliveryPipeline(t *testing.T) {
	t.Parallel()
	const forReviewer = "For the reviewer: count the lines"
	const forNextReviewer = "For the reviewer: check the final newline"
	for _, tc := range []struct {
		name   string
		during domain.RunRole
		author domain.Principal
		notes  []string
		again  bool // one more worker round
	}{
		{"late note", domain.RunMerge, owner, []string{"The announcement is ready"}, false},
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
			repo := f.registerRepo(g)
			node := f.registerNode("node-1", []domain.ID{repo.ID})
			f.reportProbe(node.ID, "pool", 8, true, "", nil)
			f.heartbeat(node.ID, nil)
			d := f.openDossier("Print numbers", []domain.Check{{ID: "probe-1", Kind: domain.CheckProbe, Spec: "true", Required: true}},
				[]domain.RepoTarget{{RepoID: repo.ID}}, nil)

			say := func(author domain.Principal, note string, rework bool) error {
				_, err := f.l0.ApplySteer(f.ctx(), author, steer.Request{
					DossierID: d.ID, Kind: domain.SteerAppendOnly, Scope: domain.SteerInfo, Live: true,
					Payload: domain.SteerPayload{Note: &note, Rework: rework},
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
			for step := 0; f.dossier(d.ID).State != domain.DossierConfirmed; step++ {
				if step == 20 {
					t.Fatalf("the item does not finish: %+v", f.dossier(d.ID))
				}
				f.sweep()
				res := f.pull(node.ID)
				if !res.Leased {
					t.Fatalf("nothing to lease in state %+v", f.dossier(d.ID))
				}
				run := *res.Run
				if run.Role == domain.RunWorker {
					if workers++; workers == 2 {
						// The writer goes on at the tip of main, which may hold its first commit.
						g.run("checkout", "-q", "-B", "fleet/m1-delivery")
						check(t, os.WriteFile(filepath.Join(g.root, "delivery.txt"), []byte("1 to 7\n"), 0o600))
						g.run("add", "delivery.txt")
						g.run("commit", "-qm", "print 1 to 7")
						tip = g.run("rev-parse", "HEAD")
						g.run("checkout", "-q", "main")
						equal(t, "same session", run.SessionID, "alice-session")
						for _, note := range tc.notes {
							equal(t, "message in the brief and the resumed session", strings.Contains(res.Brief, note) && strings.Contains(run.ResumeBriefDelta, note), true)
						}
						if tc.name == "reviewer started" {
							equal(t, "next reviewer note in the worker brief or session", strings.Contains(res.Brief, forNextReviewer) || strings.Contains(run.ResumeBriefDelta, forNextReviewer), false)
						}
					}
				}
				if run.Role == tc.during && !said {
					said = true
					for _, note := range tc.notes {
						check(t, say(tc.author, note, tc.again && tc.during != domain.RunWorker))
					}
					if run.Role != domain.RunWorker && tc.again {
						equal(t, "delivery taken back", f.dossier(d.ID).State, domain.DossierRunning)
						if tc.name == "reviewer started" {
							check(t, say(tc.author, forNextReviewer, false))
						}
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
					// Main moves on after each delivery.
					g.commit("advance main past "+string(run.ID), "-c", "core.hooksPath="+os.DevNull)
					landing := mergeCandidate(f.dossier(d.ID), run, tip)
					landing.OperationTarget = decodeJSON[struct{ OperationTarget string }](t, []byte(res.Brief)).OperationTarget // a later delivery is a publication of its own
					landed, err := f.runner(node.ID).Execute(f.leaseContext(run), g.root, run.ID, run.LeaseEpoch, "", landing)
					check(t, err)
					equal(t, fmt.Sprintf("landing %+v", landed), landed.State, domain.SideEffectCommitted)
					f.succeed(node.ID, run, nil, nil, nil, 0)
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
			if tc.name == "reviewer started" {
				equal(t, "message in the next reviewer's brief", strings.Contains(reviewBrief, forNextReviewer), true)
			}

			landed, err := os.ReadFile(filepath.Join(g.root, "delivery.txt"))
			check(t, err)
			equal(t, "what landed", string(landed), content)

			closed := func(when string) {
				t.Helper()
				if err := say(owner, "print 1 to 9", true); err == nil || !strings.Contains(err.Error(), "closed") || !strings.Contains(err.Error(), "teuet reopen") {
					t.Fatalf("message %s: %v, want an answer that names teuet reopen", when, err)
				}
			}
			closed("after the confirmation")
			check(t, say(owner, "The result was announced", false))
			check(t, say(domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}, "a remark is still kept", false))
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
	worker := f.pullRole(node.ID, domain.RunWorker)
	note := "thanks, this is what I need"
	_, err := f.l0.ApplySteer(f.ctx(), owner, steer.Request{DossierID: d.ID, Kind: domain.SteerAppendOnly,
		Scope: domain.SteerInfo, Live: true, Payload: domain.SteerPayload{Note: &note, Rework: true}})
	check(t, err)
	artifacts, files := testutil.Bundle(t, "the note")
	f.receipt(node.ID, worker, kernel.RunReceipt{Outcome: domain.RunSucceeded, Artifacts: artifacts,
		DeliverySHA256: &artifacts[0].SHA256, BundleFiles: files, ChangedPaths: []string{files[0].Path}})
	worker = f.pullRole(node.ID, domain.RunWorker)
	f.receipt(node.ID, worker, kernel.RunReceipt{Outcome: domain.RunFailed, ErrorClass: "failure",
		UnchangedDelivery: artifacts[0].SHA256, ErrorMessage: domain.NoCommitMessage + ": The note stands."})
	equal(t, "delivered", f.dossier(d.ID).State, domain.DossierDelivered)
	f.pullRole(node.ID, domain.RunReviewer)
}

// lostRuns are the ways a run ends before its runtime has read the brief.
var lostRuns = []struct {
	name string
	end  func(*fleet, domain.ID, domain.Run)
}{
	{"lease expired", func(f *fleet, _ domain.ID, run domain.Run) {
		f.sweep()
		f.advanceWithSweeps(run.LeaseExpiresAt.Add(time.Second))
	}},
	{"start failed", func(f *fleet, node domain.ID, run domain.Run) {
		f.receipt(node, run, kernel.RunReceipt{Outcome: domain.RunFailed, ErrorClass: "environment", ErrorMessage: "node restarted"})
		f.advanceWithSweeps(f.clock.at.Add(domain.IdleWaitLimit - time.Second))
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
			run := f.pullRole(node.ID, domain.RunWorker)
			f.advance(time.Second) // a lease is told apart by its time
			note := "print 1 to 7, not 1 to 5"
			_, err := f.l0.ApplySteer(f.ctx(), owner, steer.Request{DossierID: d.ID, Kind: domain.SteerAppendOnly,
				Scope: domain.SteerInfo, Live: true, Payload: domain.SteerPayload{Note: &note, Rework: true}})
			check(t, err)
			deliver(run, first)
			lost := f.pullRole(node.ID, domain.RunWorker)
			tc.end(f, node.ID, lost)
			ready()

			next := f.pull(node.ID)
			run = *next.Run
			equal(t, "a new run", run.Role == domain.RunWorker && run.ID != lost.ID, true)
			equal(t, "new session", run.SessionID, "")
			equal(t, "message in the brief", strings.Contains(next.Brief, note), true)
			f.advance(time.Second)
			deliver(run, second)
			reviewer := f.pullRole(node.ID, domain.RunReviewer)
			f.approveReview(node.ID, reviewer, f.dossier(d.ID).Delivery.ArtifactSHA256, nil)
			mergeRun := f.pullRole(node.ID, domain.RunMerge)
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
			worker := f.pullRole(node.ID, domain.RunWorker)
			f.advance(time.Second)
			note := "For the reviewer: count the lines"
			_, err := f.l0.ApplySteer(f.ctx(), owner, steer.Request{DossierID: d.ID, Kind: domain.SteerAppendOnly,
				Scope: domain.SteerInfo, Live: true, Payload: domain.SteerPayload{Note: &note}})
			check(t, err)
			art, err := plugin.PutCommit(t.TempDir(), tip)
			check(t, err)
			f.succeed(node.ID, worker, []domain.Artifact{art}, &art.SHA256, nil, 0)
			lost := f.pullOnlyRole(node.ID, domain.RunReviewer)
			equal(t, "message in the first brief", strings.Contains(lost.Brief, note), true)
			tc.end(f, node.ID, *lost.Run)
			ready()

			next := f.pullOnlyRole(node.ID, domain.RunReviewer)
			equal(t, "message in the replacement's brief", strings.Contains(next.Brief, note), true)
			f.approveReview(node.ID, *next.Run, art.SHA256, nil)
			f.pullRole(node.ID, domain.RunMerge)
		})
	}
}

func TestUnreadMessageRedeliversSameCommit(t *testing.T) {
	t.Parallel()
	for _, afterReview := range []bool{false, true} {
		t.Run(fmt.Sprintf("review complete=%t", afterReview), func(t *testing.T) {
			f := newFleet(t)
			f.setCap(1000)
			g := newGitRepo(t)
			g.commit("base")
			repo := f.registerRepo(g)
			node := f.registerNode("node-alice", []domain.ID{repo.ID})
			f.reportProbe(node.ID, "pool-1", 99, true, "", nil)
			f.heartbeat(node.ID, nil)
			count := filepath.Join(t.TempDir(), "runs")
			tier := domain.ComplexityM
			acceptance := []domain.Check{{ID: "probe", Kind: domain.CheckProbe, Required: true,
				Spec: fmt.Sprintf("test -f delivery.txt && echo pass >> %q", count)}}
			if afterReview { // alice keeps the landed and checked delivery open
				acceptance = append(acceptance, domain.Check{ID: "human", Kind: domain.CheckHuman, Required: true, Spec: "alice accepts the result"})
			}
			d, err := f.l0.CreateDossier(f.ctx(), owner, domain.DossierDraft{
				KRID: f.kr(), Owner: owner.ID, ComplexityTier: &tier,
				RepoTargets: []domain.RepoTarget{{RepoID: repo.ID}},
				Intent:      domain.IntentDraft{Goal: "Write the result", Acceptance: acceptance},
			})
			check(t, err)
			const note = "Check whether the result needs a change after all"
			var tip, tree string
			rt := &scriptRuntime{handler: func(ctx context.Context, req plugin.StartRequest, _ bool, emit func(plugin.Event) error) error {
				output := "The result stands."
				switch domain.RunRole(req.Env["TEUET_RUN_ROLE"]) {
				case domain.RunWorker:
					work := gitRepo{t: t, root: req.CWD}
					if tip == "" {
						check(t, runSh(ctx, req.CWD, "echo result > delivery.txt && git add delivery.txt && git commit -qm 'write result'"))
						tip = work.run("rev-parse", "HEAD")
						tree = work.run("rev-parse", "HEAD^{tree}")
					} else {
						equal(t, "worker receives the message", strings.Contains(req.Prompt, note), true)
						equal(t, "worktree contains the earlier result", work.run("rev-parse", "HEAD^{tree}"), tree)
					}
					check(t, emit(plugin.Event{SessionID: "alice-session"}))
					check(t, emit(plugin.Event{Usage: &plugin.Usage{Context: new(int64(1000))}}))
				case domain.RunReviewer:
					output = "Checked delivery.txt:1.\nReview-Disposition: approve"
				default:
					return fmt.Errorf("unexpected role %q", req.Env["TEUET_RUN_ROLE"])
				}
				check(t, emit(plugin.Event{Output: output}))
				return emit(plugin.Event{Exit: &plugin.ExitEvent{}})
			}}
			ag := newTransferAgent(t, f, node.ID, map[domain.ID]string{repo.ID: g.root}, rt)
			step := func() {
				t.Helper()
				f.advance(time.Second)
				f.sweep()
				worked, err := ag.RunOnce(f.ctx())
				check(t, err)
				equal(t, "node ran", worked, true)
			}
			step()
			first := f.dossier(d.ID)
			equal(t, "first delivery", first.State, domain.DossierDelivered)
			if afterReview {
				step()
				step()
				step()
				equal(t, "landed already", g.run("rev-parse", "main"), tip)
				checks, err := os.ReadFile(count)
				check(t, err)
				equal(t, "one check already passed", string(checks), "pass\n")
				equal(t, "review already passed", len(rt.callsOf(domain.RunReviewer)), 1)
			}
			_, err = f.l0.ApplySteer(f.ctx(), owner, steer.Request{
				DossierID: d.ID, Scope: domain.SteerInfo, Kind: domain.SteerAppendOnly, Live: true,
				Payload: domain.SteerPayload{Note: new(note), Rework: true},
			})
			check(t, err)
			equal(t, "delivery taken back", f.dossier(d.ID).State, domain.DossierRunning)
			f.restart()
			if !afterReview {
				ag = newTransferAgent(t, f, node.ID, map[domain.ID]string{repo.ID: g.root}, rt)
			}
			step()
			again := f.dossier(d.ID)
			equal(t, "delivered again", again.State, domain.DossierDelivered)
			equal(t, "same delivery record", *again.Delivery, *first.Delivery)
			equal(t, "attempt count", len(again.Attempts), len(first.Attempts)+1)
			equal(t, "unchanged answer does not spend rework budget", again.Attempts[len(again.Attempts)-1].CountsAgainstBudget, false)
			if afterReview {
				_, err = f.l0.RecordVerdict(f.ctx(), owner, approval(again, "alice-accepts"))
				check(t, err)
			}
			for range 4 {
				if f.dossier(d.ID).State == domain.DossierConfirmed {
					break
				}
				step()
			}
			equal(t, "confirmed", f.dossier(d.ID).State, domain.DossierConfirmed)
			equal(t, "the original commit landed", g.run("rev-parse", "main"), tip)
			equal(t, "worker invocations", len(rt.workerCalls()), 2)
			equal(t, "review invocations", len(rt.callsOf(domain.RunReviewer)), 1)
			checks, err := os.ReadFile(count)
			check(t, err)
			equal(t, "check executions", string(checks), "pass\n")
			for _, run := range f.runs(d.ID) {
				if run.Role == domain.RunWorker {
					equal(t, "worker outcome", *run.Outcome, domain.RunSucceeded)
				}
			}
		})
	}
}

func TestUnreadMessageRedeliversSameBundle(t *testing.T) {
	t.Parallel()
	f := newFleet(t)
	f.setCap(1000)
	node := f.registerNode("node-alice", nil)
	f.reportProbe(node.ID, "pool-1", 99, true, "", nil)
	f.heartbeat(node.ID, nil)
	count := filepath.Join(t.TempDir(), "runs")
	tier := domain.ComplexityM
	d, err := f.l0.CreateDossier(f.ctx(), owner, domain.DossierDraft{
		KRID: f.kr(), Owner: owner.ID, ComplexityTier: &tier,
		Intent: domain.IntentDraft{Goal: "Write the report", Acceptance: []domain.Check{{
			ID: "probe", Kind: domain.CheckProbe, Required: true,
			Spec: fmt.Sprintf("test -f report.txt && echo pass >> %q", count),
		}}},
	})
	check(t, err)
	const note = "Check whether the report needs a change after all"
	wrote := false
	rt := &scriptRuntime{handler: func(ctx context.Context, req plugin.StartRequest, _ bool, emit func(plugin.Event) error) error {
		output := "The report stands."
		switch domain.RunRole(req.Env["TEUET_RUN_ROLE"]) {
		case domain.RunWorker:
			outFile := filepath.Join(req.Env["TEUET_OUTPUT_DIR"], "report.txt")
			if !wrote {
				check(t, os.WriteFile(outFile, []byte("report\n"), 0o600))
				wrote = true
			} else {
				equal(t, "worker receives the message", strings.Contains(req.Prompt, note), true)
				data, err := os.ReadFile(outFile)
				check(t, err)
				equal(t, "output retains earlier bundle", string(data), "report\n")
			}
			check(t, emit(plugin.Event{SessionID: "alice-session"}))
			check(t, emit(plugin.Event{Usage: &plugin.Usage{Context: new(int64(1000))}}))
		case domain.RunReviewer:
			t.Cleanup(func() { _ = os.Chmod(req.CWD, 0o700) })
			output = "Checked report.txt:1.\nReview-Disposition: approve"
		default:
			return fmt.Errorf("unexpected role %q", req.Env["TEUET_RUN_ROLE"])
		}
		check(t, emit(plugin.Event{Output: output}))
		return emit(plugin.Event{Exit: &plugin.ExitEvent{}})
	}}
	ag := newTransferAgent(t, f, node.ID, nil, rt)
	step := func() {
		t.Helper()
		f.advance(time.Second)
		f.sweep()
		worked, err := ag.RunOnce(f.ctx())
		check(t, err)
		equal(t, "node ran", worked, true)
	}
	step()
	first := f.dossier(d.ID)
	equal(t, "first delivery", first.State, domain.DossierDelivered)
	_, err = f.l0.ApplySteer(f.ctx(), owner, steer.Request{
		DossierID: d.ID, Scope: domain.SteerInfo, Kind: domain.SteerAppendOnly, Live: true,
		Payload: domain.SteerPayload{Note: new(note), Rework: true},
	})
	check(t, err)
	equal(t, "delivery taken back", f.dossier(d.ID).State, domain.DossierRunning)
	step()
	again := f.dossier(d.ID)
	equal(t, "delivered again", again.State, domain.DossierDelivered)
	equal(t, "same delivery record", *again.Delivery, *first.Delivery)
	equal(t, "attempt count", len(again.Attempts), len(first.Attempts)+1)
	equal(t, "unchanged answer does not spend rework budget", again.Attempts[len(again.Attempts)-1].CountsAgainstBudget, false)
	for range 3 {
		if f.dossier(d.ID).State == domain.DossierConfirmed {
			break
		}
		step()
	}
	equal(t, "confirmed", f.dossier(d.ID).State, domain.DossierConfirmed)
	equal(t, "worker invocations", len(rt.workerCalls()), 2)
	equal(t, "review invocations", len(rt.callsOf(domain.RunReviewer)), 1)
	checks, err := os.ReadFile(count)
	check(t, err)
	equal(t, "check executions", string(checks), "pass\n")
	for _, run := range f.runs(d.ID) {
		if run.Role == domain.RunWorker {
			equal(t, "worker outcome", *run.Outcome, domain.RunSucceeded)
		}
	}
}

func TestInformationNoteLeavesTenDeliveriesReady(t *testing.T) {
	t.Parallel()
	f := newFleet(t)
	f.setCap(1000)
	g := newGitRepo(t)
	g.commit("base")
	repo := f.registerRepo(g)
	node := f.registerNode("node-alice", []domain.ID{repo.ID})
	f.reportProbe(node.ID, "pool-1", 99, true, "", nil)
	f.heartbeat(node.ID, nil)
	blocker := f.openDossier("Wait for release", nil, []domain.RepoTarget{{RepoID: repo.ID}}, nil)
	_, err := f.l0.ApplySteer(f.ctx(), owner, parkRequest(blocker))
	check(t, err)
	const info = "The release announcement went out"
	const say = "Check the result before publication"
	var items []domain.Dossier
	tier := domain.ComplexityM
	for i := range 10 {
		d, err := f.l0.CreateDossier(f.ctx(), owner, domain.DossierDraft{
			KRID: f.kr(), Owner: owner.ID, ComplexityTier: &tier,
			RepoTargets: []domain.RepoTarget{{RepoID: repo.ID}},
			Intent:      domain.IntentDraft{Goal: fmt.Sprintf("Write result %d", i+1)},
		})
		check(t, err)
		f.order(d, blocker, true)
		items = append(items, d)
	}
	rt := &scriptRuntime{handler: func(ctx context.Context, req plugin.StartRequest, resumed bool, emit func(plugin.Event) error) error {
		output := "Result ready."
		switch domain.RunRole(req.Env["TEUET_RUN_ROLE"]) {
		case domain.RunWorker:
			check(t, emit(plugin.Event{SessionID: "session-" + req.Env["TEUET_DOSSIER_ID"]}))
			check(t, emit(plugin.Event{Usage: &plugin.Usage{Context: new(int64(1000))}}))
			if resumed {
				equal(t, "live message reached worker", strings.Contains(req.Prompt, say), true)
				equal(t, "information reached resumed worker", strings.Contains(req.Prompt, info), true)
			} else {
				check(t, runSh(ctx, req.CWD, "echo result > delivery.txt && git add delivery.txt && git commit -qm 'write result'"))
			}
		case domain.RunReviewer:
			output = "Checked delivery.txt:1.\nReview-Disposition: approve"
		default:
			return fmt.Errorf("unexpected role %q", req.Env["TEUET_RUN_ROLE"])
		}
		check(t, emit(plugin.Event{Output: output}))
		return emit(plugin.Event{Exit: &plugin.ExitEvent{}})
	}}
	ag := newTransferAgent(t, f, node.ID, map[domain.ID]string{repo.ID: g.root}, rt)
	step := func(want bool) {
		t.Helper()
		f.advance(time.Second)
		f.sweep()
		worked, err := ag.RunOnce(f.ctx())
		check(t, err)
		equal(t, "node ran", worked, want)
	}
	for range 20 {
		step(true)
	}
	equal(t, "finished workers", len(rt.workerCalls()), 10)
	equal(t, "finished reviewers", len(rt.callsOf(domain.RunReviewer)), 10)
	for _, d := range items {
		equal(t, "delivery before announcement", f.dossier(d.ID).State, domain.DossierDelivered)
		_, err := f.l0.ApplySteer(f.ctx(), owner, steer.Request{
			DossierID: d.ID, Scope: domain.SteerInfo, Kind: domain.SteerAppendOnly,
			Payload: domain.SteerPayload{Note: new(info)},
		})
		check(t, err)
	}
	f.restart()
	step(false)
	for _, d := range items {
		equal(t, "delivery after announcement", f.dossier(d.ID).State, domain.DossierDelivered)
		_, err := f.l0.ApplySteer(f.ctx(), owner, steer.Request{
			DossierID: d.ID, Scope: domain.SteerInfo, Kind: domain.SteerAppendOnly, Live: true,
			Payload: domain.SteerPayload{Note: new(say)},
		})
		check(t, err)
		equal(t, "delivery after say", f.dossier(d.ID).State, domain.DossierDelivered)
	}
	step(false)
	d := items[0]
	_, err = f.l0.ApplySteer(f.ctx(), owner, steer.Request{
		DossierID: d.ID, Scope: domain.SteerInfo, Kind: domain.SteerAppendOnly, Live: true,
		Payload: domain.SteerPayload{Note: new(say), Rework: true},
	})
	check(t, err)
	equal(t, "explicit rework takes back the delivery", f.dossier(d.ID).State, domain.DossierRunning)
	step(true)
	workers := rt.workerCalls()
	equal(t, "only the addressed worker ran again", len(workers), 11)
	equal(t, "worker continued its session", workers[10].resumed, true)
	equal(t, "addressed delivery ready again", f.dossier(d.ID).State, domain.DossierDelivered)
	step(false)
}

// TestWithdrawnDeliveryNeverLands: a writer that puts its branch back to the base withdraws the
// delivery that was taken back. An earlier landed delivery then closes the item.
func TestWithdrawnDeliveryNeverLands(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                       string
		landed, unreadable, revert bool
	}{{name: "nothing landed"}, {name: "reverted by a commit", revert: true}, {name: "earlier delivery landed", landed: true}, {name: "tree unreadable", unreadable: true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFleet(t)
			f.setCap(1000)
			g := newGitRepo(t)
			g.commit("base")
			repo := f.registerRepo(g)
			node := f.registerNode("node-alice", []domain.ID{repo.ID})
			f.reportProbe(node.ID, "pool-1", 99, true, "", nil)
			f.heartbeat(node.ID, nil)
			count := filepath.Join(t.TempDir(), "runs")
			tier := domain.ComplexityM
			d, err := f.l0.CreateDossier(f.ctx(), owner, domain.DossierDraft{
				KRID: f.kr(), Owner: owner.ID, ComplexityTier: &tier,
				RepoTargets: []domain.RepoTarget{{RepoID: repo.ID}},
				Intent: domain.IntentDraft{Goal: "Write the result", Acceptance: []domain.Check{
					{ID: "probe", Kind: domain.CheckProbe, Required: true, Spec: fmt.Sprintf("echo pass >> %q", count)},
					{ID: "human", Kind: domain.CheckHuman, Required: true, Spec: "alice accepts the result"}}},
			})
			check(t, err)
			script := []string{"echo dropped > dropped.txt && git add . && git commit -qm 'write what is dropped'", "git reset -q --hard HEAD^"}
			if tc.revert {
				script[1] = "git revert --no-edit HEAD"
			}
			if tc.unreadable {
				script[1] += " && echo broken > \"$(git rev-parse --git-path index)\""
			}
			if tc.landed {
				script = append([]string{"echo result > delivery.txt && git add . && git commit -qm 'write result'"}, script...)
			}
			const bound = "refs/heads/fleet/alice-writes"
			scan := func() {
				t.Helper()
				f.view(func(r store.Reader) (err error) {
					repo, err = r.Repository(f.ctx(), repo.ID)
					return err
				})
				seen, err := observer.NewGit(filepath.Join(filepath.Dir(f.path), "cas")).Scan(f.ctx(), repo)
				check(t, err)
				check(t, f.l0.Ingest(f.ctx(), seen))
			}
			g.run("update-ref", bound, "main")
			scan()
			f.view(func(r store.Reader) (err error) {
				repo, err = r.Repository(f.ctx(), repo.ID)
				return err
			})
			_, err = f.l0.BindRef(f.ctx(), owner, work.BindRequest{RepoID: repo.ID, RepoRev: repo.Rev, Ref: bound, DossierID: d.ID, BaseRev: f.dossier(d.ID).Rev})
			check(t, err)
			var droppedCommit string
			var held []bool // whether a worker found the dropped file
			rt := &scriptRuntime{handler: func(ctx context.Context, req plugin.StartRequest, _ bool, emit func(plugin.Event) error) error {
				output := "I dropped this change."
				switch domain.RunRole(req.Env["TEUET_RUN_ROLE"]) {
				case domain.RunWorker:
					_, statErr := os.Stat(filepath.Join(req.CWD, "dropped.txt"))
					held = append(held, statErr == nil)
					if len(held) <= len(script) {
						if len(held) == len(script) {
							equal(t, "brief says how to withdraw", strings.Contains(req.Prompt, "put the branch back to its base to withdraw it"), true)
						}
						if len(held) == len(script) {
							droppedCommit = (gitRepo{t: t, root: req.CWD}).run("rev-parse", "HEAD")
						}
						check(t, runSh(ctx, req.CWD, script[len(held)-1]))
					}
					check(t, emit(plugin.Event{SessionID: "alice-session"}))
					check(t, emit(plugin.Event{Usage: &plugin.Usage{Context: new(int64(1000))}}))
				case domain.RunReviewer:
					output = "Checked delivery.txt:1.\nReview-Disposition: approve"
				default:
					return fmt.Errorf("unexpected role %q", req.Env["TEUET_RUN_ROLE"])
				}
				check(t, emit(plugin.Event{Output: output}))
				return emit(plugin.Event{Exit: &plugin.ExitEvent{}})
			}}
			ag := newTransferAgent(t, f, node.ID, map[domain.ID]string{repo.ID: g.root}, rt)
			step := func() bool {
				t.Helper()
				f.advance(time.Second)
				f.sweep()
				worked, err := ag.RunOnce(f.ctx())
				check(t, err)
				return worked
			}
			say := func(note string) {
				t.Helper()
				_, err := f.l0.ApplySteer(f.ctx(), owner, steer.Request{
					DossierID: d.ID, Scope: domain.SteerInfo, Kind: domain.SteerAppendOnly, Live: true,
					Payload: domain.SteerPayload{Note: &note, Rework: true},
				})
				check(t, err)
			}
			workers := func() (ended, open int) {
				for _, run := range f.runs(d.ID) {
					if run.Role == domain.RunWorker && run.EndedAt != nil {
						ended++
					} else if run.Role == domain.RunWorker {
						open++
					}
				}
				return ended, open
			}
			var first domain.Dossier
			if tc.landed {
				for range 4 {
					step()
				}
				first = f.dossier(d.ID)
				equal(t, "first delivery landed", g.run("show", "main:delivery.txt"), "result")
				say("Add another file")
			}
			step()
			main := g.run("rev-parse", "main")
			dropped := f.dossier(d.ID)
			equal(t, "delivered", dropped.State, domain.DossierDelivered)
			say("Drop this change and end without a commit")
			step()

			after := f.dossier(d.ID)
			if tc.unreadable {
				equal(t, "delivery kept after an environment fault", *after.Delivery, *dropped.Delivery)
				return
			}
			runs := f.runs(d.ID)
			for _, run := range runs {
				if run.Role == domain.RunWorker {
					equal(t, "worker outcome", *run.Outcome, domain.RunSucceeded)
				}
			}
			equal(t, "budget spent", after.ReworkCount, dropped.ReworkCount)
			f.sweep()
			ended, open := workers()
			equal(t, "worker rounds", ended, len(script))
			equal(t, "queued worker rounds", open, 0)
			if tc.landed {
				equal(t, "stands as delivered", after.State, domain.DossierDelivered)
				equal(t, "on the landed delivery", *after.Delivery, *first.Delivery)
				_, err = f.l0.RecordVerdict(f.ctx(), owner, approval(after, "alice-accepts"))
				check(t, err)
				for range 4 {
					if f.dossier(d.ID).State == domain.DossierConfirmed {
						break
					}
					step()
				}
				equal(t, "confirmed", f.dossier(d.ID).State, domain.DossierConfirmed)
				equal(t, "reviews", len(rt.callsOf(domain.RunReviewer)), 1)
				checks, err := os.ReadFile(count)
				check(t, err)
				equal(t, "check executions", string(checks), "pass\n")
			} else {
				equal(t, "no delivery left", after.Delivery, (*domain.Delivery)(nil))
				equal(t, "waits for a decision", after.State == domain.DossierRunning && (after.WaitingOn == domain.WaitL2 || after.WaitingOn == domain.WaitL3), true)
				// A late scan sees the old commit; a later round starts without it and cannot restate it.
				g.run("update-ref", bound, droppedCommit)
				f.advance(time.Second)
				scan()
				linked := 0
				for _, row := range f.audit() {
					if row.Kind == domain.EventArtifactLinked && len(row.Detail.RelatedIDs) == 1 && slices.Contains(row.Detail.ArtifactHashes, dropped.Delivery.ArtifactSHA256) {
						linked++
					}
				}
				equal(t, "the scan linked the commit", linked > 0, true)
				equal(t, "delivery after a scan", f.dossier(d.ID).Delivery, (*domain.Delivery)(nil))
				say("Is anything left to do?")
				step()
				equal(t, "another round ran", len(held), len(script)+1)
				equal(t, "it found the dropped file", held[len(held)-1], false)
				equal(t, "nothing restated", f.dossier(d.ID).Delivery, (*domain.Delivery)(nil))
			}
			equal(t, "main", g.run("rev-parse", "main"), main)
		})
	}
}
