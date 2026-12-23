package integration

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/steer"
)

type stoppedTestHost struct {
	runtime *stoppedTestRuntime
}

func (h *stoppedTestHost) StartRuntime(context.Context, string, ...string) (plugin.Runtime, error) {
	return h.runtime, nil
}

func (h *stoppedTestHost) QualifyRuntime(context.Context, plugin.Runtime, plugin.ProbeRequest) (plugin.ProbeSuiteResult, error) {
	return plugin.ProbeSuiteResult{Passed: true}, nil
}

type stoppedTestRuntime struct {
	onTurn func(ctx context.Context, req plugin.StartRequest, onEvent func(plugin.Event) error) error
}

func (r *stoppedTestRuntime) Handshake() plugin.Handshake {
	return plugin.Handshake{InstructionSurfaceDigest: "digest-1"}
}

func (r *stoppedTestRuntime) Probe(context.Context, plugin.ProbeRequest) (plugin.ProbeResponse, error) {
	return plugin.ProbeResponse{OK: true}, nil
}

func (r *stoppedTestRuntime) Start(ctx context.Context, req plugin.StartRequest, onEvent func(plugin.Event) error) error {
	return r.onTurn(ctx, req, onEvent)
}

func (r *stoppedTestRuntime) Resume(ctx context.Context, req plugin.StartRequest, onEvent func(plugin.Event) error) error {
	return r.onTurn(ctx, req, onEvent)
}

func (r *stoppedTestRuntime) Close() error      { return nil }
func (r *stoppedTestRuntime) Pgid() (int, bool) { return 0, false }

