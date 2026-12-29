package nodeagent

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"golang.org/x/sys/windows"
)

func TestWindowsMachineCapacity(t *testing.T) {
	m := hostMachine()
	if m.Cores <= 0 || m.MemoryTotal == 0 || m.MemoryAvailable == 0 || m.MemoryAvailable > m.MemoryTotal {
		t.Fatalf("invalid machine capacity: %+v", m)
	}
}

func TestWindowsReapChecksProcessIdentity(t *testing.T) {
	if os.Getenv("TEUET_TEST_ORPHAN") == "1" {
		time.Sleep(time.Minute)
		return
	}
	start := func() *exec.Cmd {
		t.Helper()
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(exe, "-test.run=^TestWindowsReapChecksProcessIdentity$")
		cmd.Env = append(os.Environ(), "TEUET_TEST_ORPHAN=1")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		return cmd
	}
	owner, orphan, live := start(), start(), start()
	pid := orphan.Process.Pid
	birth, ok := processStartTime(pid)
	if !ok {
		t.Fatal("cannot read test process birth")
	}
	ownerBirth, ok := processStartTime(owner.Process.Pid)
	if !ok {
		t.Fatal("cannot read owner process birth")
	}
	reg := newProcessRegistry(t.TempDir())
	row := registryRow{RunID: "orphan", PID: pid, PGID: pid, StartTime: birth, NodePID: owner.Process.Pid, NodeStartTime: ownerBirth}
	if err := reg.record(row); err != nil {
		t.Fatal(err)
	}
	if err := reapOrphans(reg); err != nil || !processAlive(pid) {
		t.Fatalf("live owner's adapter was reaped: %v", err)
	}
	if err := owner.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = owner.Wait()
	livePID := live.Process.Pid
	liveBirth, ok := processStartTime(livePID)
	if !ok {
		t.Fatal("cannot read unrelated process birth")
	}
	row.RunID, row.PID, row.PGID, row.StartTime = "reused", livePID, livePID, liveBirth+1
	if err := reg.record(row); err != nil {
		t.Fatal(err)
	}
	if err := reapOrphans(reg); err != nil || processAlive(pid) || !processAlive(livePID) {
		t.Fatalf("reap did not isolate orphan: %v", err)
	}
}

func TestWindowsRunDirACL(t *testing.T) {
	testRunForACL := domain.Run{ID: "run-acl", Role: domain.RunWorker}
	dir, err := makeRunDir(testRunForACL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { removeEndedRunDir(dir, testRunForACL.ID) })
	for _, path := range []string{dir, filepath.Join(dir, runOwnerName), filepath.Join(dir, runTempName)} {
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		err = cas.CheckPrivateACL(f)
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestWindowsSweepRetriesDirectoryAfterSharingViolation(t *testing.T) {
	run := domain.Run{ID: "locked-run", Role: domain.RunWorker}
	dir, err := makeRunDir(run)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = removeTree(dir) })
	path := filepath.Join(dir, runTempName, "in-use")
	if err := os.WriteFile(path, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if handle != 0 {
			_ = windows.CloseHandle(handle)
		}
	}()
	a := &agent{activeRuns: newActiveRunRegistry(t.TempDir())}
	row := ActiveRun{RunID: run.ID, TempDir: dir, NodePID: os.Getpid()}
	if err := a.activeRuns.record(row); err != nil {
		t.Fatal(err)
	}
	a.cleanEndedRun(row)
	rows, err := a.activeRuns.load()
	if err != nil || len(rows) != 1 || !rows[0].Ended || activeRunAlive(rows[0]) {
		t.Fatalf("pending cleanup = %+v, %v", rows, err)
	}
	if err := windows.CloseHandle(handle); err != nil {
		t.Fatal(err)
	}
	handle = 0
	a.sweepEndedRuns()
	rows, err = a.activeRuns.load()
	if err != nil || len(rows) != 0 {
		t.Fatalf("cleanup still pending = %+v, %v", rows, err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("run directory still present: %v", err)
	}
}
