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
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/observer"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/store"
)

type helpError string

func (e helpError) Error() string { return string(e) }

// Run handles one teuet invocation and returns its process exit status (SPEC §14.1).
func Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == resourceHolderArg {
		return resourceHolder(args[1:], stdin, stdout, stderr)
	}
	return runCLI(ctx, args, stdout, stderr, dialCommand, defaultWatchDeps(), nodeagent.DiscoverRuntimes, stdin)
}

func runCLI(ctx context.Context, args []string, stdout, stderr io.Writer, dial commandDialer, watchDeps watchDeps, discover runtimeDiscovery, input ...io.Reader) int {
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

	if len(args) == 0 || args[0] == "help" {
		fmt.Fprint(stdout, usage)
		return 0
	}
	cmd, n, group := matchCommand(args, true)
	help := len(args) > 1 && (args[1] == "-h" || args[1] == "--help")
	if group != "" && group == args[0] && !strings.Contains(group, " ") && (len(args) == 1 || help) {
		fmt.Fprint(stdout, usage)
		return 0
	}
	if help && n == 1 && cmd != nil && cmd.help != "" {
		cmd.printHelp(stdout)
		return 0
	}
	if cmd == nil {
		// A nested group without a verb is a usage error.
		return printError(stderr, unknownCommand(group), 2)
	}

	reason := "TEUET_HOME"
	root.Visit(func(f *flag.Flag) {
		if f.Name == "home" {
			reason = "--home"
		}
	})
	c := invocation{ctx: ctx, args: args, command: cmd, home: *home, homeReason: reason,
		target:  targetOptions{strings.TrimSpace(*server), strings.TrimSpace(*tokenFile)},
		session: session, mode: rootMode, stdout: stdout, stderr: stderr, dial: dial,
		watchDeps: watchDeps, discover: discover}
	if len(input) > 0 {
		c.stdin = input[0]
	}
	if cmd.run != nil {
		return cmd.run(&c, args[n:])
	}
	return c.runOperator(args[n:])
}

type invocation struct {
	ctx              context.Context
	args             []string
	command          *command
	home, homeReason string
	target           targetOptions
	session          string
	mode             outputMode
	stdin            io.Reader
	stdout, stderr   io.Writer
	dial             commandDialer
	watchDeps        watchDeps
	discover         runtimeDiscovery
}

func (c *invocation) selectHome() (string, error) {
	name := c.args[0]
	if c.command.name == "node join" {
		name = c.args[1]
	}
	dir, _, err := selectHome(c.ctx, c.home, c.homeReason, name)
	return dir, err
}

func (c *invocation) resolve(home string, kind domain.PrincipalKind) (clientTarget, error) {
	target, err := resolveTarget(home, c.target, kind)
	if err == nil {
		err = target.check(home)
	}
	if err == nil && c.session != "" {
		target.L3Session, err = readTokenFile(c.session)
	}
	return target, err
}

func (c *invocation) withOutput(mode outputMode, run func(string, bool) error) int {
	jsonOut, err := wantJSON(c.mode, mode, c.stdout)
	if err != nil {
		return printError(c.stderr, err, 2)
	}
	return c.inHome(func(home string) error { return run(home, jsonOut) })
}

func (c *invocation) withClient(mode outputMode, kind domain.PrincipalKind, run func(string, commandClient, bool) error) int {
	return c.withOutput(mode, func(home string, jsonOut bool) error {
		target, err := c.resolve(home, kind)
		if err != nil {
			return err
		}
		client, err := c.dial(target.ClientConfig)
		if err != nil {
			return err
		}
		return run(home, client, jsonOut)
	})
}

func (c *invocation) inHome(run func(string) error) int {
	dir, err := c.selectHome()
	if c.target.server != "" && errors.Is(err, errNoProjectHome) {
		dir, err = homePath(c.home)
	}
	if err == nil {
		err = run(dir)
	}
	switch {
	case errors.Is(err, errJoinUnready):
		return 1
	case errors.Is(err, errNodeIDRequired):
		return printError(c.stderr, err, 2)
	case errors.Is(err, errWaitTimedOut):
		return printError(c.stderr, err, waitTimeoutExitCode)
	default:
		return printError(c.stderr, err, 1)
	}
}

