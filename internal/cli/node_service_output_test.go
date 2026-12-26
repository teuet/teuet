package cli

import (
	"errors"
	"testing"

	"github.com/teuet/teuet/internal/powershell"
)

func TestWindowsNodeServicePowerShellOutput(t *testing.T) {
	const progress = "#< CLIXML\r\n" +
		`<Objs Version="1.1.0.1" xmlns="http://schemas.microsoft.com/powershell/2004/04"><Obj S="progress"><MS><PR N="Record"><AV>Preparing modules for first use.</AV></PR></MS></Obj></Objs>` + "\r\n"
	const profile = "profile loaded\r\n"
	exit := errors.New("exit status 1")
	for _, test := range []struct {
		name   string
		stdout string
		stderr string
		exit   error
		state  string
		err    string
	}{
		{name: "status", stdout: profile + progress + "teuet-result: not installed\r\n" + profile, stderr: progress, state: "not installed"},
		{name: "mutation", stdout: profile + "teuet-result: \r\n", stderr: progress},
		{name: "error", stdout: profile, stderr: progress + "teuet: Access denied for espace été.\r\n", exit: exit, err: "exit status 1: Access denied for espace été."},
		{name: "missing", stdout: profile, stderr: progress, err: "PowerShell returned no result"},
		{name: "startup error", stdout: profile, stderr: progress, exit: exit, err: "exit status 1"},
	} {
		t.Run(test.name, func(t *testing.T) {
			state, err := powershell.Result(test.stdout, test.stderr, test.exit)
			if state != test.state {
				t.Errorf("state = %q, want %q", state, test.state)
			}
			if test.err == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || err.Error() != test.err || (test.exit != nil && !errors.Is(err, test.exit)) {
				t.Fatalf("error = %v, want %q", err, test.err)
			}
		})
	}
}
