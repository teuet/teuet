package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestWindowsScopedResult(t *testing.T) {
	const pkg = "example.invalid/worker"
	const parent = "\x16=== RUN   TestExact\n\x16=== RUN   TestExact/sub+case\n"
	const fail = parent + "\x16--- FAIL: TestExact (0.00s)\n\x16    --- FAIL: TestExact/sub+case (0.00s)\n"
	const completeFail = fail + "\x16FAIL\n"
	const pass = parent + "\x16--- PASS: TestExact (0.00s)\n\x16    --- PASS: TestExact/sub+case (0.00s)\n\x16PASS\n"
	const timeout = "\x16=== RUN   TestSlow\npanic: test timed out after 1m35s\n"
	const wavering = "TestExact/sub+case: wavering"
	const repeated = "--- FAIL: TestExact/sub+case"
	type result struct {
		Stdout   string
		ExitCode int
		Timeout  time.Duration
	}
	for _, tc := range []struct {
		name        string
		first       result
		retry       *result
		exception   bool
		wantFailure bool
		want        []string
	}{
		{name: "could not start test program", first: result{ExitCode: -1}, wantFailure: true, want: []string{"could not start"}},
		{name: "pass with stderr", first: result{Stdout: pass}},
		{name: "wavering", first: result{Stdout: completeFail, ExitCode: 1}, retry: &result{Stdout: pass}, want: []string{wavering}},
		{name: "repeated", first: result{Stdout: completeFail, ExitCode: 1}, retry: &result{Stdout: completeFail, ExitCode: 1}, wantFailure: true, want: []string{repeated}},
		{name: "timeout", first: result{Stdout: timeout, ExitCode: 2}, wantFailure: true, want: []string{"not finished", "running TestSlow"}},
		{name: "failure before timeout", first: result{Stdout: fail + timeout, ExitCode: 2}, retry: &result{Stdout: completeFail, ExitCode: 1}, wantFailure: true, want: []string{"not finished", repeated}},
		{name: "launcher timeout", first: result{Stdout: "\x16=== RUN   TestSlow\n", ExitCode: -1, Timeout: 100 * time.Second}, wantFailure: true, want: []string{"not finished"}},
		{name: "listed exception", first: result{Stdout: completeFail, ExitCode: 1}, exception: true, want: []string{"listed exception"}},
		{name: "passing exception", first: result{Stdout: pass}, exception: true, wantFailure: true, want: []string{"passed. Remove"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			launcher := filepath.Join(dir, "launcher")
			writeResult := func(r result) string {
				t.Helper()
				wire, err := json.Marshal(struct {
					result
					Stderr string
				}{r, "diagnostic on stderr\n"})
				if err != nil {
					t.Fatal(err)
				}
				return "cat <<'RESULT'\ntrue\n" + string(wire) + "\nRESULT\n"
			}
			// The isolated retry must follow the first run.
			// A successful retry also proves the same binary and exact selector were used.
			script := `#!/bin/sh
case "$1" in
other.test.exe)
` + writeResult(result{Stdout: pass}) + `;;
worker.test.exe)
case "$5" in
'') touch first-done
` + writeResult(tc.first) + `;;
*) touch retried
`
			if tc.retry != nil {
				script += `[ "$5" = '-test.run=^TestExact$/^sub\+case$' ] && [ -f first-done ] || exit 1
` + writeResult(*tc.retry)
			}
			script += ";;\nesac\n;;\nesac\n"
			if err := os.WriteFile(launcher, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			exceptions := map[string]int{}
			if tc.exception {
				exceptions[pkg+" TestExact/sub+case"] = 1
			}
			packages := []*workerPackage{{ImportPath: pkg}, {ImportPath: "example.invalid/other"}}
			var out strings.Builder
			var summary deliveryResult
			err := summary.runGroup(t.Context(), &out, packages, dir, launcher, exceptions)
			code := summary.finish(&out, err)
			if (code != 0) != tc.wantFailure {
				t.Errorf("error = %v, want failure %v; output:\n%s", err, tc.wantFailure, &out)
			}
			if tc.name == "timeout" && !strings.HasSuffix(out.String(), "Windows tests not finished: "+pkg+" TestSlow.\n") {
				t.Errorf("missing unfinished test in %q", &out)
			}
			if tc.name == "pass with stderr" && !strings.HasSuffix(out.String(), "Windows passed 4 tests and subtests.\n") {
				t.Errorf("missing passing count in %q", &out)
			}
			for _, want := range tc.want {
				if !strings.Contains(out.String(), want) {
					t.Errorf("missing %q in %q", want, &out)
				}
			}
			if strings.Contains(out.String(), "\n--- FAIL: ") != slices.Contains(tc.want, repeated) {
				t.Errorf("unexpected ledger failure lines in %q", &out)
			}
			_, err = os.Stat(filepath.Join(dir, "retried"))
			if (err == nil) != (tc.retry != nil) {
				t.Errorf("retry marker: %v, want retry %v", err, tc.retry != nil)
			}
		})
	}
}

func TestWindowsScopedGroups(t *testing.T) {
	var names []string
	for i := range 101 {
		names = append(names, "TestCase"+strconv.Itoa(i))
	}
	groups := testGroups([]*workerPackage{{tests: names, priority: names[98:]}})
	if !slices.Equal(groups[0].tests, names[98:]) {
		t.Fatal("priority tests must be scheduled first")
	}
	var got []string
	for _, group := range groups {
		got = append(got, group.tests...)
	}
	slices.Sort(got)
	slices.Sort(names)
	if !slices.Equal(got, names) {
		t.Fatal("the groups must cover every test exactly once")
	}
}

func TestWindowsCacheTrim(t *testing.T) {
	stage := t.TempDir()
	cache := filepath.Join(stage, "cache")
	for _, size := range []int{2, 3} {
		lock, err := lockWindowsCache(t.Context(), cache)
		if err != nil {
			t.Fatal(err)
		}
		entry := filepath.Join(cache, "entry")
		if err := os.WriteFile(entry, make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := trimWindowsCache(cache, 2); err != nil {
			t.Fatal(err)
		}
		lock.Close()
		if _, err := os.Stat(entry); (size == 2 && err != nil) || (size == 3 && !os.IsNotExist(err)) {
			t.Errorf("cache entry after size %d: %v", size, err)
		}
	}
}

func TestWindowsScopedSelection(t *testing.T) {
	t.Chdir(t.TempDir())
	const module = "github.com/teuet/teuet"
	for path, contents := range map[string]string{
		"go.mod":                                    "module " + module + "\ngo 1.25\n",
		"cmd/teuet/main.go":                         "package main\nfunc main() {}\n",
		"internal/plugin/helper.go":                 "package plugin\nimport _ \"" + module + "/internal/domain\"\n",
		"internal/plugin/helper_test.go":            "package plugin\nimport \"testing\"\nfunc TestExample(t *testing.T) {}\n",
		"internal/domain/types.go":                  "package domain\n",
		"internal/merge/merge.go":                   "package merge\nimport _ \"" + module + "/internal/plugin\"\n",
		"internal/merge/merge_test.go":              "package merge\nimport \"testing\"\nfunc TestExample(t *testing.T) {}\n",
		"internal/cas/cas.go":                       "package cas\n",
		"internal/cli/cli.go":                       "package cli\n",
		"internal/nodeagent/verify_windows_test.go": "package nodeagent\nimport \"testing\"\nfunc TestSelected(t *testing.T) {}\n",
		"internal/nodeagent/verify_linux_test.go":   "package nodeagent\nimport \"testing\"\nfunc TestLinux(t *testing.T) {}\n",
		"internal/nodeagent/other_test.go":          "package nodeagent\nimport \"testing\"\nimport _ \"" + module + "/internal/merge\"\nfunc TestOther(t *testing.T) {}\n",
		"plugins/runtime/bridge/bridge.go":          "package bridge\nimport _ \"" + module + "/internal/plugin\"\n",
		"plugins/runtime/adapter/adapter_test.go":   "package adapter_test\nimport _ \"" + module + "/plugins/runtime/bridge\"\nimport \"testing\"\nfunc TestExample(t *testing.T) {}\n",
		"plugins/runtime/unrelated/check_test.go":   "package unrelated\nimport \"testing\"\nfunc TestExample(t *testing.T) {}\n",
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
			[]string{"internal/plugin", "internal/nodeagent", "internal/merge", "plugins/runtime/adapter"}},
		{"nodeagent tests only", []string{"internal/nodeagent/verify_windows_test.go", "internal/nodeagent/verify_linux_test.go"}, []string{"internal/nodeagent:^(TestSelected)$"}},
		{"production dependency", []string{"internal/merge/merge.go"}, []string{"internal/merge", "internal/nodeagent"}},
		{"non-worker dependency", []string{"internal/domain/types.go"}, []string{"internal/merge", "internal/plugin", "plugins/runtime/adapter", "internal/nodeagent"}},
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
