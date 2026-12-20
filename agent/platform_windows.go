//go:build windows

package main

// Windows 平台实现：exec 用 Job Object 杀进程树，单实例用 LockFileEx。
// golang.org/x/sys/windows 已在依赖中（tailscale 间接依赖），纯 Go、
// CGO_ENABLED=0 可交叉编译。
//
// Job Object 关键点：子进程以 CREATE_SUSPENDED 启动，先 Assign 到 Job
// 再恢复线程，杜绝“子进程在入 Job 前已派生孙进程、孙进程不在 Job 里”
// 的竞态。超时/暂停时 TerminateJobObject 一次杀掉 Job 内全部进程。
// 不设置 JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE：exec 正常结束时里面启动
// 的常驻进程（如客服拉起的服务）保持原有存活语义，只在明确取消时杀树。

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync/atomic"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

type procTree struct {
	cmd    *exec.Cmd
	job    windows.Handle
	killed atomic.Bool
}

func startCmdTree(cmd *exec.Cmd) (*procTree, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("create job object: %w", err)
	}
	t := &procTree{cmd: cmd, job: job}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_SUSPENDED | windows.CREATE_NEW_PROCESS_GROUP,
	}
	// cmd.Cancel 可能在 Start 前后被 context 取消触发，先指向 t；
	// killTree 在进程尚未入 Job 时靠 killed 标记在入 Job 后补杀。
	cmd.Cancel = func() error { return t.killTree() }
	if err := cmd.Start(); err != nil {
		windows.CloseHandle(job)
		return nil, err
	}
	// 入 Job 失败绝不能把挂起的进程留着不管：杀掉并回收后报错。
	fail := func(err error) (*procTree, error) {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		windows.CloseHandle(job)
		return nil, err
	}
	ph, err := windows.OpenProcess(
		windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid))
	if err != nil {
		return fail(fmt.Errorf("open child process: %w", err))
	}
	err = windows.AssignProcessToJobObject(job, ph)
	windows.CloseHandle(ph)
	if err != nil {
		return fail(fmt.Errorf("assign process to job object: %w", err))
	}
	if t.killed.Load() {
		// 启动期间已被取消：进程已入 Job 且仍挂起，直接整树终止，
		// 不再恢复线程。Wait 由调用方完成，拿到终止退出码。
		_ = windows.TerminateJobObject(job, 1)
		return t, nil
	}
	if err := resumeProcessThreads(uint32(cmd.Process.Pid)); err != nil {
		_ = windows.TerminateJobObject(job, 1)
		_ = cmd.Wait()
		windows.CloseHandle(job)
		return nil, fmt.Errorf("resume child process: %w", err)
	}
	return t, nil
}

// resumeProcessThreads 恢复指定进程的全部线程。exec.Cmd 不暴露主线程
// 句柄，只能用 Toolhelp 快照枚举线程逐个 ResumeThread；CREATE_SUSPENDED
// 启动的进程此时只有主线程，枚举结果即它。
func resumeProcessThreads(pid uint32) error {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(snap)
	var entry windows.ThreadEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	resumed := 0
	for err := windows.Thread32First(snap, &entry); err == nil; err = windows.Thread32Next(snap, &entry) {
		if entry.OwnerProcessID != pid {
			continue
		}
		th, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, entry.ThreadID)
		if err != nil {
			continue
		}
		_, rerr := windows.ResumeThread(th)
		windows.CloseHandle(th)
		if rerr == nil {
			resumed++
		}
	}
	if resumed == 0 {
		return errors.New("no thread resumed")
	}
	return nil
}

func (t *procTree) killTree() error {
	t.killed.Store(true)
	if t.job != 0 {
		if err := windows.TerminateJobObject(t.job, 1); err == nil {
			return nil
		}
	}
	// Job 终止失败（或进程尚未入 Job）时退回只杀直接子进程。
	if t.cmd.Process != nil {
		return t.cmd.Process.Kill()
	}
	return nil
}

// closeTree 关闭 Job 句柄。未设 KILL_ON_JOB_CLOSE，正常结束时
// Job 内仍存活的常驻进程不受影响；取消路径已先 TerminateJobObject。
func (t *procTree) closeTree() {
	if t.job != 0 {
		windows.CloseHandle(t.job)
		t.job = 0
	}
}

// tryLockFile 对已打开文件加非阻塞独占锁（锁首字节）。
// 返回 (true,nil)=拿到锁；(false,nil)=已被其他实例持有；
// (false,err)=真实错误。锁随进程退出/崩溃由内核自动释放，
// 不存在残留锁文件需要探活接管。
func tryLockFile(f *os.File) (bool, error) {
	var ov windows.Overlapped
	err := windows.LockFileEx(
		windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, &ov)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return false, nil
	}
	return false, err
}

func unlockFile(f *os.File) {
	var ov windows.Overlapped
	_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &ov)
}

// switchPrivilegeOK 双系统切换权限预检（Windows）：bcdedit 改
// bootsequence 与 shutdown 重启都需管理员令牌。IsElevated 查当前
// 进程令牌是否已提权（UAC 提权后为 true），不靠跑 powershell 猜。
func switchPrivilegeOK(ctx context.Context) (bool, string) {
	_ = ctx
	if windows.GetCurrentProcessToken().IsElevated() {
		return true, ""
	}
	return false, "当前不是管理员权限，请先在客户界面一键以管理员身份重启 agent 后再切换"
}
