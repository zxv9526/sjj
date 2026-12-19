//go:build windows

package main

import (
	"context"
	"fmt"
	"log"
	"os/exec"
	"strconv"
	"syscall"
	"time"
	"unsafe"
)

// Windows Job Object 实现（纯 syscall，CGO_ENABLED=0 可交叉编译）：
// 子进程以 CREATE_SUSPENDED 启动，先绑进 job 再恢复运行，
// 避免它在绑定前抢先派生出 job 外的子进程。job 设 KILL_ON_JOB_CLOSE，
// 关句柄（exec 结束/程序退出）即杀整棵树；暂停/超时走 TerminateJobObject。
// 默认不允许 breakaway，子进程无法用 CREATE_BREAKAWAY_FROM_JOB 逃出。
// job 创建/绑定失败时降级为 taskkill /T 杀树并记日志，不假装有 job 保护。

const (
	createSuspended      = 0x00000004
	createNoWindow       = 0x08000000
	jobLimitKillOnClose  = 0x00002000
	jobInfoExtendedLimit = 9

	processTerminate     = 0x0001
	processSetQuota      = 0x0100
	processSuspendResume = 0x0800
)

type jobObjectBasicLimitInformation struct {
	PerProcessUserTimeLimit int64
	PerJobUserTimeLimit     int64
	LimitFlags              uint32
	MinimumWorkingSetSize   uintptr
	MaximumWorkingSetSize   uintptr
	ActiveProcessLimit      uint32
	Affinity                uintptr
	PriorityClass           uint32
	SchedulingClass         uint32
}

type ioCounters struct {
	ReadOperationCount  uint64
	WriteOperationCount uint64
	OtherOperationCount uint64
	ReadTransferCount   uint64
	WriteTransferCount  uint64
	OtherTransferCount  uint64
}

type jobObjectExtendedLimitInformation struct {
	BasicLimitInformation jobObjectBasicLimitInformation
	IoInfo                ioCounters
	ProcessMemoryLimit    uintptr
	JobMemoryLimit        uintptr
	PeakProcessMemoryUsed uintptr
	PeakJobMemoryUsed     uintptr
}

var (
	kernel32DLL            = syscall.NewLazyDLL("kernel32.dll")
	procCreateJobObjectW   = kernel32DLL.NewProc("CreateJobObjectW")
	procSetInformationJob  = kernel32DLL.NewProc("SetInformationJobObject")
	procAssignProcessToJob = kernel32DLL.NewProc("AssignProcessToJobObject")
	procTerminateJobObject = kernel32DLL.NewProc("TerminateJobObject")
	procOpenProcess        = kernel32DLL.NewProc("OpenProcess")
	procCloseHandle        = kernel32DLL.NewProc("CloseHandle")
	procNtResumeProcess    = syscall.NewLazyDLL("ntdll.dll").NewProc("NtResumeProcess")
)

func createKillOnCloseJob() (uintptr, error) {
	job, _, callErr := procCreateJobObjectW.Call(0, 0)
	if job == 0 {
		return 0, fmt.Errorf("CreateJobObject: %w", callErr)
	}
	info := jobObjectExtendedLimitInformation{}
	info.BasicLimitInformation.LimitFlags = jobLimitKillOnClose
	r, _, callErr := procSetInformationJob.Call(job, jobInfoExtendedLimit,
		uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info))
	if r == 0 {
		procCloseHandle.Call(job)
		return 0, fmt.Errorf("SetInformationJobObject: %w", callErr)
	}
	return job, nil
}

func prepareProcTree(cmd *exec.Cmd, g *procGuard) {
	flags := uint32(createNoWindow)
	if job, err := createKillOnCloseJob(); err != nil {
		log.Printf("exec job object unavailable, falling back to taskkill /T: %v", err)
	} else {
		g.job = job
		flags |= createSuspended
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= flags
}

func startProcTree(cmd *exec.Cmd, g *procGuard) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	if g.job == 0 {
		return nil // 无 job 降级路径，进程未挂起
	}
	// 绑定 + 恢复必须与 killProcTree 互斥，避免暂停恰好落在中间。
	g.mu.Lock()
	defer g.mu.Unlock()
	h, _, callErr := procOpenProcess.Call(processTerminate|processSetQuota|processSuspendResume,
		0, uintptr(cmd.Process.Pid))
	if h == 0 {
		// 拿不到句柄就恢复不了挂起的进程，杀掉报错，不能留挂起进程。
		cmd.Process.Kill()
		cmd.Wait()
		return fmt.Errorf("OpenProcess for job assignment: %w", callErr)
	}
	defer procCloseHandle.Call(h)
	if r, _, assignErr := procAssignProcessToJob.Call(g.job, h); r == 0 {
		log.Printf("AssignProcessToJobObject failed, falling back to taskkill /T: %v", assignErr)
	} else {
		g.jobOK = true
	}
	if status, _, _ := procNtResumeProcess.Call(h); status != 0 {
		cmd.Process.Kill()
		cmd.Wait()
		return fmt.Errorf("NtResumeProcess: ntstatus 0x%x", status)
	}
	return nil
}

func killProcTree(g *procGuard) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return nil
	}
	if g.jobOK && g.job != 0 {
		if r, _, callErr := procTerminateJobObject.Call(g.job, 1); r != 0 {
			return nil
		} else {
			log.Printf("TerminateJobObject failed, falling back to taskkill /T: %v", callErr)
		}
	}
	if g.cmd.Process == nil {
		return nil
	}
	pid := g.cmd.Process.Pid
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := exec.CommandContext(ctx, "taskkill", "/PID", strconv.Itoa(pid), "/T", "/F").Run(); err != nil {
		return g.cmd.Process.Kill()
	}
	return nil
}

func killLeftoverProcTree(g *procGuard) {
	// Windows 靠 releaseProcTree 关 job 句柄触发 KILL_ON_JOB_CLOSE。
}

func releaseProcTree(g *procGuard) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return
	}
	g.closed = true
	if g.job != 0 {
		procCloseHandle.Call(g.job) // KILL_ON_JOB_CLOSE：清掉残留后台子进程
		g.job = 0
		g.jobOK = false
	}
}

// prepareToolCmd Windows 工具调用只杀直系进程：adb server 是常驻守护，
// 不能连带杀掉打断客服的 adb 操作；管道挂死由 WaitDelay 兜底。
func prepareToolCmd(cmd *exec.Cmd) {}
