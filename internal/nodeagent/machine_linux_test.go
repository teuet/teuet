package nodeagent

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/plugin"
)

func writeMemoryPressure(t *testing.T, path string, avg10, avg60 float64) {
	t.Helper()
	data := fmt.Sprintf("some avg10=80.00 avg60=70.00 avg300=60.00 total=50000000\nfull avg10=%.2f avg60=%.2f avg300=1.00 total=1000000\n", avg10, avg60)
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestMemoryPressureAdmission(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memory")
	client := &countingPullClient{fakeKernelClient: &fakeKernelClient{}}
	a := New(Config{Machine: func() Machine {
		m := Machine{Cores: 8, MemoryTotal: 128 * MemoryPerRun, MemoryAvailable: 13 * MemoryPerRun}
		readMemoryPressure(path, &m)
		return m
	}}, client, nil, nil, nil, nil, fixedClock{baseTime}).(*agent)
	defer a.countRun(domain.Run{ID: "worker", Role: domain.RunWorker})()

	for _, step := range []struct {
		name         string
		avg10, avg60 float64
		wantMore     int
		wantPull     bool
	}{
		{name: "missing", wantPull: true},
		{name: "short spike", avg10: 38, avg60: 4, wantMore: 11, wantPull: true},
		{name: "rising", avg10: 15, avg60: 9, wantMore: 11, wantPull: true},
		{name: "crossed bound", avg10: 16, avg60: 11},
		{name: "stays high", avg10: 18, avg60: 15},
		{name: "falls to bound", avg10: 3, avg60: 10, wantMore: 11, wantPull: true},
	} {
		t.Run(step.name, func(t *testing.T) {
			if step.name != "missing" {
				writeMemoryPressure(t, path, step.avg10, step.avg60)
			}
			before := client.pulls.Load()
			capacity, _, _, err := a.claimRun(t.Context(), t.Context(), "", nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := a.sendHeartbeat(t.Context()); err != nil {
				t.Fatal(err)
			}
			room := client.heartbeats[len(client.heartbeats)-1].Capacity
			if !step.wantPull && (capacity.Allowed || capacity.Limit != LimitMemory ||
				room.ModelRoom(domain.RunReviewer) != 0 || room.Verifiers != 0 ||
				!strings.Contains(room.Reason, "memory pressure")) {
				t.Errorf("pressure left capacity available or unreported: %+v, %+v", capacity, room)
			}
			if room.More != step.wantMore || (client.pulls.Load() > before) != step.wantPull {
				t.Fatalf("capacity = %+v, lease pull = %v; want More=%d, lease pull=%v",
					room, client.pulls.Load() > before, step.wantMore, step.wantPull)
			}
			if step.wantPull && room.Verifiers == 0 {
				t.Fatal("no verifier capacity")
			}
		})
	}
}

func TestLocalCheckWaitsForMemoryPressure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memory")
	synctest.Test(t, func(t *testing.T) {
		verifier := &fakeVerifier{}
		a := New(Config{Machine: func() Machine {
			var m Machine
			readMemoryPressure(path, &m)
			return m
		}}, nil, nil, nil, nil, verifier, fixedClock{baseTime}).(*agent)
		writeMemoryPressure(t, path, 20, 15)
		done := make(chan error, 1)
		go func() {
			_, err := a.verifyCheck(t.Context(), domain.Run{ID: "verifier"}, plugin.VerifyRequest{})
			done <- err
		}()
		synctest.Wait()
		time.Sleep(2 * memorySampleInterval)
		synctest.Wait()
		if len(verifier.reqs) != 0 {
			t.Error("the verifier started a check during memory pressure")
		}
		writeMemoryPressure(t, path, 2, 8)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if len(verifier.reqs) != 1 {
			t.Fatalf("verifier started %d checks, want 1 after recovery", len(verifier.reqs))
		}
	})
}
