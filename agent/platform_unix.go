//go:build !windows

package main

// Unix/Android 平台实现：exec 进程组杀树 + flock 单实例锁。
// 纯标准库 syscall，CGO_ENABLED=0 可交叉编译。

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"sync/atomic"
	"syscall"
)

// procTree 跟踪一次 exec 的整个进程树：子进程自成进程组（Setpgid），
// 超时/暂停时对整个进程组发 SIGKILL，孙进程（除非自己 setsid 逃逸）
// 一并杀掉，不再只杀直接子进程留下孤儿占端口/文件。
type procTree struct {
	cmd    *exec.Cmd
	pgid   atomic.Int64 // Cancel 可能与 Start 并发，必须原子
	killed atomic.Bool
}

func startCmdTree(cmd *exec.Cmd) (*procTree, error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	t := &procTree{cmd: cmd}
	// cmd.Cancel 可能在 Start 前后被 context 取消触发（见 handleExec），
	// 先把 Cancel 指向 t，killTree 对未启动状态安全。
	cmd.Cancel = func() error { return t.killTree() }
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	t.pgid.Store(int64(cmd.Process.Pid))
	if t.killed.Load() {
		// 启动期间已被取消：进程组刚建立，立即整组杀掉。
		_ = t.killTree()
	}
	return t, nil
}

func (t *procTree) killTree() error {
	t.killed.Store(true)
	if pgid := t.pgid.Load(); pgid > 0 {
		err := syscall.Kill(-int(pgid), syscall.SIGKILL)
		if err == nil || errors.Is(err, syscall.ESRCH) {
			return nil
		}
		// 进程组杀失败（如权限）时退回只杀直接子进程，聊胜于无。
		if t.cmd.Process != nil {
			return t.cmd.Process.Kill()
		}
		return err
	}
	if t.cmd.Process != nil {
		return t.cmd.Process.Kill()
	}
	return nil
}

// closeTree Unix 无需释放句柄；正常结束时不杀进程组，
// exec 里启动的常驻进程（守护进程）保持原有存活语义。
func (t *procTree) closeTree() {}

// tryLockFile 对已打开文件加非阻塞独占锁。
// 返回 (true,nil)=拿到锁；(false,nil)=已被其他实例持有；
// (false,err)=文件系统不支持锁等真实错误，调用方决定降级。
// 锁随进程退出/崩溃由内核自动释放，不存在残留锁文件误判。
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

// switchPrivilegeOK 双系统切换权限预检（Linux）：root 直接放行；
// 非 root 时 efibootmgr 必须存在且 efivars 目录对当前用户可写
// （部分发行版把 efivars 挂成组可写），否则设 BootNext 必失败，
// 应在消费客户确认之前就拦下。Android 不支持切换。
func switchPrivilegeOK(ctx context.Context) (bool, string) {
	_ = ctx
	if runtime.GOOS == "android" {
		return false, "当前系统（Android）不支持双系统切换"
	}
	if os.Geteuid() == 0 {
		return true, ""
	}
	if _, err := exec.LookPath("efibootmgr"); err != nil {
		return false, "未找到 efibootmgr，且当前不是 root，无法设置 BootNext"
	}
	// 0x2 = W_OK（标准库 syscall 未导出该常量）。
	if err := syscall.Access("/sys/firmware/efi/efivars", 0x2); err != nil {
		return false, "当前不是 root 且 EFI 变量目录不可写，请以 root 运行 agent 后再切换"
	}
	return true, ""
}
