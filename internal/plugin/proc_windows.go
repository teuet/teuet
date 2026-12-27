package plugin

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Windows 10 introduced this attribute. Unlike assigning a suspended child,
// it also covers the creator dying in the middle of CreateProcess.
const procThreadAttributeJobList = 0x0002000d

type processGroup struct {
	process *os.Process
	input   *os.File
	copies  []<-chan error
	mu      sync.Mutex
	job     windows.Handle
}

func startDetachedProcess(cmd *exec.Cmd) (*processGroup, error) {
	if cmd.Err != nil {
		return nil, cmd.Err
	}
	var stdio commandStdio
	defer stdio.closeChild()
	defer stdio.closeAfterStart()
	started := false
	defer func() {
		if !started {
			for _, file := range stdio.pipes {
				_ = file.Close()
			}
		}
	}()

	handles, err := stdio.prepare(cmd)
	if err != nil {
		return nil, err
	}
	group, err := createJobProcess(cmd, handles)
	if err != nil {
		return nil, fmt.Errorf("start %s in Windows Job Object: %w", cmd.Path, err)
	}
	started = true
	group.input = stdio.input
	for _, copy := range stdio.copies {
		done := make(chan error, 1)
		go func() { done <- copy() }()
		group.copies = append(group.copies, done)
	}
	return group, nil
}

func createJobProcess(cmd *exec.Cmd, handles [3]windows.Handle) (*processGroup, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, err
	}
	started := false
	defer func() {
		if !started {
			_ = windows.CloseHandle(job)
		}
	}()
	limits := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		return nil, err
	}
	attrs, err := windows.NewProcThreadAttributeList(2)
	if err != nil {
		return nil, err
	}
	defer attrs.Delete()
	if err := attrs.Update(procThreadAttributeJobList, unsafe.Pointer(&job), unsafe.Sizeof(job)); err != nil {
		return nil, err
	}
	if err := attrs.Update(windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST, unsafe.Pointer(&handles), unsafe.Sizeof(handles)); err != nil {
		return nil, err
	}

	path, err := windows.UTF16PtrFromString(cmd.Path)
	if err != nil {
		return nil, err
	}
	args, err := windows.UTF16PtrFromString(windowsCommandLine(cmd))
	if err != nil {
		return nil, err
	}
	var dir *uint16
	if cmd.Dir != "" {
		dir, err = windows.UTF16PtrFromString(cmd.Dir)
		if err != nil {
			return nil, err
		}
	}
	env, err := commandEnvironment(cmd.Env)
	if err != nil {
		return nil, err
	}
	info := windows.StartupInfoEx{
		StartupInfo: windows.StartupInfo{
			Flags:    windows.STARTF_USESTDHANDLES,
			StdInput: handles[0], StdOutput: handles[1], StdErr: handles[2],
		},
		ProcThreadAttributeList: attrs.List(),
	}
	info.Cb = uint32(unsafe.Sizeof(info))
	var child windows.ProcessInformation
	flags := uint32(windows.EXTENDED_STARTUPINFO_PRESENT | windows.CREATE_UNICODE_ENVIRONMENT |
		windows.CREATE_NEW_PROCESS_GROUP | windows.BELOW_NORMAL_PRIORITY_CLASS)
	if err := windows.CreateProcess(path, args, nil, nil, true, flags, &env[0], dir, &info.StartupInfo, &child); err != nil {
		return nil, err
	}
	_ = windows.CloseHandle(child.Thread)
	defer windows.CloseHandle(child.Process)
	proc, err := os.FindProcess(int(child.ProcessId))
	if err != nil {
		return nil, err
	}
	started = true
	return &processGroup{process: proc, job: job}, nil
}

func (g *processGroup) pid() int { return g.process.Pid }

func (g *processGroup) terminate() bool { return g.requestStop(g.input) }

func (g *processGroup) requestStop(stdin *os.File) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.job == 0 {
		return false
	}
	// An interactive node shares its console with the command. In a service
	// the input pipe still delivers EOF and the job enforces the grace period.
	if stdin == nil || stdin.Close() != nil {
		_ = windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, uint32(g.pid()))
	}
	return true
}

func (g *processGroup) kill() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.job != 0 {
		_ = windows.CloseHandle(g.job)
		g.job = 0
	}
}

func (g *processGroup) abortExchange(stdin *os.File) {
	if g.requestStop(stdin) {
		time.Sleep(terminationGrace)
	}
	g.kill()
}

func (g *processGroup) wait(_ context.Context) (int, error) {
	state, err := g.process.Wait()
	// Descendants may still hold stdout or stderr open. Close the job before
	// waiting for any copies, even when the leader exited successfully.
	g.kill()
	for _, wait := range g.copies {
		if copyErr := <-wait; err == nil {
			err = copyErr
		}
	}
	if state == nil {
		return -1, err
	}
	if !state.Success() {
		err = &exec.ExitError{ProcessState: state}
	}
	return state.ExitCode(), err
}

func commandOutput(text string) string { return strings.ReplaceAll(text, "\r\n", "\n") }

func commandEnvironment(env []string) ([]uint16, error) {
	if env == nil {
		env = os.Environ()
	}
	extra := map[string]string{}
	if temp := envValue(env, "TMPDIR"); temp != "" {
		extra["TEMP"], extra["TMP"] = temp, temp
	}
	if envValue(env, "SystemRoot") == "" {
		extra["SystemRoot"] = os.Getenv("SystemRoot")
	}
	env = mergeEnv(env, extra)
	block := make([]uint16, 0)
	for _, entry := range env {
		encoded, err := windows.UTF16FromString(entry)
		if err != nil {
			return nil, err
		}
		block = append(block, encoded...)
	}
	return append(block, 0), nil
}
