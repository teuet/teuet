package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
)

type pausedProbe struct {
	plugin.Verifier
	started chan struct{}
	release chan struct{}
}

func (v *pausedProbe) Verify(ctx context.Context, req plugin.VerifyRequest) (plugin.VerifyResult, error) {
	if req.Check.ID == "slow" {
		select {
		case <-v.started:
		default:
			close(v.started)
		}
		select {
		case <-v.release:
		case <-ctx.Done():
			return plugin.VerifyResult{}, ctx.Err()
		}
	}
	return v.Verifier.Verify(ctx, req)
}

func TestMergeProofSurvivesUnrelatedPublications(t *testing.T) {
	for _, mode := range []string{"unrelated twice", "related", "unknown reach", "external move"} {
		t.Run(mode, func(t *testing.T) {
			f := newFleet(t)
			f.setCap(1000)
			g := newGitRepo(t)
			writeTestFile(t, filepath.Join(g.root, "go.mod"), "module example.invalid/checks\n\ngo 1.24\n")
			writeTestFile(t, filepath.Join(g.root, "check.go"), "package checks\n")
			g.run("add", "go.mod", "check.go")
			base := g.commit("base")
			commit := func(branch string, files ...string) string {
				g.run("checkout", "-b", branch, base)
				for _, file := range files {
					body := "{}\n"
					if strings.HasSuffix(file, ".go") {
						body = "package checks\n"
					}
					writeTestFile(t, filepath.Join(g.root, file), body)
					g.run("add", file)
				}
				g.run("commit", "-m", "add "+files[0])
				oid := g.run("rev-parse", "HEAD")
				g.run("checkout", "main")
				return oid
			}
			fastFile := "case-a.json"
			if mode == "related" {
				fastFile = "input-extra.json"
			}
			slowOID := commit("fleet/alice", "input-main.json", "delivery.go")
			fastOID := commit("fleet/bob", fastFile)
			nextOID := commit("fleet/carol", "case-b.json", "other/extra.go")
			repo := f.registerRepo(g)
			cas := t.TempDir()
			slow := f.registerNode("node-alice", []domain.ID{repo.ID})
			node := func(id domain.ID, verifier plugin.Verifier) nodeagent.Agent {
				f.reportProbe(id, "pool-"+string(id), 8, true, "", nil)
				f.heartbeat(id, nil)
				client := kernelClient{f: f, node: nodePrincipal(id)}
				runner := merge.NewRunner(nodeagent.NewLocalGit(client), nodeagent.NewFence(client))
				return nodeagent.New(nodeagent.Config{NodeID: id, CASRoot: cas, VerifierConcurrency: 2, RepoRoots: map[domain.ID]string{repo.ID: g.root}},
					client, nil, nodeagent.NewGitWorktreeManager(t.TempDir()), runner, verifier, f.clock)
			}
			verifier := plugin.NewCommandVerifier(cas)
			paused := &pausedProbe{Verifier: verifier, started: make(chan struct{}), release: make(chan struct{})}
			slowAgent := node(slow.ID, paused)
			deliver := func(id domain.ID, goal, oid string, probes ...domain.Check) domain.Dossier {
				d := f.openDossier(goal, probes, []domain.RepoTarget{{RepoID: repo.ID}}, nil)
				_, err := f.l0.SetFirst(f.ctx(), owner, d.ID, domain.Setting{})
				check(t, err)
				if goal == "Check inputs" {
					f.advance(time.Second)
				}
				f.sweep()
				pull := f.pull(id)
				if !pull.Leased || pull.Run.Role != domain.RunWorker {
					t.Fatalf("%s worker lease on %s: %+v, item %+v", goal, id, pull, f.viewDossier(d.ID).Wait)
				}
				worker := *pull.Run
				art, err := plugin.PutCommit(cas, oid)
				check(t, err)
				f.receipt(id, worker, kernel.RunReceipt{Outcome: domain.RunSucceeded, Artifacts: []domain.Artifact{art}, DeliverySHA256: &art.SHA256})
				reviewer, _ := f.pullRole(id, domain.RunReviewer)
				f.approveReview(id, reviewer, art.SHA256, nil)
				return d
			}
			marker := filepath.Join(t.TempDir(), "runs")
			spec := fmt.Sprintf("echo run >> '%s'; test -f input-main.json", marker)
			reads := "input-*.json"
			if mode == "unknown reach" || mode == "external move" {
				reads = ""
			}
			var probe domain.Check
			raw, err := json.Marshal(map[string]any{"id": "slow", "kind": "probe", "spec": spec, "required": true, "reads": reads})
			check(t, err)
			check(t, json.Unmarshal(raw, &probe))
			goProbe := domain.Check{ID: "go-test", Kind: domain.CheckProbe, Spec: "CHECK_MODE=local go test -count=1 .", Reads: "input-*.json", Required: true}
			slowItem := deliver(slow.ID, "Check inputs", slowOID, goProbe, probe)
			done := make(chan error, 1)
			ctx, cancel := context.WithCancel(f.ctx())
			defer cancel()
			go func() {
				worked, err := slowAgent.RunOnce(ctx)
				if err == nil && !worked {
					err = fmt.Errorf("slow verifier was not leased")
				}
				done <- err
			}()
			select {
			case <-paused.started:
			case err := <-done:
				t.Fatalf("slow verifier did not start: %v", err)
			}
			run := func(agent nodeagent.Agent, wantWork bool) {
				t.Helper()
				worked, err := agent.RunOnce(f.ctx())
				check(t, err)
				equal(t, "run leased", worked, wantWork)
			}
			if mode == "external move" {
				moved := g.commit("external move", "-c", "core.hooksPath="+os.DevNull)
				close(paused.release)
				check(t, <-done)
				run(slowAgent, true)
				equal(t, "delivery landed on the freshly checked tip", g.run("rev-parse", "main^"), moved)
				runs, err := os.ReadFile(marker)
				check(t, err)
				equal(t, "unknown probe ran again after the move", string(runs), "run\nrun\n")
				return
			}
			fastProbe := domain.Check{ID: "fast", Kind: domain.CheckProbe, Spec: "true", Required: true}
			fastItem := deliver(slow.ID, "Add case A", fastOID, fastProbe)
			run(slowAgent, true) // its own verification is short
			if mode == "unrelated twice" {
				run(slowAgent, true)
				first := g.run("rev-parse", "main")
				if first == base {
					t.Fatal("the first case did not land while the slow check was open")
				}
				deliver(slow.ID, "Add case B", nextOID)
				run(slowAgent, true) // the Go replay needs its undeclared scoped check
				run(slowAgent, true)
				run(slowAgent, true)
				second := g.run("rev-parse", "main")
				if second == first {
					t.Fatal("the second case did not land while the slow check was open")
				}
				close(paused.release)
				check(t, <-done)
				run(slowAgent, true)
				if !slices.ContainsFunc(f.audit(), func(row domain.AuditRow) bool {
					return row.DossierID != nil && *row.DossierID == slowItem.ID && slices.ContainsFunc(row.Detail.Changes, func(change domain.FieldChange) bool {
						return change.Field == "check_replay" && strings.Contains(string(change.After), first) && strings.Contains(string(change.After), second)
					})
				}) {
					t.Error("slow check's proof did not record both intervening commits")
				}
			} else {
				run(slowAgent, mode == "related") // a comparable candidate is replayed before it is deferred
				wait := f.viewDossier(fastItem.ID).Wait
				if wait == nil || !wait.Detail.HeldRound() || wait.Detail.Ref != slowItem.ID {
					t.Fatalf("related check wait = %+v", wait)
				}
				equal(t, "main before the slow check passes", g.run("rev-parse", "main"), base)
				close(paused.release)
				check(t, <-done)
				run(slowAgent, true)
				run(slowAgent, true) // the candidate's unknown probe needs a fresh replay check
				run(slowAgent, true) // the single-member stack checks and publishes
				run(slowAgent, false)
			}
			for _, file := range []string{"input-main.json", fastFile} {
				if _, err := os.Stat(filepath.Join(g.root, file)); err != nil {
					t.Errorf("%s did not land: %v", file, err)
				}
			}
			runs, err := os.ReadFile(marker)
			check(t, err)
			equal(t, "slow probe runs", string(runs), "run\n")
		})
	}
}
