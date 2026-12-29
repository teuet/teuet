package cli

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
)

func TestScopedTestCommandMatchesNodeCheck(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	git := func(args ...string) string {
		t.Helper()
		out, err := merge.RunGit(t.Context(), dir, append([]string{"-c", "user.name=alice", "-c", "user.email=alice@example.invalid"}, args...)...)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(out)
	}
	write := func(path, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-b", "main")
	write("go.mod", "module example.invalid/scoped\n\ngo 1.21\n")
	write("dep/value.go", "package dep\nvar Value = 1\n")
	write("consumer/value_test.go", `package consumer
import ("testing"; "example.invalid/scoped/dep")
func TestDependencyValue(t *testing.T) {
	if dep.Value != 1 { t.Fatal("unexpected dependency value") }
}
`)
	write("other/base.go", "package other\n")
	write("other/base_test.go", "package other\nimport \"testing\"\nfunc TestOutsideScope(t *testing.T) { t.Fatal(\"outside scope\") }\n")
	git("add", "-A")
	git("commit", "-m", "base")
	base := git("rev-parse", "HEAD")
	git("branch", "worker")
	write("other/base.go", "package other\nvar TargetOnly = true\n")
	git("add", "-A")
	git("commit", "-m", "advance target")
	tip := git("rev-parse", "HEAD")
	git("switch", "worker")

	// A file the worker has yet to add changes only the dependency's package.
	write("dep/override.go", "package dep\nfunc init() { Value = 2 }\n")
	var stdout, stderr bytes.Buffer
	code := Run(t.Context(), []string{"scoped-test", tip}, nil, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "TestDependencyValue") ||
		!strings.Contains(stderr.String(), "unexpected dependency value") || strings.Contains(stderr.String(), "TestOutsideScope") {
		t.Fatalf("local check exited %d, stdout %q, stderr %q", code, stdout.String(), stderr.String())
	}
	git("add", "-A")
	git("commit", "-m", "change the dependency")
	check, err := nodeagent.ScopedVerifyCheck(t.Context(), dir, base)
	const want = "go test example.invalid/scoped/consumer example.invalid/scoped/dep"
	if err != nil || check == nil || check.Spec != want {
		t.Fatalf("node check = %+v, %v, want %q", check, err, want)
	}
	nodeResult, err := plugin.RunScopedGoTest(t.Context(), dir, os.Environ(), check.Spec, nil)
	failed := plugin.GoTestFailures(nodeResult)
	var exited *exec.ExitError
	if !errors.As(err, &exited) || nodeResult.ExitCode != code || len(failed) != 1 ||
		strings.Join(failed["example.invalid/scoped/consumer"], ",") != "TestDependencyValue" {
		t.Fatalf("node check exited %d, failed tests %v, error %v", nodeResult.ExitCode, failed, err)
	}
}
