package nodeagent

import (
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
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
					!strings.Contains(prompt, "scoped-go-test (probe): added before merge") || !strings.Contains(prompt, cmd) {
					t.Fatalf("want one runnable scoped check:\n%s", prompt)
				}
				testGit(t, req.CWD, "cat-file", "-e", tip+"^{commit}")
			} else if strings.Contains(prompt, string(domain.ScopedCheckID)) {
				t.Fatalf("scoped check in a brief without a root Go module:\n%s", prompt)
			}
		})
	}
}
