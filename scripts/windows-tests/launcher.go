//go:build ignore

// The Linux command cross-builds this launcher for the delivered checkout.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/teuet/teuet/internal/plugin"
)

func main() {
	wire := json.NewEncoder(os.Stdout)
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
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Second)
	defer cancel()
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		cancel()
	}()
	env := append(os.Environ(), "TMPDIR="+temp, "TEMP="+temp, "TMP="+temp,
		"GOCACHE="+filepath.Join(root, "gocache"), "GOPATH="+filepath.Join(root, "gopath"),
		"GOMODCACHE="+filepath.Join(root, "gopath", "pkg", "mod"), "GOENV=off", "GOTOOLCHAIN=local",
		"TEST_TELEMETRY_DIR="+filepath.Join(temp, "telemetry"),
		"TEUET_CI_WINDOWS_TASK=", "TEUET_LIVE_CLI_TESTS=", "TEUET_TEST_ADAPTER=")
	if goRoot := os.Getenv("TEUET_WINDOWS_TEST_GOROOT"); goRoot != "" {
		env = append(env, "GOROOT="+goRoot, "PATH="+filepath.Join(goRoot, "bin")+";"+os.Getenv("PATH"))
	}
	program := filepath.Join(root, "bin", os.Args[1])
	result, err := plugin.RunDetachedCommand(ctx, "", env, nil, 16<<20, program, os.Args[2:]...)
	message := ""
	if err != nil {
		message = err.Error()
	}
	_ = wire.Encode(struct {
		Stdout, Stderr, Error string
		ExitCode              int
	}{result.Stdout, result.Stderr, message, result.ExitCode})
}
