package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

// readRepoFile reads a file at the given repo-root-relative path, for docs truth checks
// against README.md, docs/SETUP.md, docs/DEPLOY.md, and CHANGELOG.md.
func readRepoFile(t *testing.T, relPath string) string {
	t.Helper()
	root := filepath.Join("..", "..") // go test runs in this package's directory
	data, err := os.ReadFile(filepath.Join(root, relPath))
	if err != nil {
		t.Fatalf("read %s: %v", relPath, err)
	}
	return strings.ReplaceAll(string(data), "\r\n", "\n")
}

func TestChangelogItemTargetsUseWorkingBranches(t *testing.T) {
	for _, line := range strings.Split(readRepoFile(t, "CHANGELOG.md"), "\n") {
		if strings.Contains(line, "--repo-target") && strings.Contains(line, `"branch":"release/`) {
			t.Errorf("CHANGELOG.md suggests a release branch as an item target: %s", strings.TrimSpace(line))
		}
	}
}

// --- shell-ish extraction of fenced `teuet …` command lines -------------------------------

// shellQuoteStateAfter reports the quote the string leaves open (0 if balanced), honoring
// double-quote backslash escapes (SPEC O8.KR1: docs commands must parse against the real CLI).
func shellQuoteStateAfter(s string) byte {
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote == '"' && c == '\\' && i+1 < len(s):
			i++
		case quote == 0 && (c == '\'' || c == '"'):
			quote = c
		case quote == '\'' && c == '\'':
			quote = 0
		case quote == '"' && c == '"':
			quote = 0
		}
	}
	return quote
}

// stripInlineComment cuts a line at an unquoted `#` that starts a word (preceded by
// whitespace or at column 0), the same place a real shell would start a comment.
func stripInlineComment(line string) string {
	var quote byte
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case quote == '"' && c == '\\' && i+1 < len(line):
			i++
		case quote == 0 && (c == '\'' || c == '"'):
			quote = c
		case quote == '\'' && c == '\'':
			quote = 0
		case quote == '"' && c == '"':
			quote = 0
		case quote == 0 && c == '#' && (i == 0 || line[i-1] == ' ' || line[i-1] == '\t'):
			return line[:i]
		}
	}
	return line
}

// extractShBlocks returns the raw text of every fenced ```sh code block in a doc.
func extractShBlocks(doc string) []string {
	var blocks []string
	var buf []string
	inBlock := false
	for _, line := range strings.Split(doc, "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case !inBlock && trimmed == "```sh":
			inBlock, buf = true, nil
		case inBlock && trimmed == "```":
			inBlock = false
			blocks = append(blocks, strings.Join(buf, "\n"))
		case inBlock:
			buf = append(buf, line)
		}
	}
	return blocks
}

// extractLogicalLines merges a fenced block's physical lines into logical shell commands,
// strips full-line and trailing comments, and keeps a multi-line quoted value (e.g. a JSON
// `--runtime` argument spanning several lines) or a backslash line continuation together.
func extractLogicalLines(block string) []string {
	var logical []string
	var buf strings.Builder
	building := false
	for _, raw := range strings.Split(block, "\n") {
		line := raw
		if !building {
			line = stripInlineComment(line)
			if strings.TrimSpace(line) == "" {
				continue
			}
			buf.Reset()
			building = true
		} else {
			buf.WriteString("\n")
		}
		buf.WriteString(line)
		text := buf.String()
		state := shellQuoteStateAfter(text)
		continued := state == 0 && strings.HasSuffix(strings.TrimRight(text, " \t"), "\\")
		if state == 0 && !continued {
			logical = append(logical, text)
			building = false
		}
	}
	return logical
}

