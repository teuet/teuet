package testcmd

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

// Build builds a test command, or uses the binary staged in testdata
// for a standalone test executable running without a checkout or Go toolchain.
func Build(dir, name, pkg string) (string, error) {
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	fixture, err := filepath.Abs(filepath.Join("testdata", "bin", name))
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(fixture); err == nil {
		return fixture, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	path := filepath.Join(dir, name)
	if out, err := exec.Command("go", "build", "-o", path, pkg).CombinedOutput(); err != nil {
		return "", fmt.Errorf("build %s: %w: %s", name, err, out)
	}
	return path, nil
}
