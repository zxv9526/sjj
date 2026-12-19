package main

import (
	"context"
	"errors"
	"log"
	"os/exec"
	"sync"
	"time"
)

// exec 进程树管理：暂停/超时/退出时必须把子孙进程一并杀干净，
// 不能只杀 powershell/bash 本身留下后台进程继续操作客户电脑。
// Windows 用 Job Object（KILL_ON_JOB_CLOSE），Unix 用独立进程组。
// 代价（有意为之）：/exec 启动的后台进程不跨 exec 调用存活，
// 需要常驻的请用计划任务/系统服务，不要靠 exec 后台挂着。
type procGuard struct {
	cmd    *exec.Cmd
	mu     sync.Mutex
	job    uintptr // Windows Job Object 句柄，Unix 未用
	jobOK  bool    // job 已成功绑定到子进程
	closed bool
}

var (
	procMu     sync.Mutex
	procGuards = map[*procGuard]struct{}{}
)

// runCmdTree 启动 cmd 并等它结束；ctx 取消（暂停/超时/断开）时杀整棵进程树，
// 正常结束时也清掉它留下的后台子进程。WaitDelay 防止子孙进程占着输出管道
// 让 Wait 在超时后还无限挂着。
func runCmdTree(ctx context.Context, cmd *exec.Cmd) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	g := &procGuard{cmd: cmd}
	prepareProcTree(cmd, g)
	cmd.Cancel = func() error { return killProcTree(g) }
	if cmd.WaitDelay == 0 {
		// 后台子孙占着输出管道时最多多等 1 秒，随后杀树收尾。
		cmd.WaitDelay = time.Second
	}
	if err := startProcTree(cmd, g); err != nil {
		releaseProcTree(g)
		return err
	}
	procMu.Lock()
	procGuards[g] = struct{}{}
	procMu.Unlock()
	defer func() {
		procMu.Lock()
		delete(procGuards, g)
		procMu.Unlock()
		releaseProcTree(g)
	}()
	err := cmd.Wait()
	killLeftoverProcTree(g)
	if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.Success() {
		// 主进程已成功退出，只是后台子孙占着管道；树已杀，不算失败。
		return nil
	}
	return err
}

// killAllProcTrees 程序退出（界面退出/信号）时杀掉所有在跑的 exec 进程树，
// 不让客服命令在客户关掉程序后还继续跑。
func killAllProcTrees() {
	procMu.Lock()
	guards := make([]*procGuard, 0, len(procGuards))
	for g := range procGuards {
		guards = append(guards, g)
	}
	procMu.Unlock()
	for _, g := range guards {
		if err := killProcTree(g); err != nil {
			log.Printf("kill exec process tree: %v", err)
		}
	}
}
