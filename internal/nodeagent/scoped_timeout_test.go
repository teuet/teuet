package nodeagent

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

// Go still computes the package scope. The wrapper supplies a completed timeout
// report and records the deadline argument without waiting for any timer.
func scopedTimeoutGo(t *testing.T) string {
	t.Helper()
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	logPath := filepath.Join(bin, "go-args")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("REAL_GO", realGo)
	t.Setenv("GO_ARGS_LOG", logPath)
	writeFiles(t, bin, map[string]string{"go": `#!/bin/sh
case "$1" in
test)
  echo "$*" >> "$GO_ARGS_LOG"
  printf 'panic: test timed out after 40m0s\n\trunning tests:\n\t\tTestDouble (40m0s)\n\nFAIL\texample.invalid/m/b\t2400.01s\nFAIL\n'
  exit 1
  ;;
vet)
  echo "$*" >> "$GO_ARGS_LOG"
  exit 0
  ;;
esac
exec "$REAL_GO" "$@"
`})
	if err := os.Chmod(filepath.Join(bin, "go"), 0o700); err != nil {
		t.Fatal(err)
	}
	return logPath
}

func assertScopedGoArgs(t *testing.T, path string, wall time.Duration, vet bool) time.Duration {
	t.Helper()
	log := strings.Split(strings.TrimSpace(readFile(t, filepath.Dir(path), filepath.Base(path))), "\n")
	if vet {
		i := slices.Index(log, "vet ./...")
		if i < 0 {
			t.Fatalf("item probe command changed: %q", log)
		}
		log = slices.Delete(log, i, i+1)
	}
	if len(log) != 1 {
		t.Fatalf("expected one scoped Go test, got %q", log)
	}
	for _, arg := range strings.Fields(log[0]) {
		if value, ok := strings.CutPrefix(arg, "-timeout="); ok {
			limit, err := time.ParseDuration(value)
			if err != nil || limit <= 0 || limit >= wall {
				t.Fatalf("test timeout %q must fit within run wall budget %s", value, wall)
			}
			return limit
		}
	}
	t.Fatalf("no test timeout in %q", log[0])
	return 0
}

func TestVerifierReportsDeclaredAndUndeclaredScopedTimeout(t *testing.T) {
	for _, declared := range []bool{true, false} {
		name := "undeclared"
		checks := []domain.Check{{ID: "vet", Kind: domain.CheckProbe, Required: true, Spec: "go vet ./..."}}
		if declared {
			name = "declared"
			checks = append(checks, domain.Check{ID: domain.ScopedCheckID, Kind: domain.CheckProbe, Required: true, Spec: domain.ScopedCheckSpec})
		}
		t.Run(name, func(t *testing.T) {
			m := newScopedTestModule(t)
			delivery := m.branch(t, "probe", "change package b", map[string]string{
				"b/extra.go": "package b\n",
			})
			logPath := scopedTimeoutGo(t)
			casRoot := t.TempDir()
			commit, err := plugin.PutCommit(casRoot, delivery)
			if err != nil {
				t.Fatal(err)
			}
			brief, err := json.Marshal(verifyBriefPayload{
				RepoID: "repo", CommitSHA256: commit.SHA256, DeliverySHA256: commit.SHA256,
				BaseRef: "refs/heads/main", Checks: checks,
			})
			if err != nil {
				t.Fatal(err)
			}
			wall := 5 * time.Minute
			run := domain.Run{ID: "verifier", Role: domain.RunVerifier, DossierID: ptr(domain.ID("item")), IntentRev: 1, LeaseEpoch: 1}
			client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{Leased: true, Run: &run, Brief: string(brief), WallCap: &wall}}}
			a := New(Config{NodeID: "node", CASRoot: casRoot, RepoRoots: map[domain.ID]string{"repo": m.repo}},
				client, nil, NewGitWorktreeManager(t.TempDir()), nil, plugin.NewCommandVerifier(casRoot), fixedClock{baseTime})
			if worked, err := a.RunOnce(t.Context()); !worked || err != nil {
				t.Fatalf("verifier RunOnce = (%t, %v)", worked, err)
			}
			if len(client.receipts) != 1 {
				t.Fatalf("expected one verifier receipt, got %v", client.receipts)
			}
			probes := client.receipts[0].Probes
			if !slices.ContainsFunc(probes, func(p kernel.ProbeEvidence) bool {
				return p.CheckID == domain.ScopedCheckID && p.Result == domain.VerificationInconclusive &&
					p.ScopedTimeout != nil && slices.Equal(p.ScopedTimeout.Tests, []string{"example.invalid/m/b: TestDouble"})
			}) {
				t.Fatalf("missing inconclusive scoped timeout: %+v", probes)
			}
			assertScopedGoArgs(t, logPath, wall, true)
		})
	}
}
