//go:build unix

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"testing"
)

func waitForResourceTestSignal() {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM)
	fmt.Fprintln(os.Stdout, os.Getpid())
	<-signals
	os.Exit(42)
}

func TestUseForwardsSignal(t *testing.T) {
	run := startResourceTest(t, resourceTestHome(t, 1), "compile", "signal")
	run.started(t)
	if err := run.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	var exit *exec.ExitError
	if err := run.cmd.Wait(); !errors.As(err, &exit) || exit.ExitCode() != 42 {
		t.Fatalf("exit = %v", err)
	}
}
