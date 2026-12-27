package nodeagent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

func writePressure(t *testing.T, path, stall string, avg10, avg60 float64) {
	t.Helper()
	data := fmt.Sprintf("%s avg10=%.2f avg60=%.2f avg300=1.00 total=1000000\n", stall, avg10, avg60)
	if stall == "full" {
		data = "some avg10=80.00 avg60=70.00 avg300=60.00 total=50000000\n" + data
	} else {
		data += "full avg10=0.00 avg60=0.00 avg300=0.00 total=0\n"
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestMemoryPressureAdmission(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memory")
	client := &countingPullClient{fakeKernelClient: &fakeKernelClient{}}
	a := New(Config{Machine: func() Machine {
		m := Machine{Cores: 8, MemoryTotal: 128 * MemoryPerRun, MemoryAvailable: 13 * MemoryPerRun}
		m.memoryFull60, m.MemoryPressureUnavailable = readPressure(path, "full")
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
				writePressure(t, path, "full", step.avg10, step.avg60)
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
			m.memoryFull60, m.MemoryPressureUnavailable = readPressure(path, "full")
			return m
		}}, nil, nil, nil, nil, verifier, fixedClock{baseTime}).(*agent)
		writePressure(t, path, "full", 20, 15)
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
		writePressure(t, path, "full", 2, 8)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if len(verifier.reqs) != 1 {
			t.Fatalf("verifier started %d checks, want 1 after recovery", len(verifier.reqs))
		}
	})
}

func TestCPUPressureAdmission(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cpu")
	client := &fakeKernelClient{}
	a := New(Config{Machine: func() Machine {
		m := Machine{Cores: 22}
		m.cpuSome60, m.CPUPressureUnavailable = readPressure(path, "some")
		return m
	}}, client, nil, nil, nil, nil, fixedClock{baseTime}).(*agent)
	defer a.countRun(domain.Run{ID: "worker", Role: domain.RunWorker})()

	for _, step := range []struct {
		name         string
		avg10, avg60 float64
		wantWorkers  bool
		verifiers    int
	}{
		{name: "missing", wantWorkers: true, verifiers: 2},
		{name: "ordinary busy", avg10: 20, avg60: 20, wantWorkers: true, verifiers: 2},
		{name: "short spike", avg10: 90, avg60: 20, wantWorkers: true, verifiers: 2},
		{name: "saturated", avg10: 64, avg60: 58, verifiers: 1},
		{name: "still high after brief dip", avg10: 9, avg60: 41, verifiers: 1},
		{name: "falls to bound", avg10: 10, avg60: 40, wantWorkers: true, verifiers: 2},
	} {
		t.Run(step.name, func(t *testing.T) {
			if step.name != "missing" {
				writePressure(t, path, "some", step.avg10, step.avg60)
			}
			client.pulls = []kernel.PullLeaseResult{
				{Leased: true, Run: &domain.Run{ID: "queued-worker", Role: domain.RunWorker}},
				{Leased: true, Run: &domain.Run{ID: "queued-merge", Role: domain.RunMerge}},
			}
			capacity, pull, done, err := a.claimRun(t.Context(), t.Context(), "", nil)
			if err != nil {
				t.Fatal(err)
			}
			if done == nil {
				t.Fatal("no lease for eligible work")
			}
			done()
			wantRole := domain.RunMerge
			if step.wantWorkers {
				wantRole = domain.RunWorker
			}
			if pull.Run.Role != wantRole {
				t.Errorf("claimed %s, want %s", pull.Run.Role, wantRole)
			}
			if err := a.sendHeartbeat(t.Context()); err != nil {
				t.Fatal(err)
			}
			room := client.lastHeartbeat().Capacity
			if capacity.Allowed != step.wantWorkers || (room.More > 0) != step.wantWorkers ||
				strings.Contains(room.Reason, "CPU pressure") == step.wantWorkers || room.Active != 1 {
				t.Errorf("worker capacity = %+v, heartbeat = %+v", capacity, room)
			}
			for _, role := range []domain.RunRole{domain.RunReviewer, domain.RunCoordinator, domain.RunAuditor} {
				if room.ModelRoom(role) == 0 {
					t.Errorf("pressure held %s", role)
				}
			}
			if room.Verifiers != step.verifiers {
				t.Errorf("verifier room = %d, want %d", room.Verifiers, step.verifiers)
			}
			finish := a.countRun(domain.Run{ID: "verifier", Role: domain.RunVerifier})
			defer finish()
			if _, room := a.capacity(); room.Verifiers != step.verifiers-1 {
				t.Errorf("verifier room with one active = %d, want %d", room.Verifiers, step.verifiers-1)
			}
		})
	}
}

func TestLocalChecksDuringCPUPressure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cpu")
	writePressure(t, path, "some", 66, 58)
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		started := make(chan domain.ID, 3)
		verifier := verifyFunc(func(_ context.Context, req plugin.VerifyRequest) (plugin.VerifyResult, error) {
			started <- req.Check.ID
			if req.Check.ID == "first" {
				<-release
			}
			return plugin.VerifyResult{}, nil
		})
		a := New(Config{Machine: func() Machine {
			var m Machine
			m.cpuSome60, m.CPUPressureUnavailable = readPressure(path, "some")
			return m
		}}, nil, nil, nil, nil, verifier, fixedClock{baseTime}).(*agent)

		done := make(chan error, 3)
		start := func(role domain.RunRole, id domain.ID) {
			go func() {
				_, err := a.verifyCheck(t.Context(), domain.Run{Role: role}, plugin.VerifyRequest{Check: domain.Check{ID: id}})
				done <- err
			}()
		}
		start(domain.RunVerifier, "first")
		synctest.Wait()
		if len(started) != 1 {
			t.Error("the first verifier check did not start under CPU pressure")
		}
		start(domain.RunVerifier, "second")
		start(domain.RunWorker, "shadow")
		synctest.Wait()
		if len(started) != 1 {
			t.Errorf("%d checks started under pressure with the first still running, want 1", len(started))
		}
		close(release)
		time.Sleep(2 * memorySampleInterval)
		synctest.Wait()
		if len(started) != 2 {
			t.Errorf("%d checks started under pressure after the first finished, want 2", len(started))
		}
		writePressure(t, path, "some", 12, 20)
		for range 3 {
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		}
		if got := [3]domain.ID{<-started, <-started, <-started}; got != [3]domain.ID{"first", "second", "shadow"} {
			t.Errorf("checks started in order %v", got)
		}
	})
}