func (c *invocation) runOperator(args []string) int {
	parsed, err := c.command.parse(args, os.Stdin)
	if err != nil {
		return optionResult(err, c.stdout, c.stderr)
	}
	return c.withOutput(parsed.output, func(home string, jsonOut bool) error {
		kind := domain.PrincipalHuman
		if c.args[0] == "l3" {
			kind = domain.PrincipalL3
		}
		target, err := c.resolve(home, kind)
		if err != nil {
			return err
		}
		if target.BaseURL != "" || target.Token != "" || target.L3Session != "" && !parsed.localPlanner {
			err = runRemoteOperator(c.ctx, target, parsed, c.stdout, jsonOut, c.dial)
		} else {
			req := request{Args: c.args, session: target.L3Session, JournalContent: parsed.journalContent}
			err = callLocal(c.ctx, home, req, c.stdout, jsonOut)
			if errors.Is(err, errWatcherUnavailable) && parsed.offline && !strings.Contains(c.args[0], " ") {
				return showOffline(c.ctx, home, parsed, c.stdout, jsonOut, c.watchDeps)
			}
		}
		if c.command.name == "node retire" && err != nil && (errors.Is(err, kernel.ErrForbidden) || err.Error() == kernel.ErrForbidden.Error()) {
			command := c.commandPrefix() + " node retire"
			for _, arg := range args {
				command += " " + quoteJoinHome(arg)
			}
			return fmt.Errorf("only the node owner or, for a lost node, the team owner can retire it. Ask them to run `%s` with their own credentials", command)
		}
		return err
	})
}

func (c *invocation) do(args []string) int {
	return doCLI(c.ctx, args, c.home, c.target, c.session, c.mode, c.stdout, c.stderr, c.dial, c.watchDeps)
}

func (c *invocation) scopedTest(args []string) int {
	if len(args) != 1 || args[0] == "" || strings.HasPrefix(args[0], "-") {
		return printError(c.stderr, errors.New("usage: teuet scoped-test <target-ref-or-commit>"), 2)
	}
	dir, err := os.Getwd()
	if err != nil {
		return printError(c.stderr, err, 1)
	}
	check, err := nodeagent.ScopedWorktreeCheck(c.ctx, dir, args[0])
	if err != nil {
		return printError(c.stderr, err, 1)
	}
	if check == nil {
		fmt.Fprintln(c.stdout, "No affected Go packages to test.")
		return 0
	}
	res, err := plugin.RunScopedGoTest(c.ctx, dir, os.Environ(), check.Spec, nil)
	var exited *exec.ExitError
	if err != nil && !errors.As(err, &exited) {
		return printError(c.stderr, err, 1)
	}
	if res.ExitCode != 0 {
		fmt.Fprintln(c.stderr, kernel.ScopedGoTestFailure(res))
		return 1
	}
	fmt.Fprintln(c.stdout, "Scoped Go tests passed.")
	return 0
}

func (c *invocation) version(_ []string) int {
	fmt.Fprintln(c.stdout, Version)
	return 0
}

func (c *invocation) listHomes(_ []string) int {
	return printError(c.stderr, listProjectSpaces(c.ctx, c.home, c.stdout), 1)
}

func (c *invocation) initialize(args []string) int {
	if c.target != (targetOptions{}) {
		return printError(c.stderr, errors.New("init uses local ledger settings"), 2)
	}
	p := newOptions(c.command.name)
	owner := p.String("owner", "", "local human ID (required)")
	if err := p.parse(args); err != nil {
		return optionResult(err, c.stdout, c.stderr)
	}
	if err := serverSupported(); err != nil {
		return printError(c.stderr, err, 1)
	}
	if err := validateOwner(domain.ID(*owner)); err != nil {
		return printError(c.stderr, err, 2)
	}
	return c.inHome(func(home string) error { return initialize(c.ctx, home, domain.ID(*owner), store.OpenSQLite) })
}

func (c *invocation) watch(args []string) int {
	if c.target != (targetOptions{}) {
		return printError(c.stderr, errors.New("watch and serve use listener settings"), 2)
	}
	cfg, err := parseWatchArgs(c.command.name, args)
	if err != nil {
		return optionResult(err, c.stdout, c.stderr)
	}
	if err := serverSupported(); err != nil {
		return printError(c.stderr, err, 1)
	}
	return c.inHome(func(home string) error {
		if cfg.demo {
			return demoServe(c.ctx, home, cfg, c.stderr, c.watchDeps)
		}
		return watch(c.ctx, home, cfg, c.stderr, c.watchDeps)
	})
}

