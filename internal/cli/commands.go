package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

type operatorBuilder func(*options, []string) (parsedOp, error)
type cliHandler func(*invocation, []string) int

type command struct {
	name, summary  string
	build          operatorBuilder
	run            cliHandler
	help, synopsis string
}

func operatorEntry(name, summary string, build operatorBuilder) command {
	return command{name: name, summary: summary, build: build}
}

func cliEntry(name, summary string, run cliHandler) command {
	return command{name: name, summary: summary, run: run}
}

// moreHelp joins this command to the next one on the same line of root help.
const moreHelp = "|"

var commands []command
var usage string

func init() {
	commands = []command{
		cliEntry("version", "                   Print the build version", (*invocation).version),
		cliEntry("init", " --owner ID           Create the local ledger", plain((*invocation).initialize)),
		cliEntry("watch", moreHelp, plain((*invocation).watch)),
		cliEntry("serve", "               Run L0 with a Unix socket and optional authenticated HTTP", plain((*invocation).watch)),
		cliEntry("join", "                     Join a team on this machine", (*invocation).join),
		cliEntry("setup", "                    Set this machine supervisor and quota preferences", (*invocation).setup),
		cliEntry("node join", " --bind-im CMD   Join and set the command that reports server outages", (*invocation).join),
		cliEntry("home", "                     List project spaces and their repositories", (*invocation).listHomes),
		cliEntry("calibrate", "                 Report whether a default is binding over a lookback window (--window, --propose)", (*invocation).calibrate),
		operatorEntry("budget set", "                Set the team spend reference (cost never gates)", budgetSetOperation),
		cliEntry("node register", moreHelp, (*invocation).nodeRegister),
		cliEntry("node run", moreHelp, plain(configured(parseNodeRunArgs, (*invocation).nodeRun))),
		operatorEntry("node retire", "  Register, run, or retire a pull-only node", retireNodeOperation),
		cliEntry("use", " <name>[:<count>] -- <command> [args...]  Run a command with a local resource", (*invocation).useResource),
		cliEntry("scoped-test", " <target>        Run Go tests affected by this checkout, using its merge base with target", (*invocation).scopedTest),
		cliEntry("node doctor", "               Check this machine's environment before it takes work", (*invocation).nodeDoctor),
		cliEntry("node upgrade", "              Fetch, verify, and swap this node's binary (--to VER, --rollback)", plain(configured(parseNodeUpgradeArgs, (*invocation).nodeUpgrade))),
		cliEntry("node runs", "                 List this node's active runs (dossier, role, runtime, age)", (*invocation).nodeRuns),
		cliEntry("node attach", " <run>         Follow a run's live event stream (--tmux, or --all --tmux)", plain(configured(parseNodeAttachArgs, (*invocation).nodeAttach))),
		cliEntry("node service", "              Install, remove, or check a per-user background service running node run (--host-l3 for a separate hosted-L3 service)", plain(configured(parseNodeServiceArgs, (*invocation).nodeService))),
		cliEntry("extension check", " KIND COMMAND   Check a runtime, notifier or message-verifier offline", (*invocation).extensionCheck),
		cliEntry("publisher check", " COMMAND   Check a publisher against the contract (--target, --form, --publish, --repository)", (*invocation).publisherCheck),
		cliEntry("mcp", "                       Serve the stdio MCP protocol so a desktop or IDE agent can act as a node", (*invocation).mcp),
		cliEntry("deadman", "                   Watch the server from another machine and report an outage once (--interval, --notifier)", configured(parseDeadmanArgs, (*invocation).deadman)),
		cliEntry("ledger backup", " --to DIR    Snapshot the local ledger (--keep N for retention)", ledgerCommand((*invocation).ledgerBackup)),
		cliEntry("ledger verify", " DIR         Verify a ledger backup directory's newest snapshot", ledgerCommand((*invocation).ledgerVerify)),
		cliEntry("ledger move", " --pg DSN      Copy the local ledger into an empty Postgres database and compare both (stop the server first)", ledgerCommand(ledgerPostgres(store.MoveToPostgres))),
		cliEntry("ledger compare", " --pg DSN   Compare every table of the local ledger with its Postgres copy", ledgerCommand(ledgerPostgres(store.CompareWithPostgres))),
		operatorEntry("objective add", moreHelp, objectiveAddOperation),
		operatorEntry("objective priority", "    Create or rank an Objective", objectivePriorityOperation),
		operatorEntry("objective renumber", "        Compact open/archived Objective handles (old handles still resolve)", local(objectiveRenumberOperation, true)),
		operatorEntry("okr prune", "                 List or remove (--apply) orphaned Objective/KR records", local(okrPruneOperation, true)),
		operatorEntry("kr add", "                    Create a Key Result", krAddOperation),
		cliEntry("do", " [options] \"work\"        Create and follow work in the current project space (--detach returns at once)", (*invocation).do),
		operatorEntry("dossier show", "              Print a dossier view as JSON", showOperation),
		operatorEntry("dossier retitle", " <D>       Edit a dossier title (--title) or due date (--due)", dossierRetitleOperation),
		operatorEntry("dossier fold", " <child>      Fold a cancelled or superseded dossier into its parent (--into)", foldOperation),
		operatorEntry("dossier transfer", " <D>      Transfer an item to another team member (--to, --reason)", transferOperation),
		operatorEntry("repo add", moreHelp, local(repoAddOperation, false)),
		operatorEntry("repo bind", "             Register a checkout (--since|--all) or bind a local ref", local(bindOperation, false)),
		operatorEntry("order", " <later>             Order an item's start or merge (--after ID, --at merge, --after none)", settingOperation),
		operatorEntry("limit", " <KR|runtime|node/ID> <n>  Cap simultaneous runs (0 holds new ones, none removes)", settingOperation),
		operatorEntry("first", " <item>              Put an item before the others of its rank", settingOperation),
		operatorEntry("await", " <item>              Wake l3 wait when this item closes, stops or needs a decision", awaitOperation),
		operatorEntry("l2", " off|on <scope>         Send the events of an item, KR or objective past L2 to the supervisor, or back", l2Operation),
		operatorEntry("steer", "                     Submit a dossier steer", steerOperation),
		operatorEntry("route", " ITEM [ENTRY...|none]  Replace the routing entries of an item, none alone removes all (--tier TIER, --now)", routeOperation),
		operatorEntry("say", " <item> <text>         Tell the writer now. If the adapter cannot take a live message, the writer stops and continues with it. --rework takes back a delivery, --decision records a decision, --to <member> tells a supervisor, --close <handle> says where it went", sayOperation),
		operatorEntry("recall", " WORD... [--limit BYTES]\n                            Find what earlier items concluded about a file, symbol or word", recallOperation),
		operatorEntry("decisions", " [--kr KR]       List valid decisions with author and date", decisionsOperation),
		operatorEntry("verdict", "                   Record a verdict", bindOperator(verdictOperation, "")),
		operatorEntry("verdict deny", "              Deny a relayed or delegated verdict", verdictDenyOperation),
		operatorEntry("approve", " <dossier>         Approve a dossier's current delivery", bindOperator(verdictOperation, domain.DecisionApprove)),
		operatorEntry("reject", " <dossier>          Reject a dossier's current delivery (--reason required)", bindOperator(verdictOperation, domain.DecisionReject)),
		operatorEntry("reopen", " <item>             Reopen a confirmed item (--reason, --evidence; --close to close as right)", reopenOperation),
		operatorEntry("ask open", moreHelp, openAskOperation),
		operatorEntry("ask request", moreHelp, requestAskOperation),
		operatorEntry("ask answer", moreHelp, askAnswerOperation),
		operatorEntry("ask withdraw", "  Manage an Ask or cross-member work request", askWithdrawOperation),
		operatorEntry("side-effect resolve", "       Record a verified outcome for an irreversible action", local(sideEffectResolveOperation, false)),
		operatorEntry("branch checks", " <repo> <commit> pass|fail  Report the result of an outside CI for a landed commit (--failed JSON, --branch)", branchChecksOperation),
		operatorEntry("defect report", "             Report a post-confirmation defect", defectReportOperation),
		operatorEntry("finding ack", moreHelp, bindOperator(decideFindingOperation, domain.FindingAcknowledged)),
		operatorEntry("finding act", moreHelp, bindOperator(decideFindingOperation, domain.FindingActed)),
		operatorEntry("finding dismiss", "   Decide on an audit finding", bindOperator(decideFindingOperation, domain.FindingDismissed)),
		operatorEntry("blind-sample review", "       Record review of a weekly blind sample", local(reviewBlindSampleOperation, false)),
		operatorEntry("eval add", "                  Add a human-curated evaluation case", addEvalCaseOperation),
		operatorEntry("proposal show", moreHelp, showProposalOperation),
		operatorEntry("proposal replay", moreHelp, local(proposalReplayOperation, false)),
		operatorEntry("proposal approve", moreHelp, approveProposalOperation),
		operatorEntry("proposal reject", "       Review and advance a proposal", rejectProposalOperation),
		operatorEntry("rules", "                                     List active and comparing policy rules", rulesListOperation),
		operatorEntry("rule add", moreHelp, ruleAddOperation),
		operatorEntry("rule again", moreHelp, ruleAgainOperation),
		operatorEntry("rule keep", moreHelp, bindOperator(ruleDecideOperation, true)),
		operatorEntry("rule drop", moreHelp, bindOperator(ruleDecideOperation, false)),
		operatorEntry("rule rollback", "         Add, repeat, keep, drop, or roll back policy rules", ruleRollbackOperation),
		cliEntry("genome export", moreHelp, (*invocation).genomePack),
		cliEntry("genome import", "      Share a policy pack", (*invocation).genomePack),
		operatorEntry("genome rollback", "           Roll back router_state or policy_pack", rollbackGenomeOperation),
		operatorEntry("autonomy show", moreHelp, autonomyShowOperation),
		operatorEntry("autonomy set", "         Read or set the autonomy envelope and taxonomy (human only)", autonomySetOperation),
		operatorEntry("status", "                    Show what needs you, stopped, runs or waits, and the quota (--all, --since TIME)", statusOperation),
		operatorEntry("show", " <dossier> ...        Show one or more items: state, wait, runs timeline, and short goal (--all for full)", showOperation),
		operatorEntry("goals", "                     Read the Goals & Dependencies projection", goalsOperation),
		operatorEntry("efficiency", "                Read efficiency and token-waste change comparisons", efficiencyOperation),
		operatorEntry("evolution", "                 Read the Evolution projection", evolutionOperation),
		operatorEntry("evidence", " SCOPE            Read the full event/artifact ids a view's summarized Evidence counts (SCOPE: goals, efficiency, efficiency:METRIC; --from, --to for efficiency)", evidenceOperation),
		operatorEntry("metrics", "                   Read baseline metrics", local(metricsOperation, false)),
		operatorEntry("events", "                    Read a page of events after a cursor", eventsOperation),
		operatorEntry("team", "                      Read the Team projection (--all)", teamOperation),
		operatorEntry("invite", " NAME               Invite somebody by name (works once, for 24 hours)", inviteOperation),
		operatorEntry("invite list", moreHelp, inviteListOperation),
		operatorEntry("invite revoke", " NAME   List or withdraw unused invitations", inviteRevokeOperation),
		cliEntry("token mint", moreHelp, configured(parseTokenMint, (*invocation).tokenMint)),
		operatorEntry("token list", moreHelp, tokenListOperation),
		operatorEntry("token revoke", "    Manage team credentials", revokeOperation("token", domain.EntityToken, operatorLedger.RevokeToken)),
		operatorEntry("member set", moreHelp, memberSetOperation),
		operatorEntry("member list", "           Manage team member profiles", memberListOperation),
		operatorEntry("grant add", moreHelp, grantAddOperation),
		operatorEntry("grant revoke", "          Manage L3 authorization grants", revokeOperation("grant", domain.EntityGrant, operatorLedger.RevokeGrant)),
		operatorEntry("l3 brief", "                  Read a member continuity brief", l3Read(operatorLedger.L3Brief, formatBrief)),
		operatorEntry("l3 journal set", moreHelp, l3JournalSetOperation),
		operatorEntry("l3 journal show", "       Store or read the continuity journal (set requires --expected-version and stdin)", l3Read(operatorLedger.L3JournalShow, formatL3Journal)),
		cliEntry("l3 status", moreHelp, (*invocation).l3Control),
		cliEntry("l3 switch", moreHelp, (*invocation).l3Control),
		cliEntry("l3 pause", moreHelp, (*invocation).l3Control),
		cliEntry("l3 renew", "  Manage your planner lease (--expected-epoch N, --runtime NAME, --new-session FILE or --mode hosted)", (*invocation).l3Control),
		cliEntry("l3 attention", "              Read a hosted L3's pending-attention signal (--kind, --member)", configured(parseL3AttentionArgs, (*invocation).l3Attention)),
		cliEntry("l3 wait", "                   Long-poll the outbox for the next item addressed to you (--cursor-file, --timeout, --dossier)", configured(parseL3WaitArgs, (*invocation).l3Wait)),

		{name: "known", build: knownOperation, help: knownHelp},
		{name: "known add", synopsis: " <text> --expected-version <v> [--replaces <id> --reason <why>] [--by <member>] [--source person|supervisor] [--item <id>] [--source-msg-id <id>] [--quote <text>]", build: knownAddOperation},
		{name: "known remove", synopsis: " <id> --expected-version <v> --reason <why>", build: knownRemoveOperation},
		{name: "known history", build: knownHistoryOperation},
		operatorEntry("dossier add", "", removedDossierAdd),
		operatorEntry("dossier move", "", okrOperation),
		operatorEntry("kr close", "", okrOperation),
		operatorEntry("kr edit", "", okrOperation),
		operatorEntry("kr move", "", okrOperation),
		operatorEntry("kr reopen", "", okrOperation),
		cliEntry("ledger", "", ledgerCommand((*invocation).ledgerUsage)),
		operatorEntry("objective close", "", okrOperation),
		operatorEntry("objective edit", "", okrOperation),
		operatorEntry("objective reopen", "", okrOperation),
		operatorEntry("okr revert", "", okrRevertOperation),
	}

	usage = commandUsage()
}

