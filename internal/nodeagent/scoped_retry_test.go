package nodeagent

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestScopedRetryRunsOnlyNamedTests(t *testing.T) {
	const base = `package a
import ("os"; "testing")
func record(t *testing.T, tree string) {
	f, err := os.OpenFile(os.Getenv("SCOPED_CALLS"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil { t.Fatal(err) }
	defer f.Close()
	if _, err := f.WriteString(tree + " " + t.Name() + "\n"); err != nil { t.Fatal(err) }
}
func TestAlice(t *testing.T) {
	record(t, "base")
	t.Run("shared", func(t *testing.T) { t.Fatal("broken") })
}
func TestAliceExtra(t *testing.T) { record(t, "base") }
`
	delivery := strings.ReplaceAll(base, `record(t, "base")`, `record(t, "delivery")`) + `
func TestBob(t *testing.T) { record(t, "delivery"); t.Fatal("new test") }
func TestCarol(t *testing.T) {
	record(t, "delivery")
	if _, err := os.Stat("seen"); os.IsNotExist(err) {
		if err := os.WriteFile("seen", nil, 0600); err != nil { t.Fatal(err) }
		t.Fatal("first run only")
	}
}
`
	log := filepath.Join(t.TempDir(), "calls")
	t.Setenv("SCOPED_CALLS", log)
	f := newScopedFixture(t, map[string]string{"a/a_test.go": base}, map[string]string{"a/a_test.go": delivery})
	res := f.verify(t)
	calls, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.FieldsFunc(strings.TrimSpace(string(calls)), func(r rune) bool { return r == '\n' })
	slices.Sort(got)
	want := []string{"base TestAlice", "delivery TestAlice", "delivery TestAlice", "delivery TestAliceExtra",
		"delivery TestBob", "delivery TestBob", "delivery TestCarol", "delivery TestCarol"}
	if !slices.Equal(got, want) {
		t.Fatalf("test executions = %q, want %q", got, want)
	}
	ev := f.evidence(t, res)
	for _, want := range []string{"example.invalid/scoped/a.TestAlice/shared", "regressions: example.invalid/scoped/a.TestBob",
		`"wavering_tests":["TestCarol"]`} {
		if !res.Regression || !strings.Contains(ev, want) {
			t.Fatalf("regression = %t, want %q in receipt:\n%s", res.Regression, want, ev)
		}
	}
}
