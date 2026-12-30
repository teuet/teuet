package nodeagent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/plugin"
)

func TestWorkerBriefScopedGoCheck(t *testing.T) {
	for _, tc := range []struct {
		name             string
		module, declared bool
	}{
		{"implicit", true, false},
		{"declared", true, true},
		{"no module", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newExternalDrill(t, "fake")
			x.bind("")
			if tc.module {
				writeFile(t, x.root, "go.mod", "module example.invalid/project\n")
				testGit(t, x.root, "add", "go.mod")
				testGit(t, x.root, "commit", "-m", "add Go module")
			}
			tip := testGit(t, x.root, "rev-parse", "refs/heads/main")
			checks := []domain.Check{{ID: "other-check", Kind: domain.CheckProbe, Required: true, Spec: "true"}}
			if tc.declared {
				checks = append(checks, domain.Check{ID: domain.ScopedCheckID, Kind: domain.CheckProbe, Required: true, Spec: domain.ScopedCheckSpec})
			}
			x.create("Update the guide", checks...)
			pull := x.pull(domain.RunWorker)
			x.node.worktrees = NewGitWorktreeManager(t.TempDir())
			w, err := x.node.prepareRuntimeWorkspace(x.ctx, *pull.Run, &pull, x.node.repoRoots())
			x.ok(err)
			req, _, _ := x.node.prepareRuntimeStart(x.ctx, *pull.Run, pull, &w, &fakeRuntime{}, false)
			prompt := req.Prompt
			if !strings.Contains(prompt, "Acceptance checks:\n- [required] other-check (probe): true") {
				t.Fatalf("missing declared probe:\n%s", prompt)
			}
			if tc.module {
				cmd := "Run from the checkout root: teuet scoped-test " + tip
				if strings.Count(prompt, string(domain.ScopedCheckID)) != 1 ||
					!strings.Contains(prompt, "scoped-go-test (probe): added when there are affected Go packages") || !strings.Contains(prompt, cmd) {
					t.Fatalf("want one runnable scoped check:\n%s", prompt)
				}
				testGit(t, req.CWD, "cat-file", "-e", tip+"^{commit}")
			} else if strings.Contains(prompt, string(domain.ScopedCheckID)) {
				t.Fatalf("scoped check in a brief without a root Go module:\n%s", prompt)
			}
		})
	}
}

func TestWorkerBriefCommandUsesOwnTeuet(t *testing.T) {
	olderDir := t.TempDir()
	if runtime.GOOS == "windows" {
		writeFile(t, olderDir, "teuet.cmd", "@echo unknown operator command 1>&2\r\n@exit /b 1\r\n")
		writeFile(t, olderDir, "sibling.cmd", "@echo sibling-from-path\r\n")
	} else {
		if err := os.WriteFile(filepath.Join(olderDir, "teuet"), []byte("#!/bin/sh\necho \"unknown operator command\" >&2\nexit 1\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(olderDir, "sibling"), []byte("#!/bin/sh\necho sibling-from-path\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", olderDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	x := newExternalDrill(t, "")
	x.bind("")
	writeFile(t, x.root, "go.mod", "module example.invalid/project\n")
	testGit(t, x.root, "add", "go.mod")
	testGit(t, x.root, "commit", "-m", "add Go module")
	tip := testGit(t, x.root, "rev-parse", "refs/heads/main")
	x.create("Update the guide", domain.Check{ID: "other-check", Kind: domain.CheckProbe, Required: true, Spec: "true"})
	pull := x.pull(domain.RunWorker)
	x.node.worktrees = NewGitWorktreeManager(t.TempDir())

	runShell := func(ctx context.Context, dir string, env []string, line string) (string, error) {
		var cmd *exec.Cmd
		if runtime.GOOS == "windows" {
			cmd = exec.CommandContext(ctx, "cmd", "/c", line)
		} else {
			cmd = exec.CommandContext(ctx, "sh", "-c", line)
		}
		cmd.Dir = dir
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}

	verifyBriefCommand := func(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
		const prefix = "Run from the checkout root: "
		_, rest, ok := strings.Cut(req.Prompt, prefix)
		if !ok {
			t.Fatalf("brief missing scoped check command:\n%s", req.Prompt)
		}
		briefCmd, _, _ := strings.Cut(rest, "\n")
		env := plugin.MergeEnv(nil, req.Env)
		out, err := runShell(ctx, req.CWD, env, briefCmd)
		if err != nil {
			t.Fatalf("brief command %q failed: %v\noutput: %s", briefCmd, err, out)
		}
		want := "own-teuet scoped-test " + tip
		if out != want {
			t.Fatalf("brief command %q output = %q, want %q", briefCmd, out, want)
		}
		// Other programs on PATH stay as they are, and the prepended directory holds only teuet.
		other, err := runShell(ctx, req.CWD, env, "sibling")
		if err != nil || other != "sibling-from-path" {
			t.Fatalf("sibling tool = %q, %v; want sibling-from-path", other, err)
		}
		firstDir, _, _ := strings.Cut(req.Env["PATH"], string(os.PathListSeparator))
		entries, err := os.ReadDir(firstDir)
		if err != nil || len(entries) != 1 || entries[0].Name() != releaseBinaryName {
			t.Fatalf("first PATH dir %q entries = %v, %v; want only %q", firstDir, entries, err, releaseBinaryName)
		}
		if err := emit(plugin.Event{SessionID: "sess-1"}); err != nil {
			return err
		}
		return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
	}

	rt := &fakeRuntime{startHandler: verifyBriefCommand}
	x.node.runtimes = map[string]plugin.Runtime{"fake": rt}

	first := x.node.executeRun(x.ctx, *pull.Run, pull)
	if len(rt.startReqs) != 1 {
		t.Fatalf("startReqs = %d, want 1", len(rt.startReqs))
	}

	resumedRun := *pull.Run
	resumedRun.ID = "run-resumed"
	resumedRun.ResumeRunID = pull.Run.ID
	resumedRun.ResumeNodeID = x.node.cfg.NodeID
	resumedRun.SessionID = "sess-1"
	resumedRun.WorktreePath = first.WorktreePath
	resumedRun.ResumeBriefDelta = "Run the scoped check again."
	x.node.executeRun(x.ctx, resumedRun, pull)
	if len(rt.resumeReqs) != 1 {
		t.Fatalf("resumeReqs = %d, want 1", len(rt.resumeReqs))
	}
}
