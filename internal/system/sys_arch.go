package system

import (
	"runtime"
	"syscall"
	"unsafe"
)

var archName string = runtime.GOARCH

// setAffinityErr restricts the calling thread to the CPUs in mask, a full
// 1024-bit cpu_set_t.
func setAffinityErr(mask *[16]uint64) error {
	_, _, errno := syscall.RawSyscall6(syscall.SYS_SCHED_SETAFFINITY, 0,
		uintptr(unsafe.Sizeof(*mask)), uintptr(unsafe.Pointer(mask)), 0, 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}
