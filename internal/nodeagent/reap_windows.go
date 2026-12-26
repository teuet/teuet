package nodeagent

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"github.com/teuet/teuet/internal/cas"
	"golang.org/x/sys/windows"
)

func shortRunDir(dir string) string { return dir }

func processAlive(pid int) bool {
	_, ok := processStartTime(pid)
	return ok
}

func processStartTime(pid int) (uint64, bool) {
	if pid <= 0 {
		return 0, false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return 0, false
	}
	defer windows.CloseHandle(h)
	return liveProcessBirth(h)
}

func liveProcessBirth(h windows.Handle) (uint64, bool) {
	if status, err := windows.WaitForSingleObject(h, 0); err != nil || status != uint32(windows.WAIT_TIMEOUT) {
		return 0, false
	}
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &created, &exited, &kernel, &user); err != nil {
		return 0, false
	}
	return uint64(created.HighDateTime)<<32 | uint64(created.LowDateTime), true
}

func processGroupAlive(pid int) bool { return processAlive(pid) }

func terminateRecorded(row registryRow) {
	if row.StartTime == 0 || row.PID <= 0 {
		return
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_TERMINATE|windows.SYNCHRONIZE, false, uint32(row.PID))
	if err != nil {
		return
	}
	defer windows.CloseHandle(h)
	// Keep the verified handle through termination so PID reuse cannot redirect it.
	if birth, ok := liveProcessBirth(h); ok && birth == row.StartTime {
		if windows.TerminateProcess(h, 1) == nil {
			_, _ = windows.WaitForSingleObject(h, 1000)
		}
	}
}

func lockFile(path string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := cas.RestrictAccess(path); err != nil {
		f.Close()
		return nil, err
	}
	h := windows.Handle(f.Fd())
	lock := &windows.Overlapped{}
	if err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, lock); err != nil {
		f.Close()
		return nil, err
	}
	return func() {
		_ = windows.UnlockFileEx(h, 0, 1, 0, lock)
		_ = f.Close()
	}, nil
}

func rootProcesses(roots []string) ([]RootProcess, error) {
	if len(roots) == 0 {
		return nil, nil
	}
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(snapshot)
	var found []RootProcess
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		if entry.ProcessID == uint32(os.Getpid()) {
			continue
		}
		path := processImage(entry.ProcessID)
		if path == "" {
			continue
		}
		for _, root := range roots {
			if root == "" {
				continue
			}
			if abs, err := filepath.Abs(root); err == nil && pathWithinDir(path, abs) {
				found = append(found, RootProcess{PID: int(entry.ProcessID), Path: filepath.ToSlash(path)})
				break
			}
		}
	}
	if err == windows.ERROR_NO_MORE_FILES {
		err = nil
	}
	return found, err
}

func processImage(pid uint32) string {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return ""
	}
	defer windows.CloseHandle(h)
	var buf [32768]uint16
	n := uint32(len(buf))
	if windows.QueryFullProcessImageName(h, 0, &buf[0], &n) != nil {
		return ""
	}
	return windows.UTF16ToString(buf[:n])
}

// Keep the ownership record until the contents are gone so a later sweep can retry.
func removeRunDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !strings.EqualFold(entry.Name(), runOwnerName) {
			if err := removeTree(filepath.Join(dir, entry.Name())); err != nil {
				return err
			}
		}
	}
	owner := filepath.Join(dir, runOwnerName)
	record, err := os.ReadFile(owner)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := cas.RetrySharing(func() error { return os.Remove(owner) }); err != nil {
		return err
	}
	if err := cas.RetrySharing(func() error { return os.Remove(dir) }); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return errors.Join(err, os.WriteFile(owner, record, 0o600))
	}
	return nil
}
