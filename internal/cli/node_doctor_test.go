package cli

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/nodeagent"
)

func findDoctorCheck(t *testing.T, checks []doctorCheck, name string) doctorCheck {
	t.Helper()
	for _, check := range checks {
		if check.Name == name {
			return check
		}
	}
	t.Fatalf("no %q check among %+v", name, checks)
	return doctorCheck{}
}

// TestNodeDoctorReportsMissingGoAndLongTmpdir reproduces the two environment traps a joining
// machine hit on 2026-12-15 (go not on PATH, a TMPDIR too long for a Unix socket): both must
// surface as a failed check with a fix hint, and a healthy environment must report all ok.
func TestNodeDoctorReportsMissingGoAndLongTmpdir(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not found on this machine's PATH")
	}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not found on this machine's PATH")
	}

	t.Run("go missing from PATH is reported as fail with a hint when a bound repo is a Go module", func(t *testing.T) {
		bin := t.TempDir()
		for _, real := range []string{sh, git} {
			if err := os.Symlink(real, filepath.Join(bin, filepath.Base(real))); err != nil {
				t.Fatal(err)
			}
		}
		t.Setenv("PATH", bin)

		goRepo := t.TempDir()
		if err := os.WriteFile(filepath.Join(goRepo, "go.mod"), []byte("module example.invalid\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg := nodeRunConfig{RepoRoots: map[domain.ID]string{"repo-go": goRepo}}
		check := findDoctorCheck(t, nodeDoctorChecks(cfg, nil, nil), "tool go")
		if check.OK {
			t.Fatalf("want go reported as fail with go absent from PATH, got %+v", check)
		}
		if strings.TrimSpace(check.Hint) == "" {
			t.Fatalf("want a fix hint for the missing go tool, got %+v", check)
		}
	})

	t.Run("tool go is not checked when no bound repo is a Go module", func(t *testing.T) {
		for _, check := range nodeDoctorChecks(nodeRunConfig{}, nil, nil) {
			if check.Name == "tool go" {
				t.Fatalf("tool go must not run without a bound Go module repo, got %+v", check)
			}
		}
	})

	t.Run("a 120-byte TMPDIR is reported as fail with a hint", func(t *testing.T) {
		t.Setenv("TMPDIR", strings.Repeat("a", 120))

		check := checkTmpdir()
		if check.OK {
			t.Fatalf("want tmpdir reported as fail at 120 bytes, got %+v", check)
		}
		if strings.TrimSpace(check.Hint) == "" {
			t.Fatalf("want a fix hint for the long tmpdir, got %+v", check)
		}
	})

	t.Run("a healthy environment reports every check ok", func(t *testing.T) {
		for _, check := range nodeDoctorChecks(nodeRunConfig{}, nil, nil) {
			if !check.OK {
				t.Fatalf("check %q unexpectedly failed: %+v", check.Name, check)
			}
		}
	})
}

// TestDoctorGoOnlyForGoRepos: `go` is only required when a bound repo is itself a Go
// module, and a checkout with no origin remote is a warning, never a blocking failure.
func TestDoctorGoOnlyForGoRepos(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not found on this machine's PATH")
	}

	nonGoRepo := t.TempDir()
	if out, err := exec.Command(git, "-C", nonGoRepo, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}

	cfg := nodeRunConfig{RepoRoots: map[domain.ID]string{"repo-plain": nonGoRepo}}
	for _, check := range nodeDoctorChecks(cfg, []domain.ID{"repo-plain"}, nil) {
		if check.Name == "tool go" {
			t.Fatalf("a non-Go bound repo must not require tool go, got %+v", check)
		}
		if check.Name == "repo repo-plain" && !check.OK {
			t.Fatalf("a checkout with no origin remote must warn, not fail: %+v", check)
		}
	}
}

