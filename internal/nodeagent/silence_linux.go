package nodeagent

import (
	"os"
	"strconv"
)

func readProcessCPU(pgid int) processCPU {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return processCPU{}
	}

	type process struct {
		identity    processIdentity
		own, waited int64
	}
	children := make(map[int][]process)
	var group []process
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		fields := processStat(pid)
		if len(fields) <= 19 {
			continue
		}
		// /proc/<pid>/stat fields after pid and comm: state, ppid, pgrp,
		// then utime, stime, cutime, cstime at indexes 11 through 14.
		parent, _ := strconv.Atoi(fields[1])
		groupID, _ := strconv.Atoi(fields[2])
		user, _ := strconv.ParseInt(fields[11], 10, 64)
		system, _ := strconv.ParseInt(fields[12], 10, 64)
		childUser, _ := strconv.ParseInt(fields[13], 10, 64)
		childSystem, _ := strconv.ParseInt(fields[14], 10, 64)
		start, _ := strconv.ParseUint(fields[19], 10, 64)
		p := process{processIdentity{pid, start}, user + system, childUser + childSystem}
		children[parent] = append(children[parent], p)
		if groupID == pgid {
			group = append(group, p)
		}
	}
	if len(group) == 0 {
		return processCPU{}
	}
	sample := processCPU{processes: make(map[processIdentity]int64)}
	// Include both group members and descendants that started their own group.
	for len(group) > 0 {
		p := group[len(group)-1]
		group = group[:len(group)-1]
		if _, seen := sample.processes[p.identity]; seen {
			continue
		}
		sample.processes[p.identity] = p.own
		sample.total += p.own + p.waited
		group = append(group, children[p.identity.pid]...)
	}
	return sample
}
