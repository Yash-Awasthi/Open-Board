package station

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var globalMemoryStatusEx = windows.NewLazySystemDLL("kernel32.dll").NewProc("GlobalMemoryStatusEx")

func freeMemory() (percent int, ok bool) {
	// MEMORYSTATUSEX; the seven sizes after load are not needed.
	var status struct {
		length, load uint32
		_            [7]uint64
	}
	status.length = uint32(unsafe.Sizeof(status))
	r, _, _ := globalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&status)))
	return 100 - int(status.load), r != 0
}
