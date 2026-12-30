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
	"golang.org/x/sys/windows"
)

// Git and Go can expand a short name while the test still holds the original
// spelling. On volumes without 8.3 names, use a private directory junction.
func tempPath(dir string) (string, error) {
	name, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return "", err
	}
	buf := make([]uint16, windows.MAX_PATH)
	n, err := windows.GetShortPathName(name, &buf[0], uint32(len(buf)))
	if err == nil && n != 0 && n < uint32(len(buf)) {
		if short := windows.UTF16ToString(buf); short != dir {
			return short, nil
		}
	}
	link := dir + "-alias"
	cmd := exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", filepath.Base(link), filepath.Base(dir))
	cmd.Dir = filepath.Dir(dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("create temporary junction: %w: %s", err, out)
	}
	return link, nil
}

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
	dir, err := os.MkdirTemp(root, "temp-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return
	}
	defer os.RemoveAll(dir)
	temp, err := tempPath(dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return
	}
	// Allow the test binary to print its own timeout diagnostics first.
	const limit = 135 * time.Second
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
	if temp == dir+"-alias" {
		defer os.Remove(temp)
		// Since Go 1.23, EvalSymlinks cannot walk through a junction by
		// default. Only the fallback needs the older resolution behavior.
		env = append(env, "GODEBUG="+os.Getenv("GODEBUG")+",winsymlink=0")
	}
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
