// Package cli adapts the local command line to L0 commands and read models (SPEC §1.3, §14.1).
package cli

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/store"
)

const usage = `Usage: teuet [--home DIR] [--server URL] [--token-file FILE] [--l3-session FILE] [--json|--text] <command> [options]

Commands:
  version                   Print the build version
  init --owner ID           Create the local ledger
  watch|serve               Run L0 with a Unix socket and optional authenticated HTTP
  join                     Join a team on this machine
  node join --bind-im CMD   Join and set the command that reports server outages
  home                     List project spaces and their repositories
  calibrate                 Report whether a default is binding over a lookback window (--window, --propose)
  budget set                Set the team spend reference (cost never gates)
  node register|run|retire  Register, run, or retire a pull-only node
  node doctor               Check this machine's environment before it takes work
  node upgrade              Fetch, verify, and swap this node's binary (--to VER, --rollback)
  node runs                 List this node's active runs (dossier, role, runtime, age)
  node attach <run>         Follow a run's live event stream (--tmux, or --all --tmux)
  node service              Install, remove, or check a per-user background service running node run (--host-l3 for a separate hosted-L3 service)
  publisher check COMMAND   Check a publisher against the contract (--target, --form, --publish, --repository)
  mcp                       Serve the stdio MCP protocol so a desktop or IDE agent can act as a node
  deadman                   Watch the server from another machine and report an outage once (--interval, --notifier)
  ledger backup --to DIR    Snapshot the local ledger (--keep N for retention)
  ledger verify DIR         Verify a ledger backup directory's newest snapshot
  ledger move --pg DSN      Copy the local ledger into an empty Postgres database and compare both (stop the server first)
  ledger compare --pg DSN   Compare every table of the local ledger with its Postgres copy
  objective add|priority    Create or rank an Objective
  objective renumber        Compact open/archived Objective handles (old handles still resolve)
  okr prune                 List or remove (--apply) orphaned Objective/KR records
  kr add                    Create a Key Result
  do [options] "work"        Create and follow work in the current project space (--detach returns at once)
  dossier show              Print a dossier view as JSON
  dossier retitle <D>       Edit a dossier title (--title) or due date (--due)
  dossier fold <child>      Fold a cancelled or superseded dossier into its parent (--into)
  dossier transfer <D>      Transfer an item to another team member (--to, --reason)
  repo add|bind             Register a checkout (--since|--all) or bind a local ref
  order <later>             Start or merge an item after others landed (--after ID, --at merge, --after none)
  limit <KR|runtime|node/ID> <n>  Cap simultaneous runs (0 holds new ones, none removes)
  first <item>              Put an item before the others of its rank
  await <item>              Wake l3 wait when this item closes, stops or needs a decision
  l2 off|on <scope>         Send the events of an item, KR or objective past L2 to the supervisor, or back
  steer                     Submit a dossier steer
  route ITEM [ENTRY...|none]  Replace the routing entries of an item, none alone removes all (--tier TIER, --now)
  say <item> <text>         Send a message (--rework takes back a delivery) or record a decision (--decision, --replaces); --to <member> tells a supervisor, --close <handle> says where it went
  recall WORD... [--limit BYTES]
                            Find what earlier items concluded about a file, symbol or word
  decisions [--kr KR]       List valid decisions with author and date
  verdict                   Record a verdict
  verdict deny              Deny a relayed or delegated verdict
  approve <dossier>         Approve a dossier's current delivery
  reject <dossier>          Reject a dossier's current delivery (--reason required)
  reopen <item>             Reopen a confirmed item (--reason, --evidence; --close to close as right)
  ask open|request|answer|withdraw  Manage an Ask or cross-member work request
  side-effect resolve       Record a verified outcome for an irreversible action
  defect report             Report a post-confirmation defect
  finding ack|act|dismiss   Decide on an audit finding
  blind-sample review       Record review of a weekly blind sample
  eval add                  Add a human-curated evaluation case
  proposal show|replay|approve|reject       Review and advance a proposal
  rules                                     List active and comparing policy rules
  rule add|again|keep|drop|rollback         Add, repeat, keep, drop, or roll back policy rules
  genome export|import      Share a policy pack
  genome rollback           Roll back router_state or policy_pack
  autonomy show|set         Read or set the autonomy envelope and taxonomy (human only)
  status                    Show what needs you, stopped, runs or waits, and the quota (--all, --since TIME)
  show <dossier> ...        Show one or more items: state, wait, runs timeline, and short goal (--all for full)
  goals                     Read the Goals & Dependencies projection
  efficiency                Read the Efficiency projection
  evolution                 Read the Evolution projection
  evidence SCOPE            Read the full event/artifact ids a view's summarized Evidence counts (SCOPE: goals, efficiency, efficiency:METRIC; --from, --to for efficiency)
  metrics                   Read baseline metrics
  events                    Read a page of events after a cursor
  team                      Read the Team projection (--all)
  token mint|list|revoke    Manage team credentials
  member set|list           Manage team member profiles
  grant add|revoke          Manage L3 authorization grants
  l3 brief                  Read a member continuity brief
  l3 journal set|show       Store or read the continuity journal (set requires --expected-version and stdin)
  l3 status|switch|pause|renew  Manage your planner lease (--expected-epoch N, --runtime NAME, --new-session FILE or --mode hosted)
  l3 attention              Read a hosted L3's pending-attention signal (--kind, --member)
  l3 wait                   Long-poll the outbox for the next item addressed to you (--cursor-file, --timeout, --dossier)

Run teuet <command> --help for options.
Operator commands print compact text when stdout is a TTY and JSON otherwise; pass --text or --json to override.
Short IDs (last 8 characters) are accepted wherever an ID is expected.
Use teuet home to list the project spaces on this machine.
l3 wait exits 0 with new items, a distinct nonzero status on --timeout, or 1/2 on a real error.
`