func commandUsage() string {
	var b strings.Builder
	b.WriteString(`Usage: teuet [--home DIR] [--server URL] [--token-file FILE] [--l3-session FILE] [--json|--text] <command> [options]

Commands:
`)
	var label string
	for _, cmd := range commands {
		if cmd.summary == "" {
			continue
		}
		if label == "" {
			label = cmd.name
		} else {
			label += "|" + cmd.name[strings.LastIndexByte(cmd.name, ' ')+1:]
		}
		if cmd.summary != moreHelp {
			fmt.Fprintf(&b, "  %s%s\n", label, cmd.summary)
			label = ""
		}
	}
	b.WriteString(`
Run teuet <command> --help for options.
Operator commands print compact text when stdout is a TTY and JSON otherwise; pass --text or --json to override.
Short IDs (last 8 characters) are accepted wherever an ID is expected.
Use teuet home to list the project spaces on this machine.
l3 wait exits 0 with new items, a distinct nonzero status on --timeout, or 1/2 on a real error.
`)
	return b.String()
}

func (c *command) printHelp(w io.Writer) {
	fmt.Fprint(w, c.help)
	fmt.Fprintf(w, "  teuet %s\n", c.name)
	for _, child := range commands {
		if strings.HasPrefix(child.name, c.name+" ") {
			fmt.Fprintf(w, "  teuet %s%s\n", child.name, child.synopsis)
		}
	}
}

