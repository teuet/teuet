package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/teuet/teuet/internal/cli"
)

func main() {
	os.Exit(run())
}

func run() int {
	args := os.Args[1:]
	ctx := context.Background()
	if isNodeRun(args) {
		closeIO, err := nodeProcessIO()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		defer closeIO()
	}
	// `node run` manages its own SIGINT/SIGTERM handling to drain in-flight runs
	// instead of cancelling everything on the first signal (SPEC §8.1): it wants
	// one context for claiming new leases and a second, longer-lived one for runs
	// already leased. Every other command keeps the single-stage cancellation
	// signal.NotifyContext gives below.
	if isDo(args) {
		ignoreDoSignals()
		signals := make(chan os.Signal, 2)
		signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
		defer signal.Stop(signals)
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		go func() {
			<-signals
			cancel()
			<-signals
			os.Exit(130)
		}()
	} else if !isNodeRun(args) && !isUse(args) {
		var stop context.CancelFunc
		ctx, stop = signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer stop()
	}
	return cli.Run(ctx, args, os.Stdin, os.Stdout, os.Stderr)
}

// isNodeRun reports whether args invoke `teuet node run`, skipping over the global
// flags that may precede it (--home, --server, --token-file take a value; --json
// and --text do not), matching the root flag set cli.Run parses.
func isNodeRun(args []string) bool {
	flags := rootFlags()
	return flags.Parse(args) == nil && flags.Arg(0) == "node" && flags.Arg(1) == "run"
}

func isDo(args []string) bool {
	flags := rootFlags()
	return flags.Parse(args) == nil && flags.Arg(0) == "do"
}

// use relays signals to the command itself.
func isUse(args []string) bool {
	flags := rootFlags()
	return flags.Parse(args) == nil && flags.Arg(0) == "use"
}

func rootFlags() *flag.FlagSet {
	flags := flag.NewFlagSet("teuet", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	for _, name := range []string{"home", "server", "token-file", "l3-session"} {
		flags.String(name, "", "")
	}
	flags.Bool("json", false, "")
	flags.Bool("text", false, "")
	return flags
}
