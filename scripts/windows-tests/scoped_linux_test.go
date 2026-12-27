package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestWindowsScopedResult(t *testing.T) {
	const pkg = "example.invalid/worker"
	const fail = "\x16=== RUN   TestExact\n\x16--- FAIL: TestExact (0.00s)\n\x16FAIL\n"
	const pass = "\x16=== RUN   TestExact\n\x16--- PASS: TestExact (0.00s)\n\x16PASS\n"
	for _, tc := range []struct {
		name, stdout string
		exit         int
		exception    bool
		wantFailure  bool
	}{
		{"unavailable", "", -1, false, false},
		{"pass with stderr", pass, 0, false, false},
		{"unlisted failure", fail, 1, false, true},
		{"listed exception", fail, 1, true, false},
		{"passing exception", pass, 0, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			launcher := filepath.Join(dir, "launcher")
			wire, err := json.Marshal(map[string]any{
				"Stdout": tc.stdout, "Stderr": "diagnostic on stderr\n", "ExitCode": tc.exit,
			})
			if err != nil {
				t.Fatal(err)
			}
			script := "#!/bin/sh\ncat <<'RESULT'\ntrue\n" + string(wire) + "\nRESULT\n"
			if err := os.WriteFile(launcher, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			var out strings.Builder
			var r report
			exceptions := map[string]int{}
			if tc.exception {
				exceptions[pkg+" TestExact"] = 1
			}
			runDeliveryPackage(t.Context(), &out, &r, &workerPackage{ImportPath: pkg}, dir, launcher, exceptions)
			if (len(r.failures) > 0) != tc.wantFailure {
				t.Errorf("failures = %v, want failure %v", r.failures, tc.wantFailure)
			}
			if got := strings.Contains(out.String(), "\n--- FAIL: TestExact\n"); got != (tc.stdout == fail && !tc.exception) {
				t.Errorf("unexpected ledger failure lines in %q", out.String())
			}
			if tc.exit == -1 && (len(r.notes) != 1 || !strings.Contains(r.notes[0], "could not start")) {
				t.Errorf("missing startup note: %v", r.notes)
			}
		})
	}
}

func TestWindowsScopedSelection(t *testing.T) {
	t.Chdir(t.TempDir())
	const module = "github.com/teuet/teuet"
	for path, contents := range map[string]string{
		"go.mod":                                    "module " + module + "\ngo 1.25\n",
		"cmd/teuet/main.go":                         "package main\nfunc main() {}\n",
		"internal/plugin/helper.go":                 "package plugin\n",
		"internal/plugin/helper_test.go":            "package plugin\n",
		"internal/merge/merge.go":                   "package merge\n",
		"internal/cas/cas.go":                       "package cas\n",
		"internal/cli/cli.go":                       "package cli\n",
		"internal/nodeagent/verify_windows_test.go": "package nodeagent\nimport \"testing\"\nfunc TestSelected(t *testing.T) {}\n",
		"internal/nodeagent/verify_linux_test.go":   "package nodeagent\nimport \"testing\"\nfunc TestLinux(t *testing.T) {}\n",
		"internal/nodeagent/other_test.go":          "package nodeagent\nimport \"testing\"\nfunc TestOther(t *testing.T) {}\n",
		"plugins/runtime/bridge/bridge.go":          "package bridge\nimport _ \"" + module + "/internal/plugin\"\n",
		"plugins/runtime/adapter/adapter_test.go":   "package adapter_test\nimport _ \"" + module + "/plugins/runtime/bridge\"\n",
		"plugins/runtime/unrelated/check_test.go":   "package unrelated\n",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name        string
		files, want []string
	}{
		{"production and changed nodeagent tests", []string{"internal/plugin/helper.go", "internal/nodeagent/verify_windows_test.go", "internal/nodeagent/verify_linux_test.go"},
			[]string{"internal/nodeagent:^(TestSelected)$", "internal/plugin", "plugins/runtime/adapter"}},
		{"plugin test only", []string{"internal/plugin/helper_test.go"}, []string{"internal/plugin"}},
		{"adapter fixture only", []string{"plugins/runtime/unrelated/testdata/example.json"}, []string{"plugins/runtime/unrelated"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			packages, err := scopedPackages(t.Context(), t.TempDir(), tc.files)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, pkg := range packages {
				name := strings.TrimPrefix(pkg.ImportPath, module+"/")
				if pkg.pattern != "" {
					name += ":" + pkg.pattern
				}
				got = append(got, name)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("selected %v, want %v", got, tc.want)
			}
		})
	}
}

func TestWindowsStageCheckout(t *testing.T) {
	t.Chdir(t.TempDir())
	write := func(path, data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git := func(args ...string) {
		t.Helper()
		if err := localCommand(t.Context(), "git", args...).Run(); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q")
	write(".gitattributes", "*.fixture text eol=lf\n")
	write("source.go", "first\nsecond\n")
	write("sample.fixture", "first\nsecond\n")
	git("-c", "core.autocrlf=input", "add", ".")
	git("-c", "user.name=Example", "-c", "user.email=user@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
	write("source.go", "dirty\n")

	root := t.TempDir()
	checkout := filepath.Join(root, "checkout")
	if err := stageCheckout(t.Context(), root, checkout); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"source.go":      "first\r\nsecond\r\n",
		"sample.fixture": "first\nsecond\n",
	} {
		got, err := os.ReadFile(filepath.Join(checkout, name))
		if err != nil || string(got) != want {
			t.Errorf("staged %s = %q, %v, want %q", name, got, err, want)
		}
	}
}
