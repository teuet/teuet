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
	for _, mode := range []string{"first checks", "one failure", "mixed checks", "open review", "unrelated arrival", "first-check arrivals", "lone first check"} {
		t.Run(mode, func(t *testing.T) {
			f := newFleet(t)
			f.setCap(1000)
			g := newGitRepo(t)
			g.run("commit", "--allow-empty", "-m", "base")
			base := g.run("rev-parse", "main")
			branchBase := base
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
			deliver := func(file string, reviewed bool, checks ...domain.Check) domain.ID {
				g.run("checkout", "-b", "fleet/"+file, branchBase)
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
				if !reviewed {
					return d.ID
				}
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
			spec := fmt.Sprintf("echo checked >> '%s'; if test -f case-bad; then echo 'isolated broken delivery'; exit 7; fi", marker)
			type execution struct {
				worked bool
				err    error
			}
			done := make(chan execution, 1)
			run := func() execution {
				worked, err := agent.RunOnce(f.ctx())
				return execution{worked, err}
			}
			recheck := func(items []domain.ID) {
				t.Helper()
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
			}
			reads := "case-*"
			if mode == "first-check arrivals" {
				reads = "" // a protected round with unknown reads would block a direct merge
			}
			count := 5
			if mode == "lone first check" {
				count = 1
			}
			var items []domain.ID
			var files []string
			var bad, unreviewed domain.ID
			for i := range count {
				file := fmt.Sprintf("case-%d", i)
				if mode == "one failure" && i == 2 {
					file = "case-bad"
				}
				id := domain.ID(fmt.Sprintf("check-%d", i))
				if i == 4 {
					id = "slow"
				}
				reviewed := mode != "open review" || i != 0
				item := deliver(file, reviewed, domain.Check{ID: id, Kind: domain.CheckProbe, Spec: spec, Reads: reads, Required: true})
				if mode == "mixed checks" && i == 0 {
					recheck([]domain.ID{item})
				}
				if !reviewed {
					unreviewed = item
					continue
				}
				if file == "case-bad" {
					bad = item
				} else {
					files = append(files, file)
				}
				items = append(items, item)
			}
			slices.Reverse(items)
			slices.Reverse(files)
			if mode == "unrelated arrival" {
				recheck(items)
			}
			var late domain.ID
			if mode == "unrelated arrival" || mode == "first-check arrivals" {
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
				if mode == "first-check arrivals" {
					late = deliver("case-late", true, domain.Check{ID: "late", Kind: domain.CheckProbe, Spec: spec, Required: true})
					waiting := run()
					check(t, waiting.err)
					equal(t, "new verifier waits for the next stack", waiting.worked, false)
				}
				// The open verifier owns a private worktree. The new delivery changes
				// a path outside the stack's declared reads.
				deliver("unrelated", true)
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
			equal(t, "verification leased", result.worked, true)
			if mode == "lone first check" {
				view := f.viewDossier(items[0])
				equal(t, "lone verifier checked independently", len(view.HeldMergeBatches), 0)
				equal(t, "lone verifier handed proof to merge", g.run("rev-parse", "main"), base)
				result := run()
				check(t, result.err)
				equal(t, "lone merge leased", result.worked, true)
			}
			if late != "" {
				equal(t, "moved base invalidated the first round", g.run("rev-parse", "main"), base)
				equal(t, "late delivery stayed out of the first round", len(f.viewDossier(late).HeldMergeBatches), 0)
				check(t, os.WriteFile(marker, nil, 0600))
				agent = newAgent(verifier)
				result := run()
				check(t, result.err)
				equal(t, "next stack leased", result.worked, true)
				items = append([]domain.ID{late}, items...)
				files = append([]string{"case-late"}, files...)
			}
			var subjects []string
			for _, file := range files {
				subjects = append(subjects, "add "+file)
			}
			equal(t, "published commits in queue order", g.run("log", "--reverse", "--format=%s", base+"..main"), strings.Join(subjects, "\n"))
			tip := g.run("rev-parse", "main")
			for _, item := range items {
				view := f.viewDossier(item)
				rounds := 1
				if mode == "lone first check" {
					rounds = 0
				} else if late != "" && item != late {
					rounds = 2
				}
				equal(t, "stack records", len(view.HeldMergeBatches), rounds)
				if rounds > 0 {
					equal(t, "stack queue order", slices.Equal(view.HeldMergeBatches[rounds-1].Members, items), true)
				}
				landed := slices.IndexFunc(view.SideEffects, func(effect domain.SideEffect) bool {
					return effect.Action == domain.ActionMerge && effect.State == domain.SideEffectCommitted
				})
				equal(t, "individual landing record", landed >= 0, item != bad)
				if landed >= 0 {
					equal(t, "member landed in the same update", view.SideEffects[landed].ResultRef, tip)
				}
				if item == bad {
					equal(t, "failed delivery sent back", view.Dossier.State, domain.DossierRunning)
					if !strings.Contains(view.Dossier.Approach, "isolated broken delivery") || !strings.Contains(view.Dossier.Approach, "exit code 7") {
						t.Fatalf("failure output missing from rework: %s", view.Dossier.Approach)
					}
				}
			}
			if unreviewed != "" {
				view := f.viewDossier(unreviewed)
				equal(t, "unreviewed item stayed out of the stack", len(view.HeldMergeBatches), 0)
				equal(t, "unreviewed change stayed off the branch", g.run("ls-tree", "--name-only", "main", "case-0"), "")
			}
			if bad == "" {
				runs, err := os.ReadFile(marker)
				check(t, err)
				equal(t, "identical commands ran once", string(runs), "checked\n")
			}
		})
	}
}