func TestNodeDoctorSaysFailedRuntimeIsRetried(t *testing.T) {
	cfg := nodeRunConfig{
		Runtimes: []nodeagent.RuntimeSpec{
			{Name: "codex", Command: "definitely-not-on-path-teuet-runtime"},
		},
	}
	checks := nodeDoctorChecks(cfg, nil, nil)
	check := findDoctorCheck(t, checks, "runtime codex")
	if check.OK {
		t.Fatalf("want missing runtime reported as fail, got %+v", check)
	}
	var out bytes.Buffer
	if err := writeDoctorOutput(&out, checks, false); err == nil {
		t.Fatal("want writeDoctorOutput to report an error when a runtime check fails")
	}
	got := out.String()
	for _, want := range []string{"other runtimes", "retry", "background", "circuit", "backoff"} {
		if !strings.Contains(strings.ToLower(got), want) {
			t.Errorf("doctor output %q missing %q", got, want)
		}
	}
}

func TestDoctorReportsModelTiers(t *testing.T) {
	home, cfg := nodeConfigFixture(t, `{"isolate_user_config":true,"runtimes":[{
		"name":"test","command":"sh","args":["test"],"source":"Owner benchmark","date":"2025-12-01",
		"tier_lines":{"low":10,"mid":20,"high":30,"strong":40},
		"models":[{"name":"alice","cost":2,"efforts":[
			{"name":"low","score":10},{"name":"medium","tier":"mid"},"high"
		]},{"name":"bob","efforts":[{"name":"high","score":30,"cost":2}]}]
	}]}`)
	deps := configNodeDeps(&configHost{}, &configNodeClient{})
	deps.clock = fixedClock{}
	checks, err := runNodeDoctor(t.Context(), home, nodeDoctorConfig{nodeRunConfig: cfg}, deps)
	if err != nil {
		t.Fatal(err)
	}
	var profiles []doctorCheck
	for _, c := range checks {
		if strings.HasPrefix(c.Name, "test ") {
			profiles = append(profiles, c)
		}
	}
	var out bytes.Buffer
	if err := writeDoctorOutput(&out, profiles, false); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	want := [][]string{
		{"alice@low", "score=10 cost=2 tier=low (derived)", "dominated by bob@high"},
		{"alice@medium", "score=missing cost=2 tier=mid (hand-set)"},
		{"alice@high", "score=missing cost=2 tier=low (missing)"},
		{"bob@high", "score=30 cost=2 tier=high (derived)"},
	}
	if len(lines) != len(want) {
		t.Fatalf("doctor output = %s", &out)
	}
	for i, parts := range want {
		for _, part := range append(parts, "older than 30 days", "date=2025-12-01", `source="Owner benchmark"`) {
			if !strings.Contains(lines[i], part) {
				t.Errorf("line %q missing %q", lines[i], part)
			}
		}
	}
	if strings.Contains(lines[3], "dominated") {
		t.Errorf("best profile marked dominated: %s", lines[3])
	}
}

// The connection flags are global, so doctor checks the server and credential node run would use.
func TestGlobalTargetReachesNodeDoctor(t *testing.T) {
	var authorization string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authorization = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"result":[]}`))
	}))
	defer server.Close()
	home, cfg := nodeConfigFixture(t, "{}")
	var out bytes.Buffer
	if code := Run(t.Context(), []string{"--home", home, "--server", server.URL, "--token-file", cfg.Target.tokenFile, "node", "doctor", "--node", "alice-node", "--text"},
		nil, &out, &out); code != 0 || !strings.Contains(out.String(), "reachable") || authorization != "Bearer fixture-token" {
		t.Fatalf("doctor = %d with %q: %s", code, authorization, &out)
	}
}

func TestNodeDoctorShowsRuntimeVendor(t *testing.T) {
	cfg := nodeRunConfig{
		Runtimes: []nodeagent.RuntimeSpec{
			{Name: "alice", Vendor: "example", Command: "sh", PoolID: "alice-pool", Models: []string{"fast"}},
			{Name: "bob", Command: "sh", PoolID: "bob-pool", Models: []string{"fast"}},
		},
	}
	checks := nodeDoctorChecks(cfg, nil, nil)
	alice := findDoctorCheck(t, checks, "runtime alice")
	if !alice.OK || !strings.Contains(alice.Detail, "(vendor example)") {
		t.Fatalf("runtime alice check = %+v, want ok with (vendor example)", alice)
	}
	bob := findDoctorCheck(t, checks, "runtime bob")
	if !bob.OK || !strings.Contains(bob.Detail, "(vendor bob)") {
		t.Fatalf("runtime bob check = %+v, want ok with (vendor bob)", bob)
	}
}
