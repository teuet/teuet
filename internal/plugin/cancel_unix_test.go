//go:build unix

package plugin

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/testutil/testcmd"
)

func TestHostKillOnContextCancel(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	// Raw shell plugin that prints valid handshake and spawns a child sleep while ignoring stdin.
	script := fmt.Sprintf(`#!/bin/sh
echo '{"kind":"runtime","contract_version":"1.0","capabilities":["stubborn"]}'
IFS= read -r request || exit 1
sleep 60 &
echo $! > %q
echo '{"type":"event","event":{"progress":"ready"}}'
wait
`, pidFile)
	bin := writeExecutable(t, dir, "stubborn.sh", script)

	h := &host{cancelGrace: 100 * time.Millisecond}
	watchdog, stop := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
	defer stop()
	rt, err := h.StartRuntime(watchdog, bin)
	if err != nil {
		t.Fatalf("StartRuntime failed: %v", err)
	}
	defer rt.Close()

	ctx, cancel := context.WithCancel(watchdog)
	defer cancel()
	err = rt.Start(ctx, StartRequest{RunID: "r-cancel", Prompt: "hello"}, func(ev Event) error {
		if ev.Progress == "ready" {
			cancel()
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Start error after child readiness = %v, want Canceled", err)
	}
	raw, err := os.ReadFile(pidFile)
	childPID, parseErr := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || parseErr != nil || childPID <= 0 {
		t.Fatalf("read descendant PID: %q, %v, %v", raw, err, parseErr)
	}
	if !rt.(interface{ Closed() bool }).Closed() {
		t.Fatal("a killed adapter does not say that it is closed")
	}

	// Verify the descendant sleep process in the plugin's process group is dead.
	checkDeadline := time.Now().Add(testcmd.WaitTimeout)
	for time.Now().Before(checkDeadline) {
		if err := syscall.Kill(childPID, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("descendant process %d survived context cancellation", childPID)
}
