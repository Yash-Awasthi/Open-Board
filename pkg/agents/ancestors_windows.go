//go:build windows

package agents

import (
	"syscall"
	"unsafe"
)

func parents() func(int) int {
	parent := map[int]int{}
	if snap, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0); err == nil {
		defer syscall.CloseHandle(snap)
		var e syscall.ProcessEntry32
		e.Size = uint32(unsafe.Sizeof(e))
		for err = syscall.Process32First(snap, &e); err == nil; err = syscall.Process32Next(snap, &e) {
			parent[int(e.ProcessID)] = int(e.ParentProcessID)
		}
	}
	return func(pid int) int { return parent[pid] }
}
