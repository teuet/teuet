//go:build !windows

package nodeagent

import (
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
)

func previousUpgradeBinary(bin string) string { return bin + ".prev" }

func seedPreviousUpgrade(t *testing.T, bin string) {
	t.Helper()
	if err := os.WriteFile(previousUpgradeBinary(bin), []byte("previous"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// A concurrent fork can still hold the candidate open for writing until it execs.
func TestDoctorWaitsForInheritedWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "candidate")
	writer, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o700)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if _, err := writer.WriteString("#!/bin/sh\nexit 0\n"); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		done := make(chan error, 1)
		go func() { done <- defaultDoctor(t.Context(), path, nil) }()
		synctest.Wait()
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}