func (c *invocation) nodeRun(cfg nodeRunConfig) int {
	if err := nodeOptionsSupported(cfg.Hosting, false); err != nil {
		return printError(c.stderr, err, 1)
	}
	cfg.Target = c.target
	return c.inHome(func(home string) error { return runNodeAgent(c.ctx, home, cfg, c.stderr, defaultNodeRunDeps()) })
}

func (c *invocation) commandPrefix() string {
	if c.home != "" {
		return "teuet --home " + quoteJoinHome(c.home)
	}
	return "teuet"
}

func (c *invocation) join(args []string) int {
	cfg, err := parseJoinArgs(args, runtime.GOOS)
	if err != nil {
		if errors.Is(err, errInvalidLink) {
			return printError(c.stderr, fmt.Errorf("%w. Run `%s join` and paste the whole link", err, c.commandPrefix()), 2)
		}
		return optionResult(err, c.stdout, c.stderr)
	}
	cfg.retry = c.commandPrefix() + " join"
	cfg.setup.input, cfg.setup.prompts = c.stdin, c.stderr
	cfg.tokenFile = cmp.Or(cfg.tokenFile, c.target.tokenFile)
	if c.target.server != "" || (cfg.profile.Server == "" && cfg.tokenFile != "") {
		return printError(c.stderr, errors.New("join takes its server as a positional URL and one invite credential"), 2)
	}
	mode := cfg.output
	if c.mode == outputAuto && mode == outputAuto {
		mode = outputText
	}
	return c.withOutput(mode, func(home string, jsonOut bool) error {
		if c.home == "" {
			cfg.commitHome = func() error {
				base, err := homePath("")
				if err != nil || base == home {
					return err
				}
				common, err := observer.CommonDir(c.ctx, ".")
				if err != nil {
					return err
				}
				selected, _, err := selectProject(c.ctx, base, common, true, true)
				if err == nil && selected != home {
					return errors.New("the checkout's home changed during join")
				}
				return err
			}
		}
		return runJoin(c.ctx, home, cfg, c.stdout, c.stderr, jsonOut, c.dial, c.discover)
	})
}

func (c *invocation) mcp(args []string) int {
	if len(args) > 0 {
		return printError(c.stderr, errors.New("mcp takes no arguments"), 2)
	}
	if c.mode != outputAuto {
		return printError(c.stderr, errors.New("--json and --text do not apply to mcp"), 2)
	}
	return c.inHome(func(home string) error { return runMCP(c.ctx, home, c.resolve, os.Stdin, c.stdout) })
}

func (c *invocation) deadman(cfg deadmanConfig) int {
	c.target = c.target.withOverrides(cfg.Target)
	return c.withClient(cfg.Output, domain.PrincipalNode, func(home string, client commandClient, jsonOut bool) error {
		if cfg.NotifierCmd == "" {
			settings, err := readNodeConfig(home)
			if err != nil {
				return err
			}
			cfg.NotifierCmd = settings.DeadmanNotifier
		}
		d := &deadman{api: client, notifier: plugin.NewCommandNotifier(cfg.NotifierCmd, cfg.NotifierArgs...), clock: wallClock{},
			statePath: filepath.Join(home, deadmanStateFile), wait: cfg.MaxUnreachable}
		return d.run(c.ctx, cfg.Interval, func(res deadmanResult) error {
			return writeOperationOutput(c.stdout, opResult{data: res, text: formatDeadmanResult(res)}, jsonOut)
		})
	})
}

func (c *invocation) l3Control(args []string) int {
	_, action, _ := strings.Cut(c.command.name, " ")
	req, mode, err := parseL3Control(action, args)
	if err != nil {
		return optionResult(err, c.stdout, c.stderr)
	}
	return c.withOutput(mode, func(home string, jsonOut bool) error {
		target, err := c.resolve(home, domain.PrincipalHuman)
		if err != nil {
			return err
		}
		res, err := l3Control(c.ctx, target, action, req)
		if err != nil {
			return err
		}
		return writeOperationOutput(c.stdout, res, jsonOut)
	})
}

func (c *invocation) l3Attention(cfg l3AttentionConfig) int {
	return c.withOutput(outputAuto, func(home string, _ bool) error {
		return runL3Attention(home, cfg, c.stdout)
	})
}

