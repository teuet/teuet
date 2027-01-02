package nodeagent

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

func TestIdleRuntimeCPUDoesNotHideSilence(t *testing.T) {
	// Give the runtime leader a burst of CPU after its last event, with no child command.
	ctx, cancel := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", "read go && while :; do :; done")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	pid := cmd.Process.Pid
	// Wait on the real clock while the run's clock stands still.
	progress := make(chan struct{})
	sampled := make(chan error, 1)
	go func() {
		select {
		case <-ctx.Done():
			return
		case <-progress:
		}
		if _, err := input.Write([]byte("go\n")); err != nil {
			sampled <- err
			return
		}
		err := testcmd.WaitFor(ctx, func() bool {
			fields := processStat(pid)
			if len(fields) < 13 {
				return false
			}
			user, _ := strconv.Atoi(fields[11])
			system, _ := strconv.Atoi(fields[12])
			return user+system >= 5
		})
		if err == nil {
			err = cmd.Process.Signal(syscall.SIGSTOP)
		}
		sampled <- err
	}()
	synctest.Test(t, func(t *testing.T) {
		shortenSilentLimit(t)
		var start time.Time
		rt := &fakeRuntime{pgid: pid, startHandler: func(ctx context.Context, _ plugin.StartRequest, emit func(plugin.Event) error) error {
			start = time.Now()
			if err := emit(plugin.Event{Progress: "turn.started"}); err != nil {
				return err
			}
			close(progress)
			if err := <-sampled; err != nil {
				t.Error(err)
			}
			<-ctx.Done()
			if elapsed := time.Since(start); elapsed != runSilentLimit {
				t.Errorf("runtime cancelled after %v, want %v", elapsed, runSilentLimit)
			}
			return ctx.Err()
		}}
		wall := 2 * runSilentLimit
		client, _, done := wallRunWithRuntime(t, &wall, rt)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if len(client.receipts) != 1 || !strings.HasPrefix(client.receipts[0].ErrorMessage, domain.RunSilentPrefix) {
			t.Fatalf("receipts = %+v, want a run_silent failure", client.receipts)
		}
		var reported bool
		for _, hb := range client.heartbeats {
			for _, lease := range hb.Leases {
				reported = true
				if !lease.LastEventAt.Equal(start) {
					t.Fatalf("last event advanced by %v without a stream event", lease.LastEventAt.Sub(start))
				}
			}
		}
		if !reported {
			t.Fatal("no lease heartbeat before silence")
		}
	})
}
