//go:build !windows

package main

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func pidAlive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}

func waitPidDead(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !pidAlive(pid) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("子进程 %d 未被杀干净", pid)
}

// exec 正常结束时，后台子进程也不能留下来继续跑。
func TestRunCmdTreeKillsBackgroundChild(t *testing.T) {
	capw := &cappedWriter{limit: 4096}
	cmd := exec.CommandContext(context.Background(), "sh", "-c", "sleep 60 & echo $!")
	cmd.Stdout = capw
	if err := runCmdTree(context.Background(), cmd); err != nil {
		t.Fatal(err)
	}
	out, _ := capw.bytes()
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatalf("解析子进程 pid 失败 out=%q", out)
	}
	waitPidDead(t, pid)
}

// ctx 取消（暂停/超时）时整棵树一起死。
func TestRunCmdTreeCancelKillsTree(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	capw := &cappedWriter{limit: 4096}
	cmd := exec.CommandContext(ctx, "sh", "-c", "sleep 60 & echo $!; wait")
	cmd.Stdout = capw
	done := make(chan error, 1)
	go func() { done <- runCmdTree(ctx, cmd) }()
	deadline := time.Now().Add(5 * time.Second)
	pid := 0
	for time.Now().Before(deadline) {
		out, _ := capw.bytes()
		if p, err := strconv.Atoi(strings.TrimSpace(string(out))); err == nil && p > 0 {
			pid = p
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if pid == 0 {
		t.Fatal("未拿到子进程 pid")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("取消后 runCmdTree 未返回（管道挂死？）")
	}
	waitPidDead(t, pid)
}

// runTool 输出限长且超时返回。
func TestRunToolOutputCapAndTimeout(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	out, _ := runToolErr(context.Background(), 10*time.Second, sh, "-c", "yes ABCDEFGH | head -c 2000000")
	if len(out) > maxToolOutput+64 {
		t.Fatalf("工具输出未限长: %d bytes", len(out))
	}
	start := time.Now()
	_, err = runToolErr(context.Background(), 300*time.Millisecond, sh, "-c", "sleep 30")
	if err == nil || time.Since(start) > 5*time.Second {
		t.Fatalf("工具超时未生效 err=%v elapsed=%v", err, time.Since(start))
	}
}
