//go:build unix

package plugin

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestHostKillOnContextCancel(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	// Raw shell plugin that prints valid handshake and spawns a child sleep while ignoring stdin.
	script := fmt.Sprintf(`#!/bin/sh
echo '{"kind":"runtime","contract_version":"1.0","capabilities":["stubborn"]}'
sleep 30 &
echo $! > %q
wait
`, pidFile)
	bin := writeExecutable(t, dir, "stubborn.sh", script)

	h := &host{cancelGrace: 100 * time.Millisecond}
	rt, err := h.StartRuntime(context.Background(), bin)
	if err != nil {
		t.Fatalf("StartRuntime failed: %v", err)
	}
	defer rt.Close()

	// Wait briefly for child.pid to appear.
	var childPID int
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(pidFile); err == nil {
			if _, scanErr := fmt.Sscanf(strings.TrimSpace(string(data)), "%d", &childPID); scanErr == nil && childPID > 0 {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if childPID == 0 {
		t.Fatalf("child sleep pid was not recorded")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	err = rt.Start(ctx, StartRequest{RunID: "r-cancel", Prompt: "hello"}, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Start error = %v, want DeadlineExceeded", err)
	}
	if !rt.(interface{ Closed() bool }).Closed() {
		t.Fatal("a killed adapter does not say that it is closed")
	}

	// Verify the descendant sleep process in the plugin's process group is dead.
	checkDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(checkDeadline) {
		if err := syscall.Kill(childPID, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("descendant process %d survived context cancellation", childPID)
}
