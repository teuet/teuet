package nodeagent

import (
	"bufio"
	"context"
	"fmt"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

func TestWorkerSilenceChecksChildCPU(t *testing.T) {
	old := runSilentLimit
	runSilentLimit = 600 * time.Millisecond
	t.Cleanup(func() { runSilentLimit = old })

	for _, tc := range []struct {
		name, script string
		busy         bool
	}{
		{name: "busy", script: "while :; do :; done", busy: true},
		{name: "sleeping", script: "exec sleep 30"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
			defer cancel()
			cmd := exec.CommandContext(ctx, "sh", "-c", `exec 3<&0
sh -c 'printf "ready\n"; IFS= read -r go || exit; exec sh -c "$1"' sh "$1" <&3 &
wait`, "sh", tc.script)
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
			input, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			output, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
				_ = cmd.Wait()
			}()
			if line, err := bufio.NewReader(output).ReadString('\n'); err != nil || line != "ready\n" {
				t.Fatalf("child readiness = %q, %v", line, err)
			}

			// Keep the Go clock still until the ready child has accumulated real CPU ticks.
			progress := make(chan struct{})
			sampled := make(chan error, 1)
			samplingDone := make(chan struct{})
			go func() {
				defer close(samplingDone)
				select {
				case <-ctx.Done():
					sampled <- ctx.Err()
					return
				case <-progress:
				}
				pgid := cmd.Process.Pid
				before := readProcessCPU(pgid)
				if _, err := fmt.Fprintln(input, "go"); err != nil {
					sampled <- err
					return
				}
				if !tc.busy {
					sampled <- nil
					return
				}
				sampled <- testcmd.WaitFor(ctx, func() bool {
					return readProcessCPU(pgid).workedSince(before)
				})
			}()
			defer func() { cancel(); <-samplingDone }()
			synctest.Test(t, func(t *testing.T) {
				var progressAt time.Time
				rt := &fakeRuntime{pgid: cmd.Process.Pid, startHandler: func(ctx context.Context, _ plugin.StartRequest, emit func(plugin.Event) error) error {
					if err := emit(plugin.Event{Progress: "running command"}); err != nil {
						return err
					}
					progressAt = time.Now()
					close(progress)
					if err := <-sampled; err != nil {
						t.Error(err)
					}
					<-ctx.Done()
					return ctx.Err()
				}}
				// Let the wall timer expire between the first silence check and the deadline extended by CPU work.
				wall := runSilentLimit + runSilentLimit/2
				client, _, done := wallRunWithRuntime(t, &wall, rt)
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				if !tc.busy {
					if len(client.receipts) != 1 || !strings.HasPrefix(client.receipts[0].ErrorMessage, domain.RunSilentPrefix) {
						t.Fatalf("receipts = %+v, want a run_silent failure", client.receipts)
					}
					return
				}
				requireWallFailure(t, client)
				for _, heartbeat := range client.heartbeats {
					for _, lease := range heartbeat.Leases {
						if lease.LastEventAt.After(progressAt) {
							at := progressAt.Add(audit.RunSilentAfter)
							run := domain.Run{QueuedAt: progressAt, LastEventAt: &lease.LastEventAt, LeaseEpoch: lease.LeaseEpoch, LeaseExpiresAt: new(at.Add(time.Minute))}
							if audit.Silent(run, nil, at) {
								t.Fatal("ledger treats the CPU update as silent")
							}
							return
						}
					}
				}
				t.Fatal("heartbeat never reported activity after the only runtime event")
			})
		})
	}
}

func TestProcessCPUDelta(t *testing.T) {
	parent := processIdentity{pid: 100, startTime: 10}
	child := processIdentity{pid: 101, startTime: 11}
	before := processCPU{processes: map[processIdentity]int64{parent: 4, child: 100}, total: 104}
	for _, tc := range []struct {
		name string
		now  processCPU
		busy bool
	}{
		{"departed child cannot cancel work", processCPU{map[processIdentity]int64{parent: 24}, 24}, true},
		{"reaped child is not counted twice", processCPU{map[processIdentity]int64{parent: 4}, 104}, false},
		{"short-lived reaped child counts", processCPU{map[processIdentity]int64{parent: 4}, 114}, true},
		{"idle overhead", processCPU{map[processIdentity]int64{parent: 5, child: 101}, 106}, false},
		{"reused PID", processCPU{map[processIdentity]int64{parent: 4, {pid: child.pid, startTime: 12}: 6}, 10}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.now.workedSince(before); got != tc.busy {
				t.Fatalf("workedSince = %t, want %t", got, tc.busy)
			}
		})
	}
}