// splitTopLevelSemicolons splits a logical line on `;` outside any quote, so a compressed
// "teuet a; teuet b" example line yields two separate commands.
func splitTopLevelSemicolons(s string) []string {
	var parts []string
	var quote byte
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote == '"' && c == '\\' && i+1 < len(s):
			i++
		case quote == 0 && (c == '\'' || c == '"'):
			quote = c
		case quote == '\'' && c == '\'':
			quote = 0
		case quote == '"' && c == '"':
			quote = 0
		case quote == 0 && c == ';':
			parts = append(parts, s[start:i])
			start = i + 1
		}
	}
	return append(parts, s[start:])
}

// tokenizeShellWords splits a shell-ish command string into argv words, understanding single
// quotes (literal), double quotes (backslash-escaped), and backslash line continuations —
// enough to tokenize every `teuet …` example in README/SETUP/DEPLOY, including a JSON value
// embedded in a double-quoted shell argument (`"{\"name\":\"claude\",...}"`).
func tokenizeShellWords(s string) []string {
	var tokens []string
	var cur strings.Builder
	var inWord bool
	var quote byte
	flush := func() {
		if inWord {
			tokens = append(tokens, cur.String())
			cur.Reset()
			inWord = false
		}
	}
	b := []byte(s)
	for i := 0; i < len(b); {
		c := b[i]
		switch {
		case quote == 0 && (c == ' ' || c == '\t' || c == '\n' || c == '\r'):
			flush()
			i++
		case quote == 0 && c == '\\' && i+1 < len(b) && b[i+1] == '\n':
			i += 2
		case quote == 0 && c == '\\' && i+1 < len(b):
			inWord = true
			cur.WriteByte(b[i+1])
			i += 2
		case quote == 0 && c == '\'':
			inWord = true
			quote = '\''
			i++
		case quote == '\'' && c == '\'':
			quote = 0
			i++
		case quote == '\'':
			cur.WriteByte(c)
			i++
		case quote == 0 && c == '"':
			inWord = true
			quote = '"'
			i++
		case quote == '"' && c == '"':
			quote = 0
			i++
		case quote == '"' && c == '\\' && i+1 < len(b) && b[i+1] == '\n':
			i += 2
		case quote == '"' && c == '\\' && i+1 < len(b) &&
			(b[i+1] == '"' || b[i+1] == '\\' || b[i+1] == '$' || b[i+1] == '`'):
			cur.WriteByte(b[i+1])
			i += 2
		default:
			inWord = true
			cur.WriteByte(c)
			i++
		}
	}
	flush()
	return tokens
}

// extractTeuetCommands returns every real `teuet …` command line documented in a fenced sh
// block, dropping prose comments and job-control noise (a trailing `&`).
func extractTeuetCommands(doc string) []string {
	var cmds []string
	for _, block := range extractShBlocks(doc) {
		for _, logical := range extractLogicalLines(block) {
			for _, part := range splitTopLevelSemicolons(logical) {
				part = strings.TrimSpace(part)
				part = strings.TrimSpace(strings.TrimSuffix(part, "&"))
				if part == "" {
					continue
				}
				if tokens := tokenizeShellWords(part); len(tokens) > 0 && tokens[0] == "teuet" {
					cmds = append(cmds, part)
				}
			}
		}
	}
	return cmds
}

// --- categorizing a command: validate flags only, or actually exercise the CLI -----------

// twoWordSubcommands lists teuet groups whose command name spans two tokens (`node run`,
// `token mint`, …), mirroring cli.go's own dispatch.
var twoWordSubcommands = map[string]bool{"node": true, "token": true, "l3": true, "ledger": true, "genome": true}

// splitRootAndSub skips "teuet" and any root flag (--home/--server/--token-file take a
// value; --json/--text do not), then returns the dispatched subcommand name and the args
// that follow it, exactly as cli.go's own switch sees them.
func splitRootAndSub(tokens []string) (sub string, args []string) {
	i := 1
	for i < len(tokens) {
		switch tokens[i] {
		case "--home", "--server", "--token-file":
			i += 2
			continue
		case "--json", "--text":
			i++
			continue
		}
		break
	}
	if i >= len(tokens) {
		return "", nil
	}
	name := tokens[i]
	if twoWordSubcommands[name] && i+1 < len(tokens) {
		return name + " " + tokens[i+1], tokens[i+2:]
	}
	return name, tokens[i+1:]
}