func TestStoppedCommitContinuesOnAnyNode(t *testing.T) {
	for _, tc := range []struct {
		name        string
		nextNode    domain.ID
		advanceMain bool
	}{
		{name: "same machine", nextNode: alice},
		{name: "another machine", nextNode: bob},
		{name: "another machine behind main", nextNode: bob, advanceMain: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFleet(t)
			f.setCap(1000)
			gRepo, _, _ := protectableRepo(t)
			bobRoot := t.TempDir()
			if _, err := merge.RunGit(f.ctx(), "", "clone", "--branch", "main", "--single-branch", gRepo.root, bobRoot); err != nil {
				t.Fatalf("clone bob repo: %v", err)
			}
			if tc.advanceMain {
				gRepo.commit("alice main ahead")
			}
			repo := f.registerRepo(gRepo)
			cas := t.TempDir()
			fake := fakeBinary(t)

			newNode := func(id domain.ID, root string, rt *stoppedTestRuntime) nodeagent.Agent {
				f.registerNode(id, []domain.ID{repo.ID})
				f.reportProbe(id, "pool-"+string(id), 8, true, "", nil)
				f.heartbeat(id, nil)
				ag := nodeagent.New(nodeagent.Config{
					NodeID: id, CASRoot: cas, RepoRoots: map[domain.ID]string{repo.ID: root},
					Runtimes: []nodeagent.RuntimeSpec{{
						Name: "codex", PoolID: domain.ID("pool-" + string(id)), Command: fake,
						ModelCapabilities: []domain.ModelCapability{{Name: "strong", Tier: domain.TierStrong}},
					}},
				}, kernelClient{f: f, node: nodePrincipal(id)}, &stoppedTestHost{runtime: rt}, nil,
					nodeagent.NewGitWorktreeManager(t.TempDir()), nil, nil, f.clock)
				check(t, ag.Qualify(f.ctx()))
				return ag
			}

			var sawStoppedContent string
			aliceTurn := 0
			aliceRT := &stoppedTestRuntime{
				onTurn: func(_ context.Context, req plugin.StartRequest, onEvent func(plugin.Event) error) error {
					aliceTurn++
					switch aliceTurn {
					case 1:
						// First stop without a commit consumes the single automatic WakeWorkerStopped delivery rule.
						return onEvent(plugin.Event{Error: &plugin.RuntimeError{Class: plugin.ErrorFailure, Message: "run_wall_exceeded"}})
					case 2:
						// Second stop commits work that does not become d.Delivery.
						if err := os.WriteFile(filepath.Join(req.CWD, "stopped.txt"), []byte("alice work\n"), 0o600); err != nil {
							return err
						}
						if _, err := merge.RunGit(f.ctx(), req.CWD, "add", "stopped.txt"); err != nil {
							return err
						}
						if _, err := merge.RunGit(f.ctx(), req.CWD, "-c", "user.name=alice", "-c", "user.email=alice@example.invalid", "commit", "-m", "alice partial work"); err != nil {
							t.Logf("alice turn 2 commit err: %v", err)
							return err
						}
						return onEvent(plugin.Event{Error: &plugin.RuntimeError{Class: plugin.ErrorFailure, Message: "run_wall_exceeded"}})
					default:
						b, err := os.ReadFile(filepath.Join(req.CWD, "stopped.txt"))
						if err != nil {
							return err
						}
						sawStoppedContent = string(b)
						if err := os.WriteFile(filepath.Join(req.CWD, "final.txt"), []byte("finished\n"), 0o600); err != nil {
							return err
						}
						if _, err := merge.RunGit(f.ctx(), req.CWD, "add", "final.txt"); err != nil {
							return err
						}
						if _, err := merge.RunGit(f.ctx(), req.CWD, "-c", "user.name=alice", "-c", "user.email=alice@example.invalid", "commit", "-m", "finish work"); err != nil {
							return err
						}
						return onEvent(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
					}
				},
			}
			bobRT := &stoppedTestRuntime{
				onTurn: func(_ context.Context, req plugin.StartRequest, onEvent func(plugin.Event) error) error {
					b, err := os.ReadFile(filepath.Join(req.CWD, "stopped.txt"))
					if err != nil {
						return err
					}
					sawStoppedContent = string(b)
					if err := os.WriteFile(filepath.Join(req.CWD, "final.txt"), []byte("finished\n"), 0o600); err != nil {
						return err
					}
					if _, err := merge.RunGit(f.ctx(), req.CWD, "add", "final.txt"); err != nil {
						return err
					}
					if _, err := merge.RunGit(f.ctx(), req.CWD, "-c", "user.name=bob", "-c", "user.email=bob@example.invalid", "commit", "-m", "finish work"); err != nil {
						return err
					}
					return onEvent(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
				},
			}

			aliceAg := newNode(alice, gRepo.root, aliceRT)
			bobAg := newNode(bob, bobRoot, bobRT)

			d := f.openDossier("Finish stopped work",
				[]domain.Check{{ID: "probe", Kind: domain.CheckProbe, Spec: "true", Required: true}},
				[]domain.RepoTarget{{RepoID: repo.ID, PathsHint: []string{"stopped.txt", "final.txt"}}}, nil)
			f.sweep()

			// Turn 1 on alice: stops with no commit.
			if worked, err := aliceAg.RunOnce(f.ctx()); !worked || err != nil {
				t.Fatalf("alice turn 1 = (%v, %v)", worked, err)
			}
			// Turn 2 on alice: commits stopped.txt and stops; not recorded as delivery.
			if worked, err := aliceAg.RunOnce(f.ctx()); !worked || err != nil {
				t.Fatalf("alice turn 2 = (%v, %v)", worked, err)
			}
			cur := f.dossier(d.ID)
			if cur.Delivery != nil {
				t.Fatalf("Delivery = %+v, want nil when stopped commit did not become delivery", cur.Delivery)
			}

			// Queue the next worker round (as L2 or owner does after the second stop).
			_, err := f.l0.ApplySteer(f.ctx(), owner, steer.Request{
				DossierID: d.ID, BaseRev: &cur.Rev, Kind: domain.SteerStateMutating,
				Scope: domain.SteerApproach, Payload: domain.SteerPayload{Approach: new("continue from stopped work")},
			})
			check(t, err)

			// Run the next round on the target node (same machine or another one).
			nextAg := aliceAg
			if tc.nextNode == bob {
				nextAg = bobAg
			}
			if worked, err := nextAg.RunOnce(f.ctx()); !worked || err != nil {
				t.Fatalf("%s next turn = (%v, %v)", tc.nextNode, worked, err)
			}
			equal(t, "next round saw stopped work", sawStoppedContent, "alice work\n")
			if got := f.dossier(d.ID).Delivery; got == nil {
				t.Fatal("expected delivery after next round")
			}
		})
	}
}

func TestStoppedCommitMultiRepoContinuesOnAnyNode(t *testing.T) {
	f := newFleet(t)
	f.setCap(1000)
	gRepo1, _, _ := protectableRepo(t)
	gRepo2, _, _ := protectableRepo(t)
	bobRoot1 := t.TempDir()
	bobRoot2 := t.TempDir()
	if _, err := merge.RunGit(f.ctx(), "", "clone", "--branch", "main", "--single-branch", gRepo1.root, bobRoot1); err != nil {
		t.Fatalf("clone bob repo1: %v", err)
	}
	if _, err := merge.RunGit(f.ctx(), "", "clone", "--branch", "main", "--single-branch", gRepo2.root, bobRoot2); err != nil {
		t.Fatalf("clone bob repo2: %v", err)
	}
	repo1 := f.registerRepo(gRepo1)
	repo2 := f.registerRepo(gRepo2)
	cas := t.TempDir()
	fake := fakeBinary(t)

	newNode := func(id domain.ID, roots map[domain.ID]string, rt *stoppedTestRuntime) nodeagent.Agent {
		f.registerNode(id, []domain.ID{repo1.ID, repo2.ID})
		f.reportProbe(id, "pool-"+string(id), 8, true, "", nil)
		f.heartbeat(id, nil)
		ag := nodeagent.New(nodeagent.Config{
			NodeID: id, CASRoot: cas, RepoRoots: roots,
			Runtimes: []nodeagent.RuntimeSpec{{
				Name: "codex", PoolID: domain.ID("pool-" + string(id)), Command: fake,
				ModelCapabilities: []domain.ModelCapability{{Name: "strong", Tier: domain.TierStrong}},
			}},
		}, kernelClient{f: f, node: nodePrincipal(id)}, &stoppedTestHost{runtime: rt}, nil,
			nodeagent.NewGitWorktreeManager(t.TempDir()), nil, nil, f.clock)
		check(t, ag.Qualify(f.ctx()))
		return ag
	}

	commitFile := func(cwd, author, file, content string) error {
		if err := os.WriteFile(filepath.Join(cwd, file), []byte(content), 0o600); err != nil {
			return err
		}
		if _, err := merge.RunGit(f.ctx(), cwd, "add", file); err != nil {
			return err
		}
		_, err := merge.RunGit(f.ctx(), cwd, "-c", "core.hooksPath="+os.DevNull, "-c", "user.name="+author, "-c", "user.email="+author+"@example.invalid", "commit", "-m", author+" "+file)
		return err
	}

	aliceTurn := 0
	aliceRT := &stoppedTestRuntime{
		onTurn: func(_ context.Context, req plugin.StartRequest, onEvent func(plugin.Event) error) error {
			aliceTurn++
			switch aliceTurn {
			case 1:
				// First stop without a commit consumes the single automatic WakeWorkerStopped delivery rule.
				return onEvent(plugin.Event{Error: &plugin.RuntimeError{Class: plugin.ErrorFailure, Message: "run_wall_exceeded"}})
			case 2:
				// Second run: repo1 succeeds with stopped1.txt, repo2 commits stopped2.txt and stops.
				if err := commitFile(req.CWD, "alice", "stopped1.txt", "alice repo1\n"); err != nil {
					return err
				}
				return onEvent(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
			default:
				if err := commitFile(req.CWD, "alice", "stopped2.txt", "alice repo2\n"); err != nil {
					return err
				}
				return onEvent(plugin.Event{Error: &plugin.RuntimeError{Class: plugin.ErrorFailure, Message: "run_wall_exceeded"}})
			}
		},
	}
	var bobSaw []string
	bobTurn := 0
	bobRT := &stoppedTestRuntime{
		onTurn: func(_ context.Context, req plugin.StartRequest, onEvent func(plugin.Event) error) error {
			bobTurn++
			wantFile := "stopped1.txt"
			finalFile := "final1.txt"
			if bobTurn == 2 {
				wantFile = "stopped2.txt"
				finalFile = "final2.txt"
			}
			b, err := os.ReadFile(filepath.Join(req.CWD, wantFile))
			if err != nil {
				return err
			}
			bobSaw = append(bobSaw, string(b))
			if err := commitFile(req.CWD, "bob", finalFile, "finished\n"); err != nil {
				return err
			}
			return onEvent(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
		},
	}

	aliceAg := newNode(alice, map[domain.ID]string{repo1.ID: gRepo1.root, repo2.ID: gRepo2.root}, aliceRT)
	bobAg := newNode(bob, map[domain.ID]string{repo1.ID: bobRoot1, repo2.ID: bobRoot2}, bobRT)

	d := f.openDossier("Finish multi-repo stopped work",
		[]domain.Check{{ID: "probe", Kind: domain.CheckProbe, Spec: "true", Required: true}},
		[]domain.RepoTarget{
			{RepoID: repo1.ID, PathsHint: []string{"stopped1.txt", "final1.txt"}},
			{RepoID: repo2.ID, PathsHint: []string{"stopped2.txt", "final2.txt"}},
		}, nil)
	f.sweep()

	if worked, err := aliceAg.RunOnce(f.ctx()); !worked || err != nil {
		t.Fatalf("alice turn 1 = (%v, %v)", worked, err)
	}
	if worked, err := aliceAg.RunOnce(f.ctx()); !worked || err != nil {
		t.Fatalf("alice turn 2 = (%v, %v)", worked, err)
	}
	cur := f.dossier(d.ID)
	if cur.Delivery != nil {
		t.Fatalf("Delivery = %+v, want nil after stopped multi-repo run", cur.Delivery)
	}

	_, err := f.l0.ApplySteer(f.ctx(), owner, steer.Request{
		DossierID: d.ID, BaseRev: &cur.Rev, Kind: domain.SteerStateMutating,
		Scope: domain.SteerApproach, Payload: domain.SteerPayload{Approach: new("continue multi-repo stopped work")},
	})
	check(t, err)

	if worked, err := bobAg.RunOnce(f.ctx()); !worked || err != nil {
		t.Fatalf("bob turn = (%v, %v)", worked, err)
	}
	if len(bobSaw) != 2 || bobSaw[0] != "alice repo1\n" || bobSaw[1] != "alice repo2\n" {
		t.Fatalf("bob saw = %q, want [alice repo1\\n, alice repo2\\n]", bobSaw)
	}
	if got := f.dossier(d.ID).Delivery; got == nil {
		t.Fatal("expected delivery after bob finished multi-repo work")
	}
}

func TestStoppedCommitAfterPartialPublication(t *testing.T) {
	f := newFleet(t)
	f.setCap(1000)
	gRepo1, _, _ := protectableRepo(t)
	gRepo2, _, _ := protectableRepo(t)
	bobRoot1 := t.TempDir()
	bobRoot2 := t.TempDir()
	if _, err := merge.RunGit(f.ctx(), "", "clone", "--branch", "main", "--single-branch", gRepo1.root, bobRoot1); err != nil {
		t.Fatalf("clone bob repo1: %v", err)
	}
	if _, err := merge.RunGit(f.ctx(), "", "clone", "--branch", "main", "--single-branch", gRepo2.root, bobRoot2); err != nil {
		t.Fatalf("clone bob repo2: %v", err)
	}
	repo1 := f.registerRepo(gRepo1)
	repo2 := f.registerRepo(gRepo2)
	cas := t.TempDir()
	fake := fakeBinary(t)

	newNode := func(id domain.ID, roots map[domain.ID]string, rt *stoppedTestRuntime, runner merge.Runner) nodeagent.Agent {
		f.registerNode(id, []domain.ID{repo1.ID, repo2.ID})
		f.reportProbe(id, "pool-"+string(id), 8, true, "", nil)
		f.heartbeat(id, nil)
		ag := nodeagent.New(nodeagent.Config{
			NodeID: id, CASRoot: cas, RepoRoots: roots,
			Runtimes: []nodeagent.RuntimeSpec{{
				Name: "codex", PoolID: domain.ID("pool-" + string(id)), Command: fake,
				ModelCapabilities: []domain.ModelCapability{{Name: "strong", Tier: domain.TierStrong}},
			}},
		}, kernelClient{f: f, node: nodePrincipal(id)}, &stoppedTestHost{runtime: rt}, nil,
			nodeagent.NewGitWorktreeManager(t.TempDir()), runner, nil, f.clock)
		check(t, ag.Qualify(f.ctx()))
		return ag
	}

	commitFile := func(cwd, author, file, content string) error {
		if err := os.WriteFile(filepath.Join(cwd, file), []byte(content), 0o600); err != nil {
			return err
		}
		if _, err := merge.RunGit(f.ctx(), cwd, "add", file); err != nil {
			return err
		}
		_, err := merge.RunGit(f.ctx(), cwd, "-c", "core.hooksPath="+os.DevNull, "-c", "user.name="+author, "-c", "user.email="+author+"@example.invalid", "commit", "-m", author+" "+file)
		return err
	}

	aliceTurn := 0
	aliceRT := &stoppedTestRuntime{
		onTurn: func(_ context.Context, req plugin.StartRequest, onEvent func(plugin.Event) error) error {
			aliceTurn++
			switch aliceTurn {
			case 1:
				if err := commitFile(req.CWD, "alice", "first1.txt", "repo1\n"); err != nil {
					return err
				}
				return onEvent(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
			case 2:
				if err := commitFile(req.CWD, "alice", "conflict.txt", "worker line\n"); err != nil {
					return err
				}
				return onEvent(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
			default:
				if err := commitFile(req.CWD, "alice", "stopped2.txt", "alice stopped repo2\n"); err != nil {
					return err
				}
				return onEvent(plugin.Event{Error: &plugin.RuntimeError{Class: plugin.ErrorFailure, Message: "run_wall_exceeded"}})
			}
		},
	}
	var bobSaw string
	bobRT := &stoppedTestRuntime{
		onTurn: func(_ context.Context, req plugin.StartRequest, onEvent func(plugin.Event) error) error {
			b, err := os.ReadFile(filepath.Join(req.CWD, "stopped2.txt"))
			if err != nil {
				return err
			}
			bobSaw = string(b)
			if err := commitFile(req.CWD, "bob", "final2.txt", "finished repo2\n"); err != nil {
				return err
			}
			return onEvent(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
		},
	}

	aliceAg := newNode(alice, map[domain.ID]string{repo1.ID: gRepo1.root, repo2.ID: gRepo2.root}, aliceRT, f.runner(alice))
	bobAg := newNode(bob, map[domain.ID]string{repo1.ID: bobRoot1, repo2.ID: bobRoot2}, bobRT, nil)

	d := f.openDossier("Partial publication stopped commit",
		[]domain.Check{{ID: "probe", Kind: domain.CheckProbe, Spec: "true", Required: true}},
		[]domain.RepoTarget{
			{RepoID: repo1.ID, PathsHint: []string{"first1.txt"}},
			{RepoID: repo2.ID, PathsHint: []string{"conflict.txt", "stopped2.txt", "final2.txt"}},
		}, nil)
	f.sweep()

	// Initial worker delivers both repositories.
	if worked, err := aliceAg.RunOnce(f.ctx()); !worked || err != nil {
		t.Fatalf("alice initial delivery = (%v, %v)", worked, err)
	}
	cur := f.dossier(d.ID)
	if cur.Delivery == nil {
		t.Fatal("expected initial delivery")
	}

	// Approve review and pass required checks, then create a conflict on repo2's main before merge.
	f.sweep()
	reviewer, _ := f.pullRole(alice, domain.RunReviewer)
	f.approveReview(alice, reviewer, cur.Delivery.ArtifactSHA256, nil)
	f.passRequiredChecks(alice, f.dossier(d.ID))
	check(t, commitFile(gRepo2.root, "upstream", "conflict.txt", "main line\n"))
	f.sweep()

	// Merge lands repo1 and reopens repo2 on conflict.
	if worked, err := aliceAg.RunOnce(f.ctx()); !worked || err != nil {
		t.Fatalf("alice merge = (%v, %v)", worked, err)
	}
	f.sweep()

	// Rework worker on repo2 commits stopped2.txt and hits wall limit.
	f.advance(time.Second)
	if worked, err := aliceAg.RunOnce(f.ctx()); !worked || err != nil {
		t.Fatalf("alice stopped rework = (%v, %v)", worked, err)
	}
	f.sweep()

	// Next round runs on bob and must see stopped2.txt in repo2.
	if worked, err := bobAg.RunOnce(f.ctx()); !worked || err != nil {
		t.Fatalf("bob continuation = (%v, %v)", worked, err)
	}
	equal(t, "bob saw stopped repo2 work", bobSaw, "alice stopped repo2\n")
}

func TestStoppedCommitWithSecretWithholdsBundleFromCAS(t *testing.T) {
	f := newFleet(t)
	f.setCap(1000)
	gRepo, _, _ := protectableRepo(t)
	repo := f.registerRepo(gRepo)
	cas := t.TempDir()
	fake := fakeBinary(t)

	const marker = "-----BEGIN OPENSSH PRIVATE KEY-----\nsynthetic-test-key\n-----END OPENSSH PRIVATE KEY-----\n"

	aliceRT := &stoppedTestRuntime{
		onTurn: func(_ context.Context, req plugin.StartRequest, onEvent func(plugin.Event) error) error {
			if err := os.WriteFile(filepath.Join(req.CWD, "secret.txt"), []byte(marker), 0o600); err != nil {
				return err
			}
			if _, err := merge.RunGit(f.ctx(), req.CWD, "add", "secret.txt"); err != nil {
				return err
			}
			if _, err := merge.RunGit(f.ctx(), req.CWD, "-c", "user.name=alice", "-c", "user.email=alice@example.invalid", "commit", "-m", "secret commit"); err != nil {
				return err
			}
			return onEvent(plugin.Event{Error: &plugin.RuntimeError{Class: plugin.ErrorFailure, Message: "run_wall_exceeded"}})
		},
	}

	f.registerNode(alice, []domain.ID{repo.ID})
	f.reportProbe(alice, "pool-alice", 8, true, "", nil)
	f.heartbeat(alice, nil)
	aliceAg := nodeagent.New(nodeagent.Config{
		NodeID: alice, CASRoot: cas, RepoRoots: map[domain.ID]string{repo.ID: gRepo.root},
		Runtimes: []nodeagent.RuntimeSpec{{
			Name: "codex", PoolID: "pool-alice", Command: fake,
			ModelCapabilities: []domain.ModelCapability{{Name: "strong", Tier: domain.TierStrong}},
		}},
	}, kernelClient{f: f, node: nodePrincipal(alice)}, &stoppedTestHost{runtime: aliceRT}, nil,
		nodeagent.NewGitWorktreeManager(t.TempDir()), nil, nil, f.clock)
	check(t, aliceAg.Qualify(f.ctx()))

	d := f.openDossier("Withhold secret bundle",
		[]domain.Check{{ID: "probe", Kind: domain.CheckProbe, Spec: "true", Required: true}},
		[]domain.RepoTarget{{RepoID: repo.ID, PathsHint: []string{"secret.txt"}}}, nil)
	f.sweep()

	if worked, err := aliceAg.RunOnce(f.ctx()); !worked || err != nil {
		t.Fatalf("alice run = (%v, %v)", worked, err)
	}

	view := f.viewDossier(d.ID)
	if view.Change == nil || view.Change.PatchWithheld != domain.PatchWithheldSecretScan {
		t.Fatalf("PatchWithheld = %+v, want %q", view.Change, domain.PatchWithheldSecretScan)
	}
	err := filepath.WalkDir(cas, func(p string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() {
			return walkErr
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if strings.Contains(string(data), "OPENSSH PRIVATE KEY") {
			t.Fatalf("secret marker entered CAS file %s", p)
		}
		return nil
	})
	check(t, err)
}
