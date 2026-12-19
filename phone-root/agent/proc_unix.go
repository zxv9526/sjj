//go:build !windows

package main

import (
	"os/exec"
	"syscall"
)

// Unix 进程树：子进程自成进程组，取消/结束时对整个进程组发 SIGKILL。
// 主动 setsid 逃逸的子进程杀不到（Windows job 无此问题），
// 这是 Unix 无 job 等价物的固有限制，靠 WaitDelay 保证不挂死。

func prepareProcTree(cmd *exec.Cmd, g *procGuard) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

func startProcTree(cmd *exec.Cmd, g *procGuard) error {
	return cmd.Start()
}

func killProcTree(g *procGuard) error {
	if g.cmd.Process == nil {
		return nil
	}
	pid := g.cmd.Process.Pid
	if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil {
		return g.cmd.Process.Kill()
	}
	return nil
}

func killLeftoverProcTree(g *procGuard) {
	// 正常结束后清掉 exec 留下的后台子进程，与 Windows 关 job 行为一致。
	_ = killProcTree(g)
}

func releaseProcTree(g *procGuard) {
	g.mu.Lock()
	g.closed = true
	g.mu.Unlock()
}

// prepareToolCmd 工具调用（adb/fastboot）超时时杀进程组，避免 shell 子进程
// 占管道拖满 WaitDelay；adb server 自行 setsid 守护化，不在组内不受影响。
func prepareToolCmd(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
}