// docsCommandCategory decides how a doc example is checked: a few subcommands run forever
// or touch real systems (a background service, a self-upgrade download, a live event
// stream) and must only have their flags parsed; everything else is safe to actually run
// in-process against a throwaway, unjoined local home.
func docsCommandCategory(sub string) string {
	switch sub {
	case "watch", "serve", "mcp":
		return "watch"
	case "node run":
		return "noderun"
	case "node service":
		return "nodeservice"
	case "node upgrade":
		return "nodeupgrade"
	case "node attach":
		return "skip"
	default:
		return "run"
	}
}

// docsSafeDial and docsSafeDiscover stand in for the real network: `dial` is only reached
// by `join` and `token mint` among the commands documented here, and never makes a real
// connection; `discover` only matters when `--runtime` is left to auto-detection.
func docsSafeDial() commandDialer {
	fake := &teamClientFake{join: func(req kernel.JoinRequest) (kernel.JoinResult, error) {
		return kernel.JoinResult{
			Member: domain.TeamMember{ID: req.MemberID}, L3Token: &domain.PrincipalToken{},
			Node: &domain.Node{ID: cmpOr(req.Node, "node-1")},
		}, nil
	}}
	return func(api.ClientConfig) (commandClient, error) { return fake, nil }
}

func cmpOr(node *kernel.RegisterNodeRequest, fallback domain.ID) domain.ID {
	if node != nil && node.ID != "" {
		return node.ID
	}
	return fallback
}

func docsSafeDiscover() runtimeDiscovery {
	return func(_ context.Context, _ plugin.Host, candidates []nodeagent.RuntimeSpec) ([]nodeagent.DiscoveredRuntime, error) {
		results := make([]nodeagent.DiscoveredRuntime, len(candidates))
		for i, c := range candidates {
			results[i] = nodeagent.DiscoveredRuntime{Spec: c, Qualified: true}
		}
		return results, nil
	}
}

// runDocsCommandSafely runs a documented command through the real CLI dispatcher against a
// throwaway local home, failing only when the result looks like a flag or argument the CLI
// does not actually recognize (exit 2): no local watcher is running, so most of these
// legitimately fail later with a connection or "not found" error (exit 1), or succeed
// outright (e.g. `init`).
func runDocsCommandSafely(t *testing.T, cmdline string, tokens []string) {
	t.Helper()
	home := t.TempDir()
	args := make([]string, 0, len(tokens))
	hasHome := false
	for i, tok := range tokens[1:] {
		if i > 0 && tokens[i] == "--home" {
			tok = home
		}
		if tok == "--home" {
			hasHome = true
		}
		if tok == "<server>" {
			// The one SETUP.md placeholder that must satisfy validateServerURL to get past
			// flag parsing into the (expected, unrelated) runtime failure below.
			tok = "https://team.invalid"
		}
		args = append(args, tok)
	}
	if !hasHome {
		args = append([]string{"--home", home}, args...)
	}

	ctx, cancel := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
	defer cancel()
	var stdout, stderr bytes.Buffer
	deps, dial := watchDeps{}, docsSafeDial()
	if len(tokens) > 1 && tokens[1] == "do" {
		if !slices.Contains(tokens, "--repo-target") && !slices.Contains(tokens, "--no-repo") {
			args = append(args, "--no-repo")
		}
		if !slices.Contains(tokens, "--detach") {
			args = append(args, "--detach")
		}
		deps, dial = defaultWatchDeps(), dialCommand
	}
	code := runCLI(ctx, args, &stdout, &stderr, dial, deps, docsSafeDiscover())
	if code == 2 {
		t.Errorf("%s: looks like a flag the CLI does not recognize (exit 2): %s", cmdline, stderr.String())
	}
}

