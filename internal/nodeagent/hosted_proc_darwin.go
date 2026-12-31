//go:build darwin

package nodeagent

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
)

func inspectProcessTree(ctx context.Context, rootPID int) *hostedProcesses {
	if rootPID <= 0 {
		return nil
	}
	table := darwinPS(ctx)
	pids := psProcessTree(table, rootPID)
	if len(pids) == 0 {
		return nil
	}
	return hostedProcessesFromPS(table, pids, func() []string {
		return darwinOpenFiles(ctx, pids)
	})
}

func inspectPIDs(ctx context.Context, pids []int) *hostedProcesses {
	if len(pids) == 0 {
		return nil
	}
	table := darwinPS(ctx)
	return hostedProcessesFromPS(table, pids, func() []string {
		return darwinOpenFiles(ctx, pids)
	})
}

func processStartToken(ctx context.Context, pid int) (string, bool) {
	if pid <= 0 {
		return "", false
	}
	cmdCtx, cancel := context.WithTimeout(ctx, hostedProcTimeout)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, lookupSystemTool("ps", "/bin/ps"), "-p", strconv.Itoa(pid), "-o", "pid=,ppid=,stat=,lstart=,command=")
	cmd.Env = append(cmd.Environ(), "LC_ALL=C", "TZ=UTC")
	out, err := cmd.Output()
	if err != nil {
		return "", false
	}
	p, ok := parsePSProcessTable(string(out))[pid]
	if !ok || p.start == "" {
		return "", false
	}
	return p.start, true
}

func darwinPS(ctx context.Context) map[int]psProcess {
	cmdCtx, cancel := context.WithTimeout(ctx, hostedProcTimeout)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, lookupSystemTool("ps", "/bin/ps"), "-axww", "-o", "pid=,ppid=,stat=,lstart=,command=")
	cmd.Env = append(cmd.Environ(), "LC_ALL=C", "TZ=UTC")
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	return parsePSProcessTable(string(out))
}

func darwinOpenFiles(ctx context.Context, pids []int) []string {
	if len(pids) == 0 {
		return nil
	}
	pidSet := make(map[int]bool, len(pids))
	pidList := make([]string, 0, len(pids))
	for _, pid := range pids {
		if pid > 0 && !pidSet[pid] {
			pidSet[pid] = true
			pidList = append(pidList, strconv.Itoa(pid))
		}
	}
	if len(pidList) == 0 {
		return nil
	}
	cmdCtx, cancel := context.WithTimeout(ctx, hostedProcTimeout)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, lookupSystemTool("lsof", "/usr/sbin/lsof"),
		"-nP", "-p", strings.Join(pidList, ","), "-F", "fn")
	out, err := cmd.Output()
	if cmdCtx.Err() != nil {
		return nil
	}
	if err != nil && len(out) == 0 {
		return nil
	}
	return parseLsofOpenFiles(string(out), pidSet)
}
