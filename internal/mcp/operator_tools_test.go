package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

// TestMCPOperatorToolsMapToEndpoints drives every operator tool over the stdio protocol
// against a human-scoped token and checks each one reaches exactly the one fake-L0 endpoint it
// is documented to call, and only that one (SPEC goal O8.KR2 requirement 1).
func TestMCPOperatorToolsMapToEndpoints(t *testing.T) {
	cases := []struct {
		tool    string
		args    map[string]any
		counter func(*fakeKernel) int
	}{
		{"progress", map[string]any{}, func(f *fakeKernel) int { return f.nowCalls }},
		{"dispatch", map[string]any{"kr_id": "kr-1", "owner": ownerID, "intent": map[string]any{"goal": "do it"}}, func(f *fakeKernel) int { return f.createDossierCalls }},
		{"steer", map[string]any{"DossierID": dossierID, "Kind": "info"}, func(f *fakeKernel) int { return f.applySteerCalls }},
		{"answer", map[string]any{"AskID": "ask-1", "Option": "approve"}, func(f *fakeKernel) int { return f.answerAskCalls }},
		{"findings", map[string]any{"FindingID": "finding-1", "Action": "acted"}, func(f *fakeKernel) int { return f.decideFindingCalls }},
		{"node_health", map[string]any{}, func(f *fakeKernel) int { return f.nowCalls }},
	}
	for _, c := range cases {
		t.Run(c.tool, func(t *testing.T) {
			fk := newFakeKernel()
			client := newFakeServer(t, fk, "human-secret")
			server, err := NewServer(context.Background(), client)
			if err != nil {
				t.Fatal(err)
			}
			responses := driveStdio(t, server, rpcLine(t, 1, "tools/call", map[string]any{"name": c.tool, "arguments": c.args}))
			result := toolResult(t, responses[0])
			if result.IsError {
				t.Fatalf("%s returned an error: %+v", c.tool, result)
			}
			total := fk.nowCalls + fk.goalsViewCalls + fk.createDossierCalls + fk.applySteerCalls + fk.answerAskCalls + fk.decideFindingCalls
			if total != 1 || c.counter(fk) != 1 {
				t.Fatalf("%s: want exactly one call to its own endpoint, got now=%d goals=%d dossier=%d steer=%d answer=%d finding=%d",
					c.tool, fk.nowCalls, fk.goalsViewCalls, fk.createDossierCalls, fk.applySteerCalls, fk.answerAskCalls, fk.decideFindingCalls)
			}
		})
	}
}

// TestMCPOperatorToolsDeniedForNodeToken confirms a node-scoped token's tools/list carries
// none of the six operator tool names (SPEC goal O8.KR2 requirement 4). On main this already
// holds trivially, since node mode has no operator tools at all; this test is a guard against a
// future change widening node scope, not evidence of new code.
func TestMCPOperatorToolsDeniedForNodeToken(t *testing.T) {
	fk := newFakeKernel()
	server, err := NewServer(context.Background(), newFakeServer(t, fk, "node-secret"))
	if err != nil {
		t.Fatal(err)
	}
	responses := driveStdio(t, server, rpcLine(t, 1, "tools/list", nil))
	if len(responses) != 1 || responses[0].Error != nil {
		t.Fatalf("tools/list: %+v", responses)
	}
	var result toolsListResult
	if err := json.Unmarshal(responses[0].Result, &result); err != nil {
		t.Fatal(err)
	}
	operatorNames := []string{"progress", "dispatch", "steer", "answer", "findings", "node_health"}
	for _, tool := range result.Tools {
		if slices.Contains(operatorNames, tool.Name) {
			t.Fatalf("node token's tools/list carries operator tool %q: %+v", tool.Name, result.Tools)
		}
	}
}

// TestMCPNodeHealthReportsStraysBytesLoad confirms node_health reports, per node, the running
// and target version from the node heartbeat fields Now already carries, plus a Reading for
// stray processes, root bytes, and load average that reports unavailable with a reason (K7)
// until the orphan-reaper item wires those onto the heartbeat (SPEC goal O8.KR2 requirement 2).
func TestMCPNodeHealthReportsStraysBytesLoad(t *testing.T) {
	fk := newFakeKernel()
	nodes := []domain.NodeStatus{
		{ID: nodeID, Version: "v0.8.0", Healthy: true},
		{ID: domain.ID("node-2"), Version: "v0.7.9", Healthy: false},
		{ID: domain.ID("node-3"), SupervisorOnly: true},
	}
	fk.now = domain.NowView{Nodes: domain.Reading[[]domain.NodeStatus]{Value: &nodes}, TargetVersion: "v0.8.0"}
	client := newFakeServer(t, fk, "human-secret")
	server, err := NewServer(context.Background(), client)
	if err != nil {
		t.Fatal(err)
	}

	responses := driveStdio(t, server, rpcLine(t, 1, "tools/call", map[string]any{"name": "node_health", "arguments": map[string]any{}}))
	result := toolResult(t, responses[0])
	if result.IsError {
		t.Fatalf("node_health returned an error: %+v", result)
	}
	var reports []NodeHealth
	if err := json.Unmarshal([]byte(result.Content[0].Text), &reports); err != nil {
		t.Fatal(err)
	}
	if len(reports) != len(nodes) {
		t.Fatalf("got %d node health reports, want %d: %+v", len(reports), len(nodes), reports)
	}
	for i, want := range nodes {
		got := reports[i]
		if got.NodeID != want.ID || got.Version != want.Version || got.Healthy != want.Online() || got.SupervisorOnly != want.SupervisorOnly {
			t.Fatalf("report %d = %+v, want node %+v", i, got, want)
		}
		if got.TargetVersion != "v0.8.0" {
			t.Fatalf("report %d target version = %q, want v0.8.0", i, got.TargetVersion)
		}
		if got.Strays.Unavailable == "" || got.Bytes.Unavailable == "" || got.LoadAverage.Unavailable == "" {
			t.Fatalf("report %d did not mark strays/bytes/load_average unavailable with a reason: %+v", i, got)
		}
		if got.Strays.Value != nil || got.Bytes.Value != nil || got.LoadAverage.Value != nil {
			t.Fatalf("report %d reported a strays/bytes/load_average value L0 cannot back yet: %+v", i, got)
		}
	}
	if fk.nowCalls != 1 {
		t.Fatalf("node_health called Now %d times, want 1", fk.nowCalls)
	}
}