// TestDocsTeuetCommandsParse extracts every fenced `teuet …` command line from README.md,
// docs/SETUP.md, and docs/DEPLOY.md and checks each one parses against the real CLI's flag
// sets (covers requirements 1, 6, 8, 10: a wrong adapter path, join URL shape, inconsistent
// adapter binary name, or a stray --token/--token-file mismatch would all show up here as an
// unrecognized or malformed argument).
func TestDocsTeuetCommandsParse(t *testing.T) {
	for _, doc := range []string{"README.md", "docs/SETUP.md", "docs/DEPLOY.md"} {
		doc := doc
		t.Run(doc, func(t *testing.T) {
			cmds := extractTeuetCommands(readRepoFile(t, doc))
			if len(cmds) == 0 {
				t.Fatalf("no fenced `teuet …` command lines found in %s", doc)
			}
			for _, cmdline := range cmds {
				cmdline := cmdline
				t.Run(cmdline, func(t *testing.T) {
					tokens := tokenizeShellWords(cmdline)
					sub, args := splitRootAndSub(tokens)
					switch docsCommandCategory(sub) {
					case "watch":
						name := strings.Fields(sub)[0]
						if name == "mcp" {
							return // mcp takes no arguments; nothing further to validate.
						}
						if _, err := parseWatchArgs(name, args); err != nil {
							t.Errorf("%s: %v", cmdline, err)
						}
					case "noderun":
						if _, err := parseNodeRunArgs(args); err != nil {
							t.Errorf("%s: %v", cmdline, err)
						}
					case "nodeservice":
						if _, err := parseNodeServiceArgs(args); err != nil {
							t.Errorf("%s: %v", cmdline, err)
						}
					case "nodeupgrade":
						if _, err := parseNodeUpgradeArgs(args); err != nil {
							t.Errorf("%s: %v", cmdline, err)
						}
					case "skip":
						// Follows a live run's event stream; not exercised here.
					default:
						runDocsCommandSafely(t, cmdline, tokens)
					}
				})
			}
		})
	}
}

// TestDocsRuntimeExamplesUseAdapters covers requirement 1: a real-runtime example must name
// the bundled teuet-runtime-<name> adapter executable, never the vendor CLI directly —
// parseRuntimeSpec's command is what the node execs, and that has to be the adapter.
func TestDocsRuntimeExamplesUseAdapters(t *testing.T) {
	setup := readRepoFile(t, "docs/DEPLOY.md")
	for _, bad := range []string{"--runtime claude=claude", `"command":"claude"`, `"command": "claude"`} {
		if strings.Contains(setup, bad) {
			t.Errorf("docs/DEPLOY.md still points --runtime at the vendor CLI directly (%q); parseRuntimeSpec needs the teuet-runtime-<name> adapter executable there", bad)
		}
	}
	for _, good := range []string{"--runtime claude=teuet-runtime-claude", `"command":"teuet-runtime-claude"`} {
		if !strings.Contains(setup, good) {
			t.Errorf("docs/DEPLOY.md does not show the adapter-executable form %q", good)
		}
	}

	deploy := readRepoFile(t, "docs/DEPLOY.md")
	if !strings.Contains(deploy, "teuet-runtime-claude") {
		t.Error("docs/DEPLOY.md does not reference the teuet-runtime-<name> adapter")
	}

	readme := readRepoFile(t, "README.md")
	for _, bad := range []string{"bin/teuet-claude", "bin/teuet-fake", "bin/teuet-codex "} {
		if strings.Contains(readme, bad) {
			t.Errorf("README.md still builds %q; every adapter binary should be named teuet-runtime-<name> for consistency (requirement 8)", bad)
		}
	}
	for _, good := range []string{"bin/teuet-runtime-claude", "bin/teuet-runtime-codex", "bin/teuet-runtime-fake"} {
		if !strings.Contains(readme, good) {
			t.Errorf("README.md does not build %q", good)
		}
	}
}