type helpError string

func (e helpError) Error() string { return string(e) }

// Run handles one teuet invocation and returns its process exit status (SPEC §14.1).
func Run(ctx context.Context, args []string, _ io.Reader, stdout, stderr io.Writer) int {
	return runCLI(ctx, args, stdout, stderr, dialCommand, defaultWatchDeps(), nodeagent.DiscoverRuntimes)
}

func runCLI(ctx context.Context, args []string, stdout, stderr io.Writer, dial commandDialer, watchDeps watchDeps, discover runtimeDiscovery) int {
	root := flag.NewFlagSet("teuet", flag.ContinueOnError)
	root.SetOutput(io.Discard)
	home := root.String("home", os.Getenv("TEUET_HOME"), "private ledger directory")
	server := root.String("server", "", "remote team server URL")
	tokenFile := root.String("token-file", "", "path to a private bearer token file")
	var session string
	root.Func("l3-session", "private L3 session file", func(path string) error {
		if path == "" || session != "" {
			return errors.New("specify one session file")
		}
		session = path
		return nil
	})
	rootJSON := root.Bool("json", false, "output raw JSON")
	rootText := root.Bool("text", false, "output human-readable text")
	if err := root.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, usage)
			return 0
		}
		return printError(stderr, err, 2)
	}
	session = cmp.Or(session, os.Getenv("TEUET_L3_SESSION"))
	if *rootJSON && *rootText {
		return printError(stderr, errors.New("--json and --text cannot be used together"), 2)
	}
	rootMode := outputAuto
	if *rootJSON {
		rootMode = outputJSON
	} else if *rootText {
		rootMode = outputText
	}
	args = root.Args()
	if len(args) > 1 && args[0] == "node" && args[1] == "join" {
		args = args[1:]
	}
	if len(args) == 0 || args[0] == "help" {
		fmt.Fprint(stdout, usage)
		return 0
	}
	if args[0] == "version" {
		fmt.Fprintln(stdout, Version)
		return 0
	}
	if args[0] == "known" && len(args) > 1 && (args[1] == "-h" || args[1] == "--help") {
		fmt.Fprint(stdout, knownHelp)
		return 0
	}
	if (args[0] == "node" || slices.Contains(operatorGroups, args[0])) &&
		(len(args) == 1 || args[1] == "-h" || args[1] == "--help") {
		fmt.Fprint(stdout, usage)
		return 0
	}

	reason := "TEUET_HOME"
	root.Visit(func(f *flag.Flag) {
		if f.Name == "home" {
			reason = "--home"
		}
	})
	selected := func() (string, error) {
		dir, _, err := selectHome(ctx, *home, reason, args[0])
		return dir, err
	}
	targetFlags := targetOptions{strings.TrimSpace(*server), strings.TrimSpace(*tokenFile)}
	resolve := func(home string, kind domain.PrincipalKind) (clientTarget, error) {
		target, err := resolveTarget(home, targetFlags, kind)
		if err == nil {
			err = target.check(home)
		}
		if err == nil && session != "" {
			target.L3Session, err = readTokenFile(session)
		}
		return target, err
	}
	var run func(string) error
	var runOut func(string, bool) error
	subMode := outputAuto
	switch {
	case args[0] == "do":
		return doCLI(ctx, args[1:], *home, targetFlags, session, rootMode, stdout, stderr, dial, watchDeps)
	case args[0] == "home":
		if err := listProjectSpaces(ctx, *home, stdout); err != nil {
			return printError(stderr, err, 1)
		}
		return 0
	case args[0] == "ledger":
		return ledgerCLI(ctx, args[1:], selected, targetFlags, rootMode, stdout, stderr)
	case args[0] == "calibrate":
		return calibrateCLI(ctx, args[1:], selected, targetFlags, rootMode, stdout, stderr, dial)
	case args[0] == "init", args[0] == "watch", args[0] == "serve", args[0] == "node" && args[1] == "run":
		if rootMode != outputAuto {
			return printError(stderr, errors.New("--json and --text apply to operator commands only"), 2)
		}
		switch args[0] {
		case "init":
			if targetFlags != (targetOptions{}) {
				return printError(stderr, errors.New("init uses local ledger settings"), 2)
			}
			p := newOptions("init")
			owner := p.String("owner", "", "local human ID (required)")
			if err := p.parse(args[1:]); err != nil {
				return optionResult(err, stdout, stderr)
			}
			if err := serverSupported(); err != nil {
				return printError(stderr, err, 1)
			}
			if err := validateOwner(domain.ID(*owner)); err != nil {
				return printError(stderr, err, 2)
			}
			run = func(home string) error { return initialize(ctx, home, domain.ID(*owner), store.OpenSQLite) }
		case "watch", "serve":
			if targetFlags != (targetOptions{}) {
				return printError(stderr, errors.New("watch and serve use listener settings"), 2)
			}
			cfg, err := parseWatchArgs(args[0], args[1:])
			if err != nil {
				return optionResult(err, stdout, stderr)
			}
			if err := serverSupported(); err != nil {
				return printError(stderr, err, 1)
			}
			run = func(home string) error {
				if cfg.demo {
					return demoServe(ctx, home, cfg, stderr, watchDeps)
				}
				return watch(ctx, home, cfg, stderr, watchDeps)
			}
		case "node":
			cfg, err := parseNodeRunArgs(args[2:])
			if err != nil {
				return optionResult(err, stdout, stderr)
			}
			if err := nodeOptionsSupported(cfg.Hosting, false); err != nil {
				return printError(stderr, err, 1)
			}
			cfg.Target = targetFlags
			run = func(home string) error { return runNodeAgent(ctx, home, cfg, stderr, defaultNodeRunDeps()) }
		}
	case args[0] == "join":
		cfg, err := parseJoinArgs(args[1:], runtime.GOOS)
		if err != nil {
			return optionResult(err, stdout, stderr)
		}
		cfg.tokenFile = cmp.Or(cfg.tokenFile, targetFlags.tokenFile)
		if targetFlags.server != "" || (cfg.profile.Server == "" && cfg.tokenFile != "") {
			return printError(stderr, errors.New("join takes its server as a positional URL and one invite credential"), 2)
		}
		subMode = cfg.output
		if rootMode == outputAuto && subMode == outputAuto {
			subMode = outputText
		}
		runOut = func(home string, jsonOut bool) error { return runJoin(ctx, home, cfg, stdout, jsonOut, dial, discover) }
	case args[0] == "mcp":
		if len(args) > 1 {
			return printError(stderr, errors.New("mcp takes no arguments"), 2)
		}
		if rootMode != outputAuto {
			return printError(stderr, errors.New("--json and --text do not apply to mcp"), 2)
		}
		run = func(home string) error { return runMCP(ctx, home, resolve, os.Stdin, stdout) }
	case args[0] == "deadman":
		cfg, err := parseDeadmanArgs(args[1:])
		if err != nil {
			return optionResult(err, stdout, stderr)
		}
		targetFlags = targetFlags.withOverrides(cfg.Target)
		subMode = cfg.Output
		runOut = func(home string, jsonOut bool) error {
			target, err := resolve(home, domain.PrincipalNode)
			if err != nil {
				return err
			}
			client, err := dial(target.ClientConfig)
			if err != nil {
				return err
			}
			if cfg.NotifierCmd == "" {
				settings, err := readNodeConfig(home)
				if err != nil {
					return err
				}
				cfg.NotifierCmd = settings.DeadmanNotifier
			}
			d := &deadman{api: client, notifier: plugin.NewCommandNotifier(cfg.NotifierCmd, cfg.NotifierArgs...), clock: wallClock{},
				statePath: filepath.Join(home, deadmanStateFile), wait: cfg.MaxUnreachable}
			return d.run(ctx, cfg.Interval, func(res deadmanResult) error {
				return writeOperationOutput(stdout, opResult{data: res, text: formatDeadmanResult(res)}, jsonOut)
			})
		}
	case args[0] == "l3" && len(args) > 1 && slices.Contains([]string{"switch", "pause", "status", "renew"}, args[1]):
		action := args[1]
		req, mode, err := parseL3Control(action, args[2:])
		if err != nil {
			return optionResult(err, stdout, stderr)
		}
		subMode = mode
		runOut = func(home string, jsonOut bool) error {
			target, err := resolve(home, domain.PrincipalHuman)
			if err != nil {
				return err
			}
			res, err := l3Control(ctx, target, action, req)
			if err != nil {
				return err
			}
			return writeOperationOutput(stdout, res, jsonOut)
		}
	case args[0] == "l3" && len(args) > 1 && args[1] == "attention":
		cfg, err := parseL3AttentionArgs(args[2:])
		if err != nil {
			return optionResult(err, stdout, stderr)
		}
		runOut = func(home string, _ bool) error {
			return runL3Attention(home, cfg, stdout)
		}
	case args[0] == "l3" && len(args) > 1 && args[1] == "wait":
		cfg, err := parseL3WaitArgs(args[2:])
		if err != nil {
			return optionResult(err, stdout, stderr)
		}
		targetFlags = targetFlags.withOverrides(cfg.Target)
		subMode = cfg.Output
		runOut = func(home string, jsonOut bool) error {
			target, err := resolve(home, domain.PrincipalL3)
			if err != nil {
				return err
			}
			client, err := dial(target.ClientConfig)
			if err != nil {
				return err
			}
			return runL3Wait(ctx, cfg, stdout, jsonOut, client)
		}
	case args[0] == "token" && args[1] == "mint":
		cfg, err := parseTokenMint(args[2:])
		if err != nil {
			return optionResult(err, stdout, stderr)
		}
		subMode = cfg.output
		runOut = func(home string, jsonOut bool) error {
			target, err := resolve(home, domain.PrincipalHuman)
			if err != nil {
				return err
			}
			return mintToken(ctx, target, cfg, stdout, jsonOut, dial)
		}
	case args[0] == "node" && args[1] == "runs":
		if err := parseNodeRunsArgs(args[2:]); err != nil {
			return optionResult(err, stdout, stderr)
		}
		runOut = func(home string, jsonOut bool) error {
			return runNodeRuns(filepath.Join(home, stateName), stdout, jsonOut, time.Now())
		}
	case args[0] == "node" && args[1] == "attach":
		if rootMode != outputAuto {
			return printError(stderr, errors.New("--json and --text apply to operator commands only"), 2)
		}
		cfg, err := parseNodeAttachArgs(args[2:])
		if err != nil {
			return optionResult(err, stdout, stderr)
		}
		run = func(home string) error {
			target, err := resolve(home, domain.PrincipalHuman)
			if err != nil {
				return err
			}
			return runNodeAttach(ctx, home, target, dial, cfg, os.Stdin, stdout, stderr)
		}
	case args[0] == "node" && args[1] == "service":
		if rootMode != outputAuto {
			return printError(stderr, errors.New("--json and --text apply to operator commands only"), 2)
		}
		cfg, err := parseNodeServiceArgs(args[2:])
		if err != nil {
			return optionResult(err, stdout, stderr)
		}
		if err := nodeOptionsSupported(cfg.HostL3, false); err != nil {
			return printError(stderr, err, 1)
		}
		run = func(home string) error { return runNodeService(home, cfg, stdout) }
	case args[0] == "node" && args[1] == "doctor":
		cfg, mode, err := parseNodeDoctorArgs(args[2:])
		if err != nil {
			return optionResult(err, stdout, stderr)
		}
		cfg.Target, subMode = targetFlags, mode
		runOut = func(home string, jsonOut bool) error {
			checks, err := runNodeDoctor(ctx, home, cfg, defaultNodeRunDeps())
			if err != nil {
				return err
			}
			return writeDoctorOutput(stdout, checks, jsonOut)
		}
	case args[0] == "node" && args[1] == "upgrade":
		if rootMode != outputAuto {
			return printError(stderr, errors.New("--json and --text apply to operator commands only"), 2)
		}
		cfg, err := parseNodeUpgradeArgs(args[2:])
		if err != nil {
			return optionResult(err, stdout, stderr)
		}
		cfg.Target = targetFlags
		run = func(home string) error {
			return runNodeUpgrade(ctx, home, cfg, stdout)
		}
	case args[0] == "node" && args[1] == "register":
		cfg, err := parseNodeRegisterArgs(args[2:], runtime.GOOS)
		if err != nil {
			return optionResult(err, stdout, stderr)
		}
		subMode = cfg.output
		runOut = func(home string, jsonOut bool) error {
			target, err := resolve(home, domain.PrincipalHuman)
			if err != nil {
				return err
			}
			if target.BaseURL != "" || target.Token != "" {
				return errors.New("node register requires the watcher's local Unix socket; use teuet join for remote onboarding")
			}
			return runNodeRegisterClient(ctx, home, cfg, stdout, jsonOut)
		}
	case args[0] == "publisher" && args[1] == "check":
		check, mode, err := parsePublisherCheck(args[2:])
		if err != nil {
			return optionResult(err, stdout, stderr)
		}
		jsonOut, err := wantJSON(rootMode, mode, stdout)
		if err != nil {
			return printError(stderr, err, 2)
		}
		if err := runPublisherCheck(ctx, check, stdout, stderr, jsonOut); err != nil {
			return printError(stderr, err, 1)
		}
		return 0
	case len(args) > 1 && args[0] == "genome" && (args[1] == "export" || args[1] == "import"):
		op, mode, err := parseGenomePack(args[1:])
		if err != nil {
			return optionResult(err, stdout, stderr)
		}
		subMode = mode
		runOut = func(home string, jsonOut bool) error {
			target, err := resolve(home, domain.PrincipalHuman)
			if err != nil {
				return err
			}
			client, err := dial(target.ClientConfig)
			if err != nil {
				return err
			}
			result, err := op(ctx, client)
			if err != nil {
				return err
			}
			return writeOperationOutput(stdout, result, jsonOut)
		}
	default:
		parsed, err := parseOperator(args)
		if err != nil {
			return optionResult(err, stdout, stderr)
		}
		subMode = parsed.output
		runOut = func(home string, jsonOut bool) error {
			kind := domain.PrincipalHuman
			if args[0] == "l3" {
				kind = domain.PrincipalL3
			}
			target, err := resolve(home, kind)
			if err != nil {
				return err
			}
			if target.BaseURL != "" || target.Token != "" || target.L3Session != "" && !parsed.localPlanner {
				return runRemoteOperator(ctx, target, parsed, stdout, jsonOut, dial)
			}
			req := request{Args: args, session: target.L3Session, JournalContent: parsed.journalContent}
			err = callLocal(ctx, home, req, stdout, jsonOut)
			if errors.Is(err, errWatcherUnavailable) && (args[0] == "show" || len(args) > 1 && args[0] == "dossier" && args[1] == "show") {
				return showOffline(ctx, home, parsed, stdout, jsonOut, watchDeps)
			}
			return err
		}
	}
	if runOut != nil {
		jsonOut, err := wantJSON(rootMode, subMode, stdout)
		if err != nil {
			return printError(stderr, err, 2)
		}
		run = func(home string) error { return runOut(home, jsonOut) }
	}

	dir, err := selected()
	if targetFlags.server != "" && errors.Is(err, errNoProjectHome) {
		dir, err = homePath(*home)
	}
	if err == nil {
		err = run(dir)
	}
	if errors.Is(err, errNodeIDRequired) {
		return printError(stderr, err, 2)
	}
	if errors.Is(err, errWaitTimedOut) {
		return printError(stderr, err, waitTimeoutExitCode)
	}
	if err != nil {
		return printError(stderr, err, 1)
	}
	return 0
}

func wantJSON(root, sub outputMode, stdout io.Writer) (bool, error) {
	if root != outputAuto && sub != outputAuto && root != sub {
		return false, errors.New("--json and --text cannot be used together")
	}
	mode := root
	if sub != outputAuto {
		mode = sub
	}
	return mode == outputJSON || (mode == outputAuto && defaultJSON(stdout)), nil
}

func defaultJSON(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice == 0
}

func homePath(home string) (string, error) {
	if home == "" {
		dir, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		home = filepath.Join(dir, ".teuet")
	}
	return filepath.Abs(home)
}

func optionResult(err error, stdout, stderr io.Writer) int {
	var help helpError
	if errors.As(err, &help) {
		fmt.Fprint(stdout, help)
		return 0
	}
	return printError(stderr, err, 2)
}

func printError(w io.Writer, err error, status int) int {
	fmt.Fprintf(w, "teuet: %s\n", err)
	return status
}
