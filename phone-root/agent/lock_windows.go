//go:build windows

package main

import (
	"os"
	"syscall"
	"unsafe"
)

// 单实例真锁（Windows）：LockFileEx 独占锁，句柄持有到进程退出。
// 进程崩溃/被强杀时系统自动释放，不存在残留锁文件误判或接管竞态。

const (
	lockfileFailImmediately = 0x00000001
	lockfileExclusiveLock   = 0x00000002
	errorLockViolation      = 33
)

type overlapped struct {
	Internal     uintptr
	InternalHigh uintptr
	Offset       uint32
	OffsetHigh   uint32
	HEvent       uintptr
}

var (
	procLockFileEx   = kernel32DLL.NewProc("LockFileEx")
	procUnlockFileEx = kernel32DLL.NewProc("UnlockFileEx")
)

// tryLockFile 非阻塞尝试独占锁；已被占用返回 (false, nil)。
func tryLockFile(f *os.File) (bool, error) {
	var ov overlapped
	r, _, callErr := procLockFileEx.Call(f.Fd(),
		lockfileExclusiveLock|lockfileFailImmediately, 0, 1, 0,
		uintptr(unsafe.Pointer(&ov)))
	if r != 0 {
		return true, nil
	}
	if errno, ok := callErr.(syscall.Errno); ok && uintptr(errno) == errorLockViolation {
		return false, nil
	}
	return false, callErr
}

func unlockFile(f *os.File) {
	var ov overlapped
	procUnlockFileEx.Call(f.Fd(), 0, 1, 0, uintptr(unsafe.Pointer(&ov)))
}
