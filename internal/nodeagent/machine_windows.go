package nodeagent

import (
	"fmt"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

var memoryStatus = windows.NewLazySystemDLL("kernel32.dll").NewProc("GlobalMemoryStatusEx")

func hostMachine() Machine {
	m := Machine{Cores: runtime.NumCPU()}
	var status struct {
		Length, Load                                                                                  uint32
		Total, Available, TotalPage, AvailablePage, TotalVirtual, AvailableVirtual, AvailableExtended uint64
	}
	status.Length = uint32(unsafe.Sizeof(status))
	if ok, _, err := memoryStatus.Call(uintptr(unsafe.Pointer(&status))); ok != 0 {
		m.MemoryTotal, m.MemoryAvailable = status.Total, status.Available
	} else {
		m.MemoryUnavailable = fmt.Sprintf("GlobalMemoryStatusEx: %v", err)
	}
	return m
}
