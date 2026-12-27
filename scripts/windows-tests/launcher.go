//go:build ignore

// The Linux command cross-builds this launcher for the delivered checkout.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/teuet/teuet/internal/plugin"
)

func main() {
	wire := json.NewEncoder(os.Stdout)
	goRoot := os.Getenv("TEUET_WINDOWS_TEST_GOROOT")
	if len(os.Args) == 1 {
		_, err := exec.LookPath("go.exe")
		_ = wire.Encode(goRoot != "" || err == nil)
		return
	}
	_ = wire.Encode(true)

	self, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return
	}
	root := filepath.Dir(self)
	temp, err := os.MkdirTemp(root, "temp-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return
	}
	defer os.RemoveAll(temp)

	// Allow the test binary to print its own timeout diagnostics first.
	const limit = 100 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		cancel()
	}()
	env := append(os.Environ(), "TMPDIR="+temp, "TEMP="+temp, "TMP="+temp,
		"GOCACHE="+filepath.Join(filepath.Dir(root), "windows-tests-gocache"), "GOPATH="+filepath.Join(root, "gopath"),
		"GOMODCACHE="+filepath.Join(root, "gopath", "pkg", "mod"), "GOENV=off", "GOTOOLCHAIN=local",
		"TEST_TELEMETRY_DIR="+filepath.Join(temp, "telemetry"),
		"TEUET_CI_WINDOWS_TASK=", "TEUET_LIVE_CLI_TESTS=", "TEUET_TEST_ADAPTER=")
	if goRoot != "" {
		env = append(env, "GOROOT="+goRoot, "PATH="+filepath.Join(goRoot, "bin")+";"+os.Getenv("PATH"))
	}
	program := filepath.Join(root, "bin", os.Args[1])
	result, err := plugin.RunDetachedCommand(ctx, "", env, nil, 16<<20, program, os.Args[2:]...)
	message := ""
	if err != nil {
		message = err.Error()
	}
	var timeout time.Duration
	if ctx.Err() == context.DeadlineExceeded {
		timeout = limit
	}
	_ = wire.Encode(struct {
		Stdout, Stderr, Error string
		ExitCode              int
		Timeout               time.Duration
	}{result.Stdout, result.Stderr, message, result.ExitCode, timeout})
}