func (c *invocation) l3Wait(cfg waitConfig) int {
	c.target = c.target.withOverrides(cfg.Target)
	return c.withClient(cfg.Output, domain.PrincipalL3, func(_ string, client commandClient, jsonOut bool) error {
		return runL3Wait(c.ctx, cfg, c.stdout, jsonOut, client)
	})
}

func (c *invocation) tokenMint(cfg tokenMintConfig) int {
	return c.withOutput(cfg.output, func(home string, jsonOut bool) error {
		target, err := c.resolve(home, domain.PrincipalHuman)
		if err != nil {
			return err
		}
		return mintToken(c.ctx, target, cfg, c.stdout, jsonOut, c.dial)
	})
}

func (c *invocation) nodeRuns(args []string) int {
	if err := parseNodeRunsArgs(args); err != nil {
		return optionResult(err, c.stdout, c.stderr)
	}
	return c.withOutput(outputAuto, func(home string, jsonOut bool) error {
		return runNodeRuns(filepath.Join(home, stateName), c.stdout, jsonOut, time.Now())
	})
}

func (c *invocation) nodeAttach(cfg nodeAttachConfig) int {
	return c.inHome(func(home string) error {
		target, err := c.resolve(home, domain.PrincipalHuman)
		if err != nil {
			return err
		}
		return runNodeAttach(c.ctx, home, target, c.dial, cfg, os.Stdin, c.stdout, c.stderr)
	})
}

func (c *invocation) nodeService(cfg nodeServiceConfig) int {
	if err := nodeOptionsSupported(cfg.HostL3, false); err != nil {
		return printError(c.stderr, err, 1)
	}
	return c.inHome(func(home string) error { return runNodeService(home, cfg, c.stdout) })
}

func (c *invocation) nodeDoctor(args []string) int {
	cfg, mode, err := parseNodeDoctorArgs(args)
	if err != nil {
		return optionResult(err, c.stdout, c.stderr)
	}
	cfg.Target = c.target
	return c.withOutput(mode, func(home string, jsonOut bool) error {
		checks, err := runNodeDoctor(c.ctx, home, cfg, defaultNodeRunDeps())
		if err != nil {
			return err
		}
		return writeDoctorOutput(c.stdout, checks, jsonOut)
	})
}

func (c *invocation) nodeUpgrade(cfg nodeUpgradeConfig) int {
	if cfg.Rollback {
		return printError(c.stderr, runNodeUpgrade(c.ctx, "", cfg, c.stdout), 1)
	}
	cfg.Target = c.target
	return c.inHome(func(home string) error {
		return runNodeUpgrade(c.ctx, home, cfg, c.stdout)
	})
}

func (c *invocation) nodeRegister(args []string) int {
	cfg, err := parseNodeRegisterArgs(args, runtime.GOOS)
	if err != nil {
		return optionResult(err, c.stdout, c.stderr)
	}
	return c.withOutput(cfg.output, func(home string, jsonOut bool) error {
		target, err := c.resolve(home, domain.PrincipalHuman)
		if err != nil {
			return err
		}
		if target.BaseURL != "" || target.Token != "" {
			return errors.New("node register requires the watcher's local Unix socket; use teuet join for remote onboarding")
		}
		return runNodeRegisterClient(c.ctx, home, cfg, c.stdout, jsonOut)
	})
}

func (c *invocation) publisherCheck(args []string) int {
	check, mode, err := parsePublisherCheck(args)
	if err != nil {
		return optionResult(err, c.stdout, c.stderr)
	}
	jsonOut, err := wantJSON(c.mode, mode, c.stdout)
	if err != nil {
		return printError(c.stderr, err, 2)
	}
	return printError(c.stderr, runPublisherCheck(c.ctx, check, c.stdout, c.stderr, jsonOut), 1)
}

func (c *invocation) genomePack(args []string) int {
	op, mode, err := parseGenomePack(c.command.name, args)
	if err != nil {
		return optionResult(err, c.stdout, c.stderr)
	}
	return c.withClient(mode, domain.PrincipalHuman, func(_ string, client commandClient, jsonOut bool) error {
		result, err := op(c.ctx, client)
		if err != nil {
			return err
		}
		return writeOperationOutput(c.stdout, result, jsonOut)
	})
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
	if err == nil {
		return 0
	}
	fmt.Fprintf(w, "teuet: %s\n", err)
	return status
}
