//go:build !linux

package nodeagent

func readProcessCPU(int) processCPU { return processCPU{} }
