package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
)

// TestUsageListsEveryOperatorCommand guards against the usage text (and, by
// extension, the README command table it mirrors) silently falling behind
// the commands the CLI actually dispatches (SPEC §14.1). Each entry here is
// a real, reachable command; if one goes missing from `usage`, this fails.
func TestUsageListsEveryOperatorCommand(t *testing.T) {
	commands := []string{
		"version",
		"init",
		"watch|serve",
		"join",
		"calibrate",
		"budget set",
		"node register|run|retire",
		"node doctor",
		"node runs",
		"node attach",
		"extension check",
		"publisher check",
		"deadman",
		"ledger backup",
		"ledger verify",
		"ledger move",
		"ledger compare",
		"objective add|priority",
		"objective renumber",
		"okr prune",
		"kr add",
		"dossier show",
		"dossier retitle",
		"dossier fold",
		"repo add|bind",
		"steer",
		"say",
		"verdict",
		"verdict deny",
		"approve",
		"reject",
		"ask open|request|answer|withdraw",
		"side-effect resolve",
		"branch checks",
		"defect report",
		"finding ack|act|dismiss",
		"blind-sample review",
		"eval add",
		"proposal show|replay|approve|reject",
		"rules",
		"rule add|again|keep|drop|rollback",
		"genome export|import",
		"genome rollback",
		"autonomy show|set",
		"status",
		"show <dossier>",
		"goals",
		"efficiency",
		"evolution",
		"metrics",
		"events",
		"team",
		"token mint|list|revoke",
		"member set|list",
		"grant add|revoke",
		"l3 brief",
		"l3 journal set|show",
		"l3 attention",
		"l3 wait",
	}
	for _, name := range commands {
		if !strings.Contains(usage, name) {
			t.Errorf("usage is missing command %q", name)
		}
	}
}

