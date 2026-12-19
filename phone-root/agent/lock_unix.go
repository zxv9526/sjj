//go:build !windows

package main

import (
	"errors"
	"os"
	"syscall"
)

// 单实例真锁（Unix）：flock 独占锁，文件描述符持有到进程退出。
// 进程崩溃/被强杀时内核自动释放，不存在残留锁文件误判或接管竞态。

// tryLockFile 非阻塞尝试独占锁；已被占用返回 (false, nil)。
func tryLockFile(f *os.File) (bool, error) {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return false, nil
	}
	return false, err
}

func unlockFile(f *os.File) {
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}
