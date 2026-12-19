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
	// 暂停竞态收口：暂停先置 remoteEnabled=0 再换新 base。若本次捕获的
	// 是暂停后的新 base，enabled 检查必为 false；若捕获的是旧 base，
	// 暂停的 cancel 会经 AfterFunc 传导。两种顺序都不会漏放已暂停的操作。
	if !remoteIsEnabled() {
		cancel()
	}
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
	if atomic.LoadInt32(&activeRemoteOps) > 0 || downloadStatus().State == "running" {
		return true
	}
	switch getDebianState().State {
	case "checking", "downloading":
		return true
	}
	return false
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

func setRemoteEnabled(on bool) {
	if on {
		atomic.StoreInt32(&remoteEnabled, 1)
	} else {
		atomic.StoreInt32(&remoteEnabled, 0)
		revokeDangerOnPause()
		cancelRemoteOps()
		cancelDownloadByPause()
	}
}

func toggleRemote() bool {
	for {
		cur := atomic.LoadInt32(&remoteEnabled)
		next := int32(1)
		if cur == 1 {
			next = 0
		}
		if atomic.CompareAndSwapInt32(&remoteEnabled, cur, next) {
			if next == 0 {
				revokeDangerOnPause()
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

// 单实例真锁：对状态目录 agent.lock 持有内核文件锁（Unix flock /
// Windows LockFileEx，见 platform_*.go），进程存活期间一直持有打开的
// 文件句柄。崩溃/被强杀时内核自动释放，不存在残留锁需要探活接管，
// 也不会出现旧版“界面探活失败就删锁接管”导致的双实例争抢 tsnet
// 状态目录。锁文件本身不删除：删除后新实例会创建新文件加锁，
// 与旧实例持有的已删除文件互不排斥，真锁即失效。
var (
	instanceMu       sync.Mutex
	instanceLockPath string
	instanceLockFile *os.File
	instanceSigOnce  sync.Once
)

// holdInstanceLockLocked 调用方须持有 instanceMu。记录句柄并写 pid
// （pid 仅供人工排查，排斥靠内核锁不靠 pid 探活）。
func holdInstanceLockLocked(f *os.File) {
	instanceLockFile = f
	_ = f.Truncate(0)
	_, _ = f.Seek(0, 0)
	fmt.Fprintf(f, "%d\n", os.Getpid())
}

// cleanupSingleInstance 释放文件锁并关闭句柄（不删锁文件，理由见上）。
// 提权重开（ui.go /relaunch-admin）靠它先放锁，新进程才能拿到。
func cleanupSingleInstance() {
	instanceMu.Lock()
	defer instanceMu.Unlock()
	if instanceLockFile != nil {
		unlockFile(instanceLockFile)
		instanceLockFile.Close()
		instanceLockFile = nil
	}
}

// recreateSingleInstanceLock 提权重开失败后重新拿回单实例锁。
// 若放锁窗口内已有别的实例抢先拿到，只能记日志告警（本进程已在运行、
// 界面已打开，强行退出更伤客户），不再假装仍是单实例。
func recreateSingleInstanceLock() {
	instanceMu.Lock()
	defer instanceMu.Unlock()
	if instanceLockPath == "" {
		return
	}
	if instanceLockFile != nil {
		return
	}
	f, err := os.OpenFile(instanceLockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		log.Printf("re-acquire single instance lock failed: %v", err)
		return
	}
	locked, err := tryLockFile(f)
	if err != nil {
		log.Printf("re-acquire single instance lock failed: %v", err)
		f.Close()
		return
	}
	if !locked {
		log.Printf("WARNING: another instance took the single-instance lock during relaunch; two instances may be running")
		f.Close()
		return
	}
	holdInstanceLockLocked(f)
}

func acquireSingleInstance(stateDir string) {
	os.MkdirAll(stateDir, 0o700)
	lockPath := filepath.Join(stateDir, "agent.lock")
	instanceMu.Lock()
	instanceLockPath = lockPath
	instanceMu.Unlock()
	// 等待上限：已有实例刚启动、界面还没起来时给它几秒，
	// 期间反复试锁+探活；超时仍被占就明确退出，绝不删锁抢占。
	deadline := time.Now().Add(6 * time.Second)
	for {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			// 状态目录不可写时后续 token/tsnet 状态也写不了，
			// 但先不因锁文件本身把客户挡在门外：告警后无锁运行。
			log.Printf("WARNING: cannot open single instance lock %s: %v (continuing without lock)", lockPath, err)
			return
		}
		locked, err := tryLockFile(f)
		if err != nil {
			// 文件系统不支持锁（如某些网络/特殊挂载）：告警降级，
			// 不因锁机制把程序变成打不开。
			log.Printf("WARNING: single instance lock unsupported on %s: %v (continuing without lock)", lockPath, err)
			f.Close()
			return
		}
		if locked {
			instanceMu.Lock()
			holdInstanceLockLocked(f)
			instanceMu.Unlock()
			// Ctrl+C / SIGTERM 正常退出时释放锁（内核也会自动释放，
			// 这里主要是走统一清理路径）。只在真正拿到锁后安装，
			// 第二个实例不装，避免它退出时误清。
			instanceSigOnce.Do(func() {
				sigCh := make(chan os.Signal, 1)
				signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
				go func() {
					<-sigCh
					cleanupSingleInstance()
					os.Exit(0)
				}()
			})
			return
		}
		f.Close()
		// 锁被其他实例持有：探活其本地界面，能打开就打开并退出新进程。
		if port := probeExistingUI(); port != "" {
			fmt.Println("程序已经在运行，已为你打开已有界面，请不要重复双击。")
			log.Printf("another instance already running, opened UI on port %s", port)
			if runtime.GOOS == "windows" {
				exec.Command("rundll32", "url.dll,FileProtocolHandler", "http://127.0.0.1:"+port+"/?t="+readUITokenFile(filepath.Dir(lockPath))).Start()
			}
			os.Exit(0)
		}
		if time.Now().After(deadline) {
			fmt.Println("程序已经在运行（单实例锁被占用），请不要重复双击；若界面打不开，请先在任务管理器结束旧进程再重试。")
			log.Printf("another instance holds the single-instance lock, exiting")
			os.Exit(0)
		}
		time.Sleep(700 * time.Millisecond)
	}
}

func probeExistingUI() string {
	client := &http.Client{
		Timeout: 600 * time.Millisecond,
		// 探活不跟随重定向，避免 UI token 被带去别处。
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	instanceMu.Lock()
	lockPath := instanceLockPath
	instanceMu.Unlock()
	uiTok := ""
	if lockPath != "" {
		uiTok = readUITokenFile(filepath.Dir(lockPath))
	}
	for _, port := range []string{uiPort} { // 只探自己端口：同机 Termux agent 占 18080 时不能误判已有实例退出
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
