package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestCommandExit(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		arg, text string
		status    int
	}{
		{"--help", "Usage: teuet", 0},
		{"budget", "budget set", 0},
		{"node", "node register|run", 0},
		{"finding", "finding ack|act|dismiss", 0},
		{"blind-sample", "blind-sample review", 0},
		{"eval", "eval add", 0},
		{"proposal", "proposal show|replay|approve|reject", 0},
		{"rule", "rule add|again|keep|drop|rollback", 0},
		{"genome", "genome rollback", 0},
		{"unexpected", "unknown operator command", 2},
	} {
		t.Run(test.arg, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestMainHelper$", "--", test.arg)
			cmd.Env = append(os.Environ(), "TEUET_TEST_MAIN=1")
			output, err := cmd.CombinedOutput()
			status := 0
			if err != nil {
				exit, ok := err.(*exec.ExitError)
				if !ok {
					t.Fatal(err)
				}
				status = exit.ExitCode()
			}
			if status != test.status || !strings.Contains(string(output), test.text) {
				t.Fatalf("exit = %d, output = %s", status, output)
			}
		})
	}
}

func TestMainHelper(t *testing.T) {
	if os.Getenv("TEUET_TEST_MAIN") != "1" {
		return
	}
	os.Args = []string{"teuet", os.Args[len(os.Args)-1]}
	main()
}
