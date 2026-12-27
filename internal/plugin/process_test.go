package plugin

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"runtime"
	"testing"
	"time"
)

func TestStreamDetachedCommandStartupRetry(t *testing.T) {
	status := uint32(0xc0000142)
	dllInitFailed := int(status)
	exitErr := errors.New("child exited")
	for _, tc := range []struct {
		name, goos, stdout, stderr string
		initialCode, wantCode      int
		wantStarts, successOn      int
	}{
		{name: "recovers", goos: "windows", initialCode: dllInitFailed, wantStarts: 3, successOn: 3},
		{name: "exhausted", goos: "windows", initialCode: dllInitFailed, wantCode: dllInitFailed, wantStarts: 3},
		{name: "stdout", goos: "windows", stdout: "\r\n", initialCode: dllInitFailed, wantCode: dllInitFailed, wantStarts: 1},
		{name: "stderr", goos: "windows", stderr: " ", initialCode: dllInitFailed, wantCode: dllInitFailed, wantStarts: 1},
		{name: "another exit code", goos: "windows", initialCode: 1, wantCode: 1, wantStarts: 1},
		{name: "non-Windows", goos: "linux", initialCode: dllInitFailed, wantCode: dllInitFailed, wantStarts: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			starts := 0
			start := func(cmd *exec.Cmd) (*process, *os.File, error) {
				starts++
				stdout, writer, err := os.Pipe()
				if err != nil {
					return nil, nil, err
				}
				defer writer.Close()
				p := &process{done: make(chan struct{}), code: tc.initialCode, err: exitErr}
				out := tc.stdout
				if starts == tc.successOn {
					p.code, p.err, out = 0, nil, "success\n"
				}
				_, _ = io.WriteString(writer, out)
				_, _ = io.WriteString(cmd.Stderr, tc.stderr)
				close(p.done)
				return p, stdout, nil
			}
			var output string
			stderr, code, err := streamDetachedCommand(t.Context(), tc.goos, start, "", nil, nil, func(line []byte) error {
				output += string(line)
				return nil
			}, os.Args[0])
			wantErr, wantOutput := exitErr, ""
			if tc.wantCode == 0 {
				wantErr, wantOutput = nil, "success"
			}
			if starts != tc.wantStarts || code != tc.wantCode || err != wantErr || output != wantOutput || stderr != tc.stderr {
				t.Fatalf("got %d starts, exit %d (%v), stdout %q, stderr %q; want %d starts, exit %d (%v), stdout %q, stderr %q",
					starts, code, err, output, stderr, tc.wantStarts, tc.wantCode, wantErr, wantOutput, tc.stderr)
			}
		})
	}
}

func TestClassifyRuntimeDLLInitFailure(t *testing.T) {
	status := uint32(0xc0000142)
	got := ClassifyRuntimeError(int(status), "", time.Time{})
	if runtime.GOOS == "windows" {
		if got.Class != ErrorEnvironment || got.Message != "Windows could not start the program (0xC0000142)" {
			t.Fatalf("unexpected Windows startup diagnostic: %+v", got)
		}
	} else if got.Class != ErrorFailure {
		t.Fatalf("unexpected diagnostic outside Windows: %+v", got)
	}
}