// TestSetupSkillCommandsExist checks every `teuet …` command line in
// docs/skills/teuet-setup/SKILL.md is a command the real CLI recognizes (SPEC goal O8.KR2
// requirement 3): each parses successfully with `--help` appended, except the bare `teuet mcp`
// line, which `mcp` does not support (SPEC: it takes no arguments at all, not even --help) and
// which this test must not actually run to completion (it would block serving stdio). Run bare
// in this test's unjoined, uninitialized home instead, it fails past argument parsing, at
// resolving a ledger to talk to — proof `mcp` was recognized as a command, not that --help
// worked. It runs the real built binary (not internal/cli directly: that package imports this
// one, so an in-process call here would be an import cycle) exactly like integration/cli_test.go
// does.
func TestSetupSkillCommandsExist(t *testing.T) {
	repoRoot := filepath.Join("..", "..") // go test runs in this package's directory
	path := filepath.Join(repoRoot, "docs", "skills", "teuet-setup", "SKILL.md")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	lines := teuetCommandLines(string(data))
	if len(lines) == 0 {
		t.Fatal("found no `teuet …` command lines in the skill")
	}
	bin := buildTeuetBinary(t, repoRoot)
	for _, line := range lines {
		// --runtime is parsed before --help, so its variable needs a value of the documented form.
		fields := strings.Fields(strings.ReplaceAll(line, `"$TEUET_RUNTIME_SPEC"`, `{"name":"claude","command":"teuet-runtime-claude"}`))
		args := fields[1:] // drop the leading "teuet"
		t.Run(line, func(t *testing.T) {
			if len(args) == 1 && args[0] == "mcp" {
				// A throwaway, never-initialized $HOME: `mcp` is recognized as a command and
				// reaches ledger resolution, which is the failure this test expects, rather
				// than an "unknown command" error or ever blocking on stdio.
				home := []string{"--home", filepath.Join(t.TempDir(), "unjoined")}
				_, stderr, err := runTeuet(t, bin, append(home, args...))
				if err == nil || !strings.Contains(stderr, "no ledger here") {
					t.Fatalf("`teuet mcp` was not recognized as the mcp command: err=%v stderr=%q", err, stderr)
				}
				return
			}
			stdout, stderr, err := runTeuet(t, bin, append(args, "--help"))
			if err != nil {
				t.Fatalf("`teuet %s --help` failed: %v\nstdout: %s\nstderr: %s", strings.Join(args, " "), err, stdout, stderr)
			}
		})
	}
}

// buildTeuetBinary builds the real CLI once per test run into a temp directory.
func buildTeuetBinary(t *testing.T, repoRoot string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "teuet")
	ctx, cancel := context.WithTimeout(context.Background(), testcmd.WaitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-buildvcs=false", "-o", path, "./cmd/teuet")
	cmd.Dir = repoRoot
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build teuet: %v\n%s", err, out)
	}
	return path
}

// runTeuet runs the built binary with args (plus any extra, appended after) and an empty
// stdin (so a bare `teuet mcp`, were it ever reached, would see immediate EOF rather than
// block).
func runTeuet(t *testing.T, bin string, args []string, extra ...string) (stdout, stderr string, err error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testcmd.WaitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, append(append([]string{}, args...), extra...)...)
	cmd.Stdin = strings.NewReader("")
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err = cmd.Run()
	return out.String(), errOut.String(), err
}

// teuetCommandLines extracts every line that is a literal `teuet …` CLI invocation from a
// fenced shell code block (```sh ... ```), skipping JSON config snippets, prose, and inline
// code spans — a mention of `teuet mcp` inside a sentence is not itself an invocation to probe.
func teuetCommandLines(doc string) []string {
	var lines []string
	fenced, shell := false, false
	for _, raw := range strings.Split(doc, "\n") {
		line := strings.TrimSpace(raw)
		if lang, ok := strings.CutPrefix(line, "```"); ok {
			if fenced {
				fenced, shell = false, false
			} else {
				fenced, shell = true, lang == "sh" || lang == "bash" || lang == ""
			}
			continue
		}
		if fenced && shell && strings.HasPrefix(line, "teuet ") {
			lines = append(lines, line)
		}
	}
	return lines
}
