package main

import (
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// 远程控制开关：客户可在本地界面暂停/恢复，暂停后 /exec 拒绝执行。
var remoteEnabled int32 = 1

func remoteIsEnabled() bool { return atomic.LoadInt32(&remoteEnabled) == 1 }

func toggleRemote() bool {
	for {
		cur := atomic.LoadInt32(&remoteEnabled)
		next := int32(1)
		if cur == 1 {
			next = 0
		}
		if atomic.CompareAndSwapInt32(&remoteEnabled, cur, next) {
			return next == 1
		}
	}
}

// 最近操作摘要（内存环形，最多 20 条），显示在客户界面上。
var (
	opsMu sync.Mutex
	ops   []string
)

func addOp(summary string) {
	summary = strings.TrimSpace(summary)
	if r := []rune(summary); len(r) > 80 {
		summary = string(r[:80]) + "…"
	}
	entry := time.Now().Format("15:04:05") + " " + summary
	opsMu.Lock()
	ops = append(ops, entry)
	if len(ops) > 20 {
		ops = ops[len(ops)-20:]
	}
	opsMu.Unlock()
}

func recentOps() []string {
	opsMu.Lock()
	defer opsMu.Unlock()
	out := make([]string, len(ops))
	copy(out, ops)
	return out
}

func firstLine(s string) string {
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

// 单实例锁：状态目录锁文件。已有实例在运行时，打开已有界面并退出新进程，
// 避免客户反复双击导致两个进程争抢 tsnet 状态目录。
// 锁文件残留（上次崩溃/被强杀）时界面探活失败，会自动接管。
func acquireSingleInstance(stateDir string) {
	os.MkdirAll(stateDir, 0o700)
	lockPath := filepath.Join(stateDir, "agent.lock")
	for attempt := 0; attempt < 3; attempt++ {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			fmt.Fprintf(f, "%d\n", os.Getpid())
			f.Close()
			return
		}
		// 锁已存在：探活已有实例的本地界面
		if port := probeExistingUI(); port != "" {
			fmt.Println("程序已经在运行，已为你打开已有界面，请不要重复双击。")
			log.Printf("another instance already running, opened UI on port %s", port)
			if runtime.GOOS == "windows" {
				exec.Command("rundll32", "url.dll,FileProtocolHandler", "http://127.0.0.1:"+port).Start()
			}
			os.Exit(0)
		}
		// 界面还没起来（刚启动）或锁残留：等一下再探，仍无则接管
		if st, err := os.Stat(lockPath); err == nil && time.Since(st.ModTime()) < 5*time.Second && attempt < 2 {
			time.Sleep(2 * time.Second)
			continue
		}
		os.Remove(lockPath)
	}
}

func probeExistingUI() string {
	client := &http.Client{Timeout: 600 * time.Millisecond}
	for _, port := range []string{"18080", "18081", "18082", "18083"} {
		resp, err := client.Get("http://127.0.0.1:" + port + "/uistatus")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return port
			}
		}
	}
	return ""
}
