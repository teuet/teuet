package nodeagent

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// combinedModule is a repository holding a small Go module: package b depends on a, c is
// independent. Every package test appends a line to marker when it runs, so a test counts
// how many times the node ran go test.
type combinedModule struct {
	repo, marker string
	checks       []domain.Check
}

func newCombinedModule(t *testing.T) combinedModule {
	t.Helper()
	m := combinedModule{repo: testRepository(t), marker: filepath.Join(t.TempDir(), "runs")}
	testFile := func(pkg, body string) string {
		return fmt.Sprintf(`package %s

import (
	"os"
	"testing"
)

func init() {
	f, _ := os.OpenFile(%q, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	f.WriteString("run\n")
	f.Close()
}

%s
`, pkg, m.marker, body)
	}
	writeFiles(t, m.repo, map[string]string{
		"go.mod":      "module example.invalid/m\n\ngo 1.21\n",
		"a/a.go":      "package a\n\nfunc Limit() int { return 10 }\n",
		"b/b.go":      "package b\n\nimport \"example.invalid/m/a\"\n\nfunc Double() int { return 2 * a.Limit() }\n",
		"b/b_test.go": testFile("b", "func TestDouble(t *testing.T) {\n\tif Double() != 20 {\n\t\tt.Fatal(Double())\n\t}\n}"),
		"c/c.go":      "package c\n\nfunc One() int { return 1 }\n",
		"c/c_test.go": testFile("c", "func TestOne(t *testing.T) {\n\tif One() != 1 {\n\t\tt.Fatal(One())\n\t}\n}"),
	})
	testGit(t, m.repo, "add", ".")
	testGit(t, m.repo, "commit", "-m", "module")
	return m
}

func (m combinedModule) runs(t *testing.T) int {
	t.Helper()
	raw, err := os.ReadFile(m.marker)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return strings.Count(string(raw), "run\n")
}

// commit simulates a human changing the checked out branch, even between merge attempts.
func (m combinedModule) commit(t *testing.T, msg string, files map[string]string) string {
	t.Helper()
	writeFiles(t, m.repo, files)
	testGit(t, m.repo, "add", ".")
	testGit(t, m.repo, "-c", "core.hooksPath="+os.DevNull, "commit", "-m", msg)
	return testGit(t, m.repo, "rev-parse", "HEAD")
}

// branch commits files on a new fleet branch cut from main and returns to main.
func (m combinedModule) branch(t *testing.T, name, msg string, files map[string]string) string {
	t.Helper()
	testGit(t, m.repo, "checkout", "-b", "fleet/"+name, "main")
	oid := m.commit(t, msg, files)
	testGit(t, m.repo, "checkout", "main")
	return oid
}

func (m combinedModule) timeline(t *testing.T) (a, b string) {
	t.Helper()
	b = m.branch(t, "bob", "add old behavior test", map[string]string{
		"b/extra_test.go": "package b\n\nimport (\n\t\"testing\"\n\n\t\"example.invalid/m/a\"\n)\n\nfunc TestDoubleIsTwice(t *testing.T) {\n\tif Double() != 2*a.Limit() {\n\t\tt.Fatal(Double())\n\t}\n}\n",
	})
	a = m.commit(t, "triple", map[string]string{
		"b/b.go":      "package b\n\nimport \"example.invalid/m/a\"\n\nfunc Double() int { return 3 * a.Limit() }\n",
		"b/b_test.go": strings.Replace(readFile(t, m.repo, "b/b_test.go"), "!= 20", "!= 30", 1),
	})
	return a, b
}

func readFile(t *testing.T, dir, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// movingGit advances main right after a passing VerifyTempRef, as if another item merged
// while go test ran.
