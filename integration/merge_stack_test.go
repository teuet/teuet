package integration

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
)

func TestOrdinaryMergeStack(t *testing.T) {
	for _, mode := range []string{"pass", "one failure", "unrelated arrival"} {
		t.Run(mode, func(t *testing.T) {
			f := newFleet(t)
			f.setCap(1000)
			g := newGitRepo(t)
			g.run("commit", "--allow-empty", "-m", "base")
			base := g.run("rev-parse", "main")
			repo := f.registerRepo(g)
			casRoot := t.TempDir()
			objects, err := cas.NewLocal(cas.LocalConfig{Root: casRoot, Clock: f.clock})
			check(t, err)
			f.configure(kernel.Config{CAS: objects})
			node := f.registerNode("node-alice", []domain.ID{repo.ID})
			f.reportProbe(node.ID, "pool-alice", 8, true, "", nil)
			f.heartbeat(node.ID, nil)
			client := kernelClient{f: f, node: nodePrincipal(node.ID)}
			verifier := plugin.NewCommandVerifier(casRoot)
			newAgent := func(verifier plugin.Verifier) nodeagent.Agent {
				return nodeagent.New(nodeagent.Config{NodeID: node.ID, CASRoot: casRoot, VerifierConcurrency: 2,
					RepoRoots: map[domain.ID]string{repo.ID: g.root}}, client, nil, nodeagent.NewGitWorktreeManager(t.TempDir()),
					merge.NewRunner(nodeagent.NewLocalGit(client), nodeagent.NewFence(client)), verifier, f.clock)
			}
			agent := newAgent(verifier)
			deliver := func(file string, checks ...domain.Check) domain.ID {
				g.run("checkout", "-b", "fleet/"+file, base)
				writeTestFile(t, filepath.Join(g.root, file), file+"\n")
				g.run("add", file)
				g.run("commit", "-m", "add "+file)
				oid := g.run("rev-parse", "HEAD")
				g.run("checkout", "main")
				d := f.openDossier("Add "+file, checks, []domain.RepoTarget{{RepoID: repo.ID}}, nil)
				if file != "unrelated" {
					f.advance(time.Second)
				}
				_, err := f.l0.SetFirst(f.ctx(), owner, d.ID, domain.Setting{})
				check(t, err)
				f.sweep()
				worker := f.pull(node.ID)
				if !worker.Leased || worker.Run.Role != domain.RunWorker || *worker.Run.DossierID != d.ID {
					t.Fatalf("worker for %s: %+v", file, worker)
				}
				art, err := plugin.PutCommit(casRoot, oid)
				check(t, err)
				f.receipt(node.ID, *worker.Run, kernel.RunReceipt{Outcome: domain.RunSucceeded, Artifacts: []domain.Artifact{art}, DeliverySHA256: &art.SHA256})
				review, err := f.l0.PullLease(f.ctx(), client.node, kernel.PullLeaseRequest{NodeID: node.ID,
					Target: &dispatch.AcceptanceTarget{Role: domain.RunReviewer, DossierID: d.ID, IntentRev: d.Intent.Rev, ArtifactSHA256: art.SHA256}})
				check(t, err)
				if !review.Leased {
					t.Fatalf("review for %s: %+v", file, review)
				}
				log, err := objects.Put(f.ctx(), domain.ArtifactLog, 1, "evidence", []byte("Reviewed "+file))
				check(t, err)
				f.approveReview(node.ID, *review.Run, art.SHA256, []domain.Artifact{log})
				return d.ID
			}
			// Use the node's temp directory even when the Go test runner sets GOTMPDIR.
			markerDir, err := os.MkdirTemp("", "teuet-merge-stack-")
			check(t, err)
			t.Cleanup(func() { check(t, os.RemoveAll(markerDir)) })
			marker := filepath.Join(markerDir, "commands")
			spec := fmt.Sprintf("echo checked >> '%s'; if test -f case-trigger && test -f case-bad; then echo 'isolated broken delivery'; exit 7; fi", marker)
			var items []domain.ID
			var files []string
			var bad domain.ID
			for i := range 5 {
				file := fmt.Sprintf("case-%d", i)
				if mode == "one failure" && i == 2 {
					file = "case-bad"
				}
				id := domain.ID(fmt.Sprintf("check-%d", i))
				if i == 4 {
					id = "slow"
				}
				item := deliver(file, domain.Check{ID: id, Kind: domain.CheckProbe, Spec: spec, Reads: "case-*", Required: true})
				if file == "case-bad" {
					bad = item
				} else {
					files = append(files, file)
				}
				items = append(items, item)
			}
			slices.Reverse(items)
			slices.Reverse(files)
			type execution struct {
				worked bool
				err    error
			}
			done := make(chan execution, 1)
			run := func() execution {
				worked, err := agent.RunOnce(f.ctx())
				return execution{worked, err}
			}
			for _, item := range items {
				delivery := f.viewDossier(item).Dossier.Delivery
				worked, err := agent.RunUntilLeased(f.ctx(), 5*time.Second, &dispatch.AcceptanceTarget{
					Role: domain.RunVerifier, DossierID: item, IntentRev: delivery.IntentRev, ArtifactSHA256: delivery.ArtifactSHA256,
				})
				check(t, err)
				equal(t, "individual proof recorded", worked, true)
			}
			check(t, os.Remove(marker))
			writeTestFile(t, filepath.Join(g.root, "case-trigger"), "changed check input\n")
			g.run("add", "case-trigger")
			g.run("-c", "core.hooksPath="+os.DevNull, "commit", "-m", "update check input")
			base = g.run("rev-parse", "main")
			for range items {
				result := run()
				check(t, result.err)
				equal(t, "merge tried against the new base", result.worked, true)
				equal(t, "checks needed before publication", g.run("rev-parse", "main"), base)
			}
			if mode == "unrelated arrival" {
				paused := &pausedProbe{Verifier: verifier, started: make(chan struct{}), release: make(chan struct{})}
				resume := sync.OnceFunc(func() { close(paused.release) })
				agent = newAgent(paused)
				f.advance(time.Second)
				go func() { done <- run() }()
				defer resume()
				select {
				case <-paused.started:
				case ended := <-done:
					t.Fatalf("stack ended before the check started: %+v", ended)
				}
				view := f.viewDossier(items[1])
				if view.Wait == nil || !view.Wait.Detail.HeldStack() || view.Wait.Detail.RunID == "" {
					t.Fatalf("stack member wait: %+v", view.Wait)
				}
				status, err := f.l0.Now(f.ctx(), owner.ID)
				check(t, err)
				equal(t, "status reports the same stack", slices.ContainsFunc(status.Status, func(line domain.StatusLine) bool {
					return line.DossierID == items[1] && line.Detail.HeldStack() && line.Detail.RunID == view.Wait.Detail.RunID
				}), true)
				// The open verifier owns a private worktree. The new delivery changes
				// a path outside the stack's declared reads.
				deliver("unrelated")
				fast := run()
				check(t, fast.err)
				equal(t, "unrelated delivery leased", fast.worked, true)
				equal(t, "unrelated delivery landed during checks", g.run("log", "-1", "--format=%s", "main"), "add unrelated")
				base = g.run("rev-parse", "main")
				resume()
			} else {
				done <- run()
			}
			result := <-done
			check(t, result.err)
			equal(t, "one stack leased", result.worked, true)
			var subjects []string
			for _, file := range files {
				subjects = append(subjects, "add "+file)
			}
			equal(t, "published commits in queue order", g.run("log", "--reverse", "--format=%s", base+"..main"), strings.Join(subjects, "\n"))
			for _, item := range items {
				view := f.viewDossier(item)
				equal(t, "one stack record", len(view.HeldMergeBatches), 1)
				equal(t, "stack queue order", slices.Equal(view.HeldMergeBatches[0].Members, items), true)
				landed := slices.ContainsFunc(view.SideEffects, func(effect domain.SideEffect) bool {
					return effect.Action == domain.ActionMerge && effect.State == domain.SideEffectCommitted
				})
				equal(t, "individual landing record", landed, item != bad)
				if item == bad {
					equal(t, "failed delivery sent back", view.Dossier.State, domain.DossierRunning)
					if !strings.Contains(view.Dossier.Approach, "isolated broken delivery") || !strings.Contains(view.Dossier.Approach, "exit code 7") {
						t.Fatalf("failure output missing from rework: %s", view.Dossier.Approach)
					}
				}
			}
			if bad == "" {
				runs, err := os.ReadFile(marker)
				check(t, err)
				equal(t, "identical commands ran once", string(runs), "checked\n")
			}
		})
	}
}
