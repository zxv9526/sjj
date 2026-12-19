package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// 远程控制开关：客户可在本地界面暂停/恢复，暂停后 /exec 拒绝执行。
var remoteEnabled int32 = 1
var activeRemoteOps int32

func remoteIsEnabled() bool { return atomic.LoadInt32(&remoteEnabled) == 1 }

// 暂停远程控制时统一取消正在运行的远程操作（exec 等）。
var (
	remoteCtxMu     sync.Mutex
	remoteCtx       context.Context
	remoteCtxCancel context.CancelFunc
)

func remoteContext(parent context.Context) (context.Context, context.CancelFunc) {
	remoteCtxMu.Lock()
	if remoteCtx == nil {
		remoteCtx, remoteCtxCancel = context.WithCancel(context.Background())
	}
	base := remoteCtx
	remoteCtxMu.Unlock()
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(base, cancel)
	return ctx, func() { stop(); cancel() }
}

func cancelRemoteOps() {
	remoteCtxMu.Lock()
	if remoteCtxCancel != nil {
		remoteCtxCancel()
	}
	remoteCtx, remoteCtxCancel = context.WithCancel(context.Background())
	remoteCtxMu.Unlock()
}

func beginRemoteOp() func() {
	atomic.AddInt32(&activeRemoteOps, 1)
	return func() { atomic.AddInt32(&activeRemoteOps, -1) }
}

func isRemoteBusy() bool {
	return atomic.LoadInt32(&activeRemoteOps) > 0 || downloadStatus().State == "running"
}

// guardRemote 统一拦截远程接口：暂停时拒绝并记录尝试，正常时记录操作摘要。
// /health、/phone/instruct/status 等只读状态查询不走此拦截。
func guardRemote(w http.ResponseWriter, action string) bool {
	if !remoteIsEnabled() {
		addOp("客服尝试" + action + "，已被您暂停")
		writeJSON(w, map[string]any{"error": "remote control paused by customer"})
		return false
	}
	addOp("客服" + action)
	return true
}

// 暂停状态持久化：状态目录 remote-paused 文件（"1"=暂停），
// 重启后恢复，客户暂停了就不能因程序重启被自动恢复远程控制。
var remoteStateDir string

func initRemoteState(stateDir string) {
	remoteStateDir = stateDir
	if b, err := os.ReadFile(filepath.Join(stateDir, "remote-paused")); err == nil &&
		strings.TrimSpace(string(b)) == "1" {
		atomic.StoreInt32(&remoteEnabled, 0)
	}
}

func persistRemoteState(enabled bool) {
	if remoteStateDir == "" {
		return
	}
	v := "0"
	if !enabled {
		v = "1"
	}
	_ = os.MkdirAll(remoteStateDir, 0o700)
	_ = os.WriteFile(filepath.Join(remoteStateDir, "remote-paused"), []byte(v), 0o600)
}

func toggleRemote() bool {
	for {
		cur := atomic.LoadInt32(&remoteEnabled)
		next := int32(1)
		if cur == 1 {
			next = 0
		}
		if atomic.CompareAndSwapInt32(&remoteEnabled, cur, next) {
			persistRemoteState(next == 1)
			if next == 0 {
				cancelRemoteOps()
				cancelDownloadByPause()
			}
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

// 单实例锁：状态目录锁文件。已有实例在运行时，打开已有界面并退出新进程，
// 避免客户反复双击导致两个进程争抢 tsnet 状态目录。
// 锁文件残留（上次崩溃/被强杀）时界面探活失败，会自动接管。
var instanceLockPath string

// cleanupSingleInstance 正常退出时删除锁文件，下次双击秒开不用探活等待。
func cleanupSingleInstance() {
	if instanceLockPath != "" {
		os.Remove(instanceLockPath)
	}
}

func recreateSingleInstanceLock() {
	if instanceLockPath == "" {
		return
	}
	if f, err := os.OpenFile(instanceLockPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600); err == nil {
		fmt.Fprintf(f, "%d\n", os.Getpid())
		f.Close()
	}
}

func acquireSingleInstance(stateDir string) {
	os.MkdirAll(stateDir, 0o700)
	lockPath := filepath.Join(stateDir, "agent.lock")
	instanceLockPath = lockPath
	// Ctrl+C / SIGTERM 正常退出时清理锁
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigCh
		cleanupSingleInstance()
		os.Exit(0)
	}()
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
				exec.Command("rundll32", "url.dll,FileProtocolHandler", "http://127.0.0.1:"+port+"/?t="+readUITokenFile(filepath.Dir(lockPath))).Start()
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
	uiTok := ""
	if instanceLockPath != "" {
		uiTok = readUITokenFile(filepath.Dir(instanceLockPath))
	}
	for _, port := range []string{"18080", "18081", "18082", "18083"} {
		req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:"+port+"/uistatus", nil)
		if uiTok != "" {
			req.Header.Set("X-UI-Token", uiTok)
		}
		resp, err := client.Do(req)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return port
			}
		}
	}
	return ""
}
