package nodeagent

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// writeScopedFixtureModule builds a tiny throwaway Go module with four packages:
// "a" (will be the changed package), "b" (imports a, a reverse dependency), "c"
// (imports b, a transitive reverse dependency), and "d" (imports nothing related,
// must stay out of scope).
func writeScopedFixtureModule(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	write := func(rel, content string) {
		path := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	write("go.mod", "module example.invalid/scoped\n\ngo 1.21\n")
	write("a/a.go", "package a\n\nfunc A() int { return 1 }\n")
	write("b/b.go", "package b\n\nimport \"example.invalid/scoped/a\"\n\nfunc B() int { return a.A() }\n")
	write("c/c.go", "package c\n\nimport \"example.invalid/scoped/b\"\n\nfunc C() int { return b.B() }\n")
	write("d/d.go", "package d\n\nfunc D() int { return 1 }\n")
	return dir
}

// TestVerifierRunsScopedPackagesOnly proves the scoped verifier computes a package
// set bounded to the delivery's own changed packages plus their reverse
// dependencies, not the whole module (SPEC §4, requirement 1).
func TestVerifierRunsScopedPackagesOnly(t *testing.T) {
	t.Parallel()
	dir := writeScopedFixtureModule(t)
	pkgs, err := ScopedTestPackages(context.Background(), dir, []string{"a/a.go"})
	if err != nil {
		t.Fatalf("ScopedTestPackages: %v", err)
	}
	want := []string{"example.invalid/scoped/a", "example.invalid/scoped/b", "example.invalid/scoped/c"}
	slices.Sort(pkgs)
	if !slices.Equal(pkgs, want) {
		t.Fatalf("scoped packages = %v, want %v (package d must stay out of scope)", pkgs, want)
	}
	if slices.Contains(pkgs, "example.invalid/scoped/d") {
		t.Fatalf("scoped packages must not include an unrelated package: %v", pkgs)
	}
}

// TestScopedTestPackagesNoGoFilesChanged proves a delivery that touches no Go file
// (docs, fixtures) scopes to nothing, so the caller falls back to its own required
// probes alone instead of running `go test` with no packages.
func TestScopedTestPackagesNoGoFilesChanged(t *testing.T) {
	dir := writeScopedFixtureModule(t)
	pkgs, err := ScopedTestPackages(context.Background(), dir, []string{"README.md"})
	if err != nil {
		t.Fatalf("ScopedTestPackages: %v", err)
	}
	if len(pkgs) != 0 {
		t.Fatalf("scoped packages = %v, want none", pkgs)
	}
}

func TestScopedTestPackagesGoFixtures(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, file string
		root       bool
		want       []string
	}{
		{name: "top level without owner", file: "testdata/input.go"},
		{name: "top level with owner", file: "testdata/input.go", root: true, want: []string{"example.invalid/scoped"}},
		{name: "nested without owner", file: "scripts/testdata/nested/input.go"},
		{name: "beside package", file: "a/testdata/input.go", want: []string{"example.invalid/scoped/a"}},
		{name: "ancestor package", file: "a/helpers/testdata/nested/input.go", root: true, want: []string{"example.invalid/scoped/a"}},
		{name: "underscore directory", file: "a/_hidden/nested/input.go"},
		{name: "dot directory", file: "a/.hidden/nested/input.go"},
		{name: "package name contains testdata", file: "testdata-tools/input.go", want: []string{"example.invalid/scoped/testdata-tools"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeScopedFixtureModule(t)
			files := map[string]string{tc.file: "package input\n"}
			if tc.root {
				files["root.go"] = "package root\n"
			}
			writeFiles(t, dir, files)
			got, err := ScopedTestPackages(t.Context(), dir, []string{tc.file})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("scoped packages = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestScopedTestPackagesIncludesRuntimeSuite(t *testing.T) {
	t.Parallel()
	dir := writeScopedFixtureModule(t)
	const cmd = "plugins/runtime/codex/main.go"
	const fixture = "plugins/runtime/codex/testdata/input.go"
	writeFiles(t, dir, map[string]string{
		"plugins/runtime/approach_test.go": "package runtime_test\n",
		cmd:                                "package main\nfunc main() {}\n",
		fixture:                            "package input\n",
	})
	want := []string{"example.invalid/scoped/plugins/runtime", "example.invalid/scoped/plugins/runtime/codex"}
	for _, file := range []string{cmd, fixture} {
		got, err := ScopedTestPackages(t.Context(), dir, []string{file})
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("scoped packages for %s = %v, %v, want %v", file, got, err, want)
		}
	}
}