// putFakeExecutables creates an empty, executable file named for each of names in a fresh
// directory and points PATH at it only, so exec.LookPath resolves exactly that set.
func putFakeExecutables(t *testing.T, names ...string) {
	t.Helper()
	bin := t.TempDir()
	if runtime.GOOS == "windows" {
		t.Setenv("PATHEXT", ".EXE")
	}
	for _, name := range names {
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		if err := os.WriteFile(filepath.Join(bin, name), nil, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
}

// TestJoinDetectsInstalledRuntimes covers requirement 1: with no --runtime, `teuet join`
// detects the bundled runtime adapters (claude, codex, agy, grok) whose vendor CLI is on
// PATH, declares each found one with its bundled teuet-runtime-<name> adapter command, and
// reports which were found and which were skipped and why.
func TestJoinDetectsInstalledRuntimes(t *testing.T) {
	putJoinExecutables(t, "claude", "grok")

	home := t.TempDir()
	const server = "https://team.invalid"
	fake := &teamClientFake{}
	var received kernel.JoinRequest
	var candidatesSeen []nodeagent.RuntimeSpec
	fake.join = func(req kernel.JoinRequest) (kernel.JoinResult, error) {
		received = req
		return kernel.JoinResult{Member: domain.TeamMember{ID: req.MemberID}, L3Token: &domain.PrincipalToken{},
			Node: &domain.Node{ID: req.Node.ID}}, nil
	}
	dial := func(cfg api.ClientConfig) (commandClient, error) { return fake, nil }
	discover := func(_ context.Context, _ plugin.Host, candidates []nodeagent.RuntimeSpec) ([]nodeagent.DiscoveredRuntime, error) {
		candidatesSeen = candidates
		results := make([]nodeagent.DiscoveredRuntime, len(candidates))
		for i, c := range candidates {
			results[i] = nodeagent.DiscoveredRuntime{Spec: c, Qualified: true}
		}
		return results, nil
	}

	var stdout, stderr bytes.Buffer
	args := []string{"--home", home, "join", server, "--no-service", "--token-file", joinTokenFile(t, "invite"), "--member", "member-1", "--node", "node-1", "--json"}
	if code := runCLI(t.Context(), args, &stdout, &stderr, dial, watchDeps{}, discover); code != 0 {
		t.Fatalf("join exit=%d stdout=%s stderr=%s", code, &stdout, &stderr)
	}

	if len(candidatesSeen) != 2 || candidatesSeen[0].Name != "claude" || candidatesSeen[0].Command != "teuet-runtime-claude" ||
		candidatesSeen[1].Name != "grok" || candidatesSeen[1].Command != "teuet-runtime-grok" {
		t.Fatalf("detected candidates = %+v, want claude and grok declared with their bundled adapter command", candidatesSeen)
	}
	if strings.Join(received.Node.Runtimes, ",") != "claude,grok" {
		t.Fatalf("join request declared runtimes = %v, want exactly the detected ones", received.Node.Runtimes)
	}

	out := stdout.String()
	for _, found := range []string{"claude", "grok"} {
		if !strings.Contains(out, "runtime "+found) || !strings.Contains(out, "found") {
			t.Fatalf("output did not report %s as found: %s", found, out)
		}
	}
	for _, skipped := range []string{"codex", "agy"} {
		if !strings.Contains(out, "runtime "+skipped) || !strings.Contains(out, "skipped") {
			t.Fatalf("output did not report %s as skipped with a reason: %s", skipped, out)
		}
	}
}

// TestJoinExplicitRuntimeWins covers requirement 2: an explicit --runtime still wins over
// auto-detection, even when a bundled runtime's CLI is present on PATH.
func TestJoinExplicitRuntimeWins(t *testing.T) {
	putJoinExecutables(t, "claude")

	home := t.TempDir()
	const server = "https://team.invalid"
	fake := &teamClientFake{}
	var received kernel.JoinRequest
	var candidatesSeen []nodeagent.RuntimeSpec
	fake.join = func(req kernel.JoinRequest) (kernel.JoinResult, error) {
		received = req
		return kernel.JoinResult{Member: domain.TeamMember{ID: req.MemberID}, L3Token: &domain.PrincipalToken{},
			Node: &domain.Node{ID: req.Node.ID}}, nil
	}
	dial := func(cfg api.ClientConfig) (commandClient, error) { return fake, nil }
	discover := func(_ context.Context, _ plugin.Host, candidates []nodeagent.RuntimeSpec) ([]nodeagent.DiscoveredRuntime, error) {
		candidatesSeen = candidates
		results := make([]nodeagent.DiscoveredRuntime, len(candidates))
		for i, c := range candidates {
			results[i] = nodeagent.DiscoveredRuntime{Spec: c, Qualified: true}
		}
		return results, nil
	}

	var stdout, stderr bytes.Buffer
	args := []string{"--home", home, "join", server, "--no-service", "--token-file", joinTokenFile(t, "invite"), "--member", "member-1", "--node", "node-1",
		"--runtime", "custom=my-custom-cli", "--json"}
	if code := runCLI(t.Context(), args, &stdout, &stderr, dial, watchDeps{}, discover); code != 0 {
		t.Fatalf("join exit=%d stdout=%s stderr=%s", code, &stdout, &stderr)
	}

	if len(candidatesSeen) != 1 || candidatesSeen[0].Name != "custom" || candidatesSeen[0].Command != "my-custom-cli" {
		t.Fatalf("explicit --runtime did not win: candidates = %+v", candidatesSeen)
	}
	if strings.Join(received.Node.Runtimes, ",") != "custom" {
		t.Fatalf("join request declared runtimes = %v, want exactly the explicit one", received.Node.Runtimes)
	}
	if strings.Contains(stdout.String(), "runtime claude") {
		t.Fatalf("explicit --runtime still ran auto-detection: %s", stdout.String())
	}
}

func TestNoDossierBudgetCommand(t *testing.T) {
	if strings.Contains(usage, "dossier budget") {
		t.Fatal("usage still lists removed command \"dossier budget\"")
	}
	if _, err := parseOperator([]string{"dossier", "budget", "--dossier", "d-1", "--base-rev", "3", "--cost-cap", "10"}); err == nil {
		t.Fatal("expected \"dossier budget\" to be rejected as an unknown command")
	}
}

func TestNoDossierAddCommand(t *testing.T) {
	if strings.Contains(usage, "dossier add") {
		t.Fatal("usage still lists removed command \"dossier add\"")
	}
	var stdout, stderr bytes.Buffer
	code := Run(t.Context(), []string{"dossier", "add", "--kr", "kr-1", "--goal", "Ship"}, nil, &stdout, &stderr)
	msg := strings.TrimSpace(stderr.String())
	if code == 0 || stdout.Len() != 0 || !strings.Contains(msg, "teuet do --detach") || strings.Contains(msg, "\n") {
		t.Fatalf("dossier add exit=%d stdout=%q stderr=%q, want one-line refusal naming teuet do --detach", code, stdout.String(), stderr.String())
	}
}

func TestCommandsWithoutProjectLedger(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("TEUET_HOME", "")
	t.Setenv("TEUET_L3_SESSION", "")
	t.Chdir(home)

	const token = "bearer-fixture"
	tokenFile := filepath.Join(home, "alice.token")
	if err := writePrivateLine(tokenFile, token); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/v1/auth/me":
			_ = json.NewEncoder(w).Encode(api.AuthMeResponse{Auth: domain.AuthenticatedPrincipal{Principal: testActor}})
		case "/api/v1/views/team":
			_ = json.NewEncoder(w).Encode(domain.TeamView{ContractVersion: domain.ReadContractVersion})
		case "/api/v1/l3/wait":
			jsonResult(w, domain.WaitInboxResult{Owner: "alice", Cursor: 7})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	repo := t.TempDir()
	if _, err := merge.RunGit(t.Context(), repo, "init", "-q"); err != nil {
		t.Fatal(err)
	}
	backup := t.TempDir()
	if _, err := runLedgerBackup(t.Context(), newTestLedgerHome(t), backup, 0, fixedClock{}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		dir  string
		args []string
		code int
		want string
	}{
		{"root server flags", home, []string{"--server", server.URL, "--token-file", tokenFile, "team"}, 0, "Team"},
		{"wait server flag in checkout", repo, []string{"l3", "wait", "--server", server.URL, "--token-file", tokenFile, "--owner", "alice", "--after", "0", "--json"}, 0, `"cursor": 7`},
		{"verify backup", home, []string{"ledger", "verify", backup}, 0, "Newest good snapshot"},
		{"verify help", home, []string{"ledger", "verify", "--help"}, 0, "ledger verify"},
		{"backup help", home, []string{"ledger", "backup", "--help"}, 0, "ledger backup"},
		{"calibrate help", home, []string{"calibrate", "--help"}, 0, "calibrate"},
		{"route help", home, []string{"route", "--help"}, 0, "none to remove all entries"},
		{"route without entries", home, []string{"route", "d-1"}, 2, "none alone removes all entries"},
		{"local team", repo, []string{"team"}, 1, errNoProjectHome.Error()},
		{"local backup", home, []string{"ledger", "backup", "--to", backup}, 1, errNoProjectHome.Error()},
		{"local calibration", home, []string{"calibrate"}, 1, errNoProjectHome.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(tc.dir)
			var stdout, stderr bytes.Buffer
			code := Run(t.Context(), tc.args, nil, &stdout, &stderr)
			if code != tc.code || !strings.Contains(stdout.String()+stderr.String(), tc.want) {
				t.Fatalf("exit %d, stdout %q, stderr %q", code, &stdout, &stderr)
			}
			if _, err := os.Stat(filepath.Join(home, ".teuet")); !os.IsNotExist(err) {
				t.Fatalf("unexpected ledger home: %v", err)
			}
		})
	}
}