// TestDocsJoinURLMatchesMint covers requirement 6: the join URL docs describe must match
// what tokens.go's joinURL actually mints — the member and token both live in the fragment
// as member=<m>&token=<t>, not an older bare /join#<token>.
func TestDocsJoinURLMatchesMint(t *testing.T) {
	got := joinURL("https://fleet.example.com", "alice", "abc123")
	want := "https://fleet.example.com/join#member=alice&token=abc123"
	if got != want {
		t.Fatalf("joinURL(...) = %q, want %q", got, want)
	}
	for _, doc := range []string{"README.md", "docs/SETUP.md"} {
		text := readRepoFile(t, doc)
		if !strings.Contains(text, "/join#member=<member>&token=<token>") && !strings.Contains(text, "/join#member=<m>&token=<t>") {
			t.Errorf("%s does not document the real join URL form .../join#member=<m>&token=<t>", doc)
		}
	}
}

// TestDocsMetricsNamesMatchOutput covers requirement 4: the README's `teuet metrics` metric
// list must name only the measurements metrics.Report actually emits there, not the audit
// health names that `teuet efficiency` reports instead (under different labels for three of
// them: precision, catch_rate, findings_per_100).
func TestDocsMetricsNamesMatchOutput(t *testing.T) {
	printedByMetrics := []metrics.Name{
		metrics.ActiveCorrections, metrics.HumanInterventions, metrics.ReportedDefectRate,
		metrics.AskResponseMedian, metrics.AskResponseP95, metrics.LinkageRate,
		metrics.CostPerConfirmed, metrics.MetaOverheadShare,
	}
	printedByEfficiencyOnly := []metrics.Name{
		metrics.AuditPrecision, metrics.AuditCatchRate, metrics.FindingsPer100Dossiers,
	}

	readme := readRepoFile(t, "README.md")
	const marker = "Metric names from `teuet metrics`:"
	idx := strings.Index(readme, marker)
	if idx < 0 {
		t.Fatal("README.md: metric names sentence not found")
	}
	rest := readme[idx:]
	eol := strings.IndexByte(rest, '\n')
	if eol < 0 {
		eol = len(rest)
	}
	sentence := rest[:eol]

	for _, name := range printedByMetrics {
		if !strings.Contains(sentence, "`"+string(name)+"`") {
			t.Errorf("README.md's teuet-metrics sentence does not list %q, which teuet metrics actually prints", name)
		}
	}
	for _, name := range printedByEfficiencyOnly {
		if strings.Contains(sentence, "`"+string(name)+"`") {
			t.Errorf("README.md claims teuet metrics prints %q, but that name belongs to teuet efficiency's audit health rows", name)
		}
	}
}

// TestDeployRecipeInitsLedger covers requirement 7: the §3.1 container recipe must
// initialize the ledger (serve otherwise exits "ledger is not initialized" and the
// container restart-loops) and run as a real non-root user that exists on the base image —
// alpine ships no "nonroot" user.
func TestDeployRecipeInitsLedger(t *testing.T) {
	deploy := readRepoFile(t, "docs/DEPLOY.md")
	const heading = "### 3.1 The L0 container"
	idx := strings.Index(deploy, heading)
	if idx < 0 {
		t.Fatal("docs/DEPLOY.md: section 3.1 not found")
	}
	section := deploy[idx:]
	if next := strings.Index(section[len(heading):], "\n### "); next >= 0 {
		section = section[:len(heading)+next]
	}

	if !strings.Contains(section, "teuet init") {
		t.Error(`docs/DEPLOY.md §3.1 has no init step; "serve" exits "ledger is not initialized" and the container restart-loops`)
	}
	if !strings.Contains(section, "adduser") {
		t.Error(`docs/DEPLOY.md §3.1 does not create a real non-root user; alpine ships no "nonroot" user`)
	}
	if strings.Contains(section, "USER nonroot") {
		t.Error(`docs/DEPLOY.md §3.1 still runs as "nonroot", a user that does not exist on alpine`)
	}
}

