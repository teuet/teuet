package main

import (
	"context"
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
	// `node run` manages its own SIGINT/SIGTERM handling to drain in-flight runs
	// instead of cancelling everything on the first signal (SPEC §8.1): it wants
	// one context for claiming new leases and a second, longer-lived one for runs
	// already leased. Every other command keeps the single-stage cancellation
	// signal.NotifyContext gives below.
	if !isNodeRun(args) {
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
	i := 0
	for i < len(args) && len(args[i]) > 0 && args[i][0] == '-' {
		switch args[i] {
		case "--json", "--text":
			i++
		default:
			i += 2
		}
	}
	return i+1 < len(args) && args[i] == "node" && args[i+1] == "run"
}