// matchCommand walks command prefixes until it finds the command or needs a verb.
// The operator parser also accepts a command name supplied in a single argument.
func matchCommand(args []string, cli bool) (*command, int, string) {
	name := args[0]
	var fallback *command
	var used int
	for n := 1; ; n++ {
		group := false
		for i := range commands {
			cmd := &commands[i]
			switch {
			case cmd.name == name:
				if cmd.build != nil || cli && strings.Count(name, " ") == n-1 {
					fallback, used = cmd, n
				} else if !cli {
					return nil, n, ""
				}
			case strings.HasPrefix(cmd.name, name+" "):
				group = true
			}
		}
		if !group {
			return fallback, used, ""
		}
		if n == len(args) || cli && n == 1 && (args[n] == "-h" || args[n] == "--help") {
			if fallback != nil {
				return fallback, used, ""
			}
			return nil, n, name
		}
		name += " " + args[n]
	}
}

func unknownCommand(group string) error {
	if group != "" {
		return fmt.Errorf("%s requires a subcommand", group)
	}
	return errors.New("unknown operator command; see teuet --help")
}

func parseOperator(args []string) (parsedOp, error) {
	return parseOperatorInput(args, os.Stdin)
}

func parseOperatorInput(args []string, input io.Reader) (parsedOp, error) {
	if len(args) == 0 {
		return parsedOp{}, errors.New("missing operator command")
	}
	cmd, n, group := matchCommand(args, false)
	if cmd == nil {
		return parsedOp{}, unknownCommand(group)
	}
	return cmd.parse(args[n:], input)
}

func (c *command) parse(args []string, input io.Reader) (parsedOp, error) {
	p := newOperatorOptions(c.name)
	p.input = input
	return c.build(p, args)
}

func local(build operatorBuilder, planner bool) operatorBuilder {
	return func(p *options, args []string) (parsedOp, error) {
		parsed, err := build(p, args)
		parsed.localOnly, parsed.localPlanner = true, planner
		return parsed, err
	}
}

func plain(run cliHandler) cliHandler {
	return func(c *invocation, args []string) int {
		if c.mode != outputAuto {
			return printError(c.stderr, errors.New("--json and --text apply to operator commands only"), 2)
		}
		return run(c, args)
	}
}

func configured[T any](parse func([]string) (T, error), run func(*invocation, T) int) cliHandler {
	return func(c *invocation, args []string) int {
		cfg, err := parse(args)
		if err != nil {
			return optionResult(err, c.stdout, c.stderr)
		}
		return run(c, cfg)
	}
}

func bindOperator[T any](build func(*options, []string, T) (parsedOp, error), value T) operatorBuilder {
	return func(p *options, args []string) (parsedOp, error) { return build(p, args, value) }
}