// TestDocsNoPreReleaseLeftovers covers requirement 9: stale pre-release wording left over
// from before the first tagged release.
func TestDocsNoPreReleaseLeftovers(t *testing.T) {
	for _, doc := range []string{"README.md", "docs/SETUP.md", "docs/DEPLOY.md", "CHANGELOG.md"} {
		text := readRepoFile(t, doc)
		for _, leftover := range []string{"not available yet", "older /join#"} {
			if strings.Contains(text, leftover) {
				t.Errorf("%s still contains the pre-release leftover %q", doc, leftover)
			}
		}
	}
}

func TestSetupJoinOutputWording(t *testing.T) {
	setup := readRepoFile(t, "docs/SETUP.md")
	for _, want := range []string{"## 1. Install", "## 2. Join", "## 3. Done", "this machine is ready", "background service"} {
		if !strings.Contains(setup, want) {
			t.Errorf("setup guide missing %q", want)
		}
	}
}

func TestSetupRollbackReinstallsBeforeStartingServer(t *testing.T) {
	setup := readRepoFile(t, "docs/SETUP.md")
	_, section, ok := strings.Cut(setup, "\n### Upgrade a project space\n")
	if !ok {
		t.Fatal("docs/SETUP.md is missing the project space upgrade section")
	}
	section, _, _ = strings.Cut(section, "\n### ")
	_, rollback, ok := strings.Cut(section, "\nTo go back,")
	if !ok {
		t.Fatal("docs/SETUP.md is missing the project space rollback instructions")
	}
	rollback = strings.ToLower(strings.Join(strings.Fields(rollback), " "))
	reinstall := strings.Index(rollback, "reinstall the previous release")
	starts := regexp.MustCompile(`\bstart (?:and check )?the (?:old )?server\b`).FindAllStringIndex(rollback, -1)
	if reinstall < 0 || len(starts) == 0 || starts[0][0] < reinstall {
		t.Error("docs/SETUP.md must reinstall the previous release before starting the rollback server")
	}
	if len(starts) != 1 {
		t.Errorf("docs/SETUP.md must direct the operator to start the rollback server once, found %d starts", len(starts))
	}
}

// TestReadmeFreshDossierWaitingOn covers requirement 3: a fresh dossier's waiting_on is
// none (or node, once dispatch looks for a worker), never budget — with no rolling cap set,
// budgetBlocked never holds anything, and README:261 already says cost never gates dispatch.
func TestReadmeFreshDossierWaitingOn(t *testing.T) {
	readme := readRepoFile(t, "README.md")
	if strings.Contains(readme, "waiting_on: budget") {
		t.Error("README.md still claims a fresh dossier's waiting_on is budget")
	}
	if !strings.Contains(readme, "waiting_on: "+string(domain.WaitNone)) {
		t.Errorf("README.md does not state the real default waiting_on value %q", domain.WaitNone)
	}
	if !strings.Contains(readme, "(or `"+string(domain.WaitNode)+"`,") {
		t.Errorf("README.md does not mention the %q wait a fresh dossier can show once dispatch looks for a worker", domain.WaitNode)
	}
}

// TestReadmeTryItReviewPromiseMatches verifies that the Try-it walkthrough reflects
// teuet do's required review check and supplies a review disposition for the fake runtime.
func TestReadmeTryItReviewPromiseMatches(t *testing.T) {
	readme := readRepoFile(t, "README.md")
	for _, want := range []string{
		"a run, a review, a merge, and a probe",
		"TEUET_FAKE_OUTPUT",
		"Review-Disposition: approve",
		"required `review` check",
	} {
		if !strings.Contains(readme, want) {
			t.Errorf("README.md Try-it walkthrough missing %q", want)
		}
	}
	if strings.Contains(readme, "reviewer is skipped") {
		t.Error("README.md Try-it walkthrough still claims the reviewer is skipped")
	}
}
