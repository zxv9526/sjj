package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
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

// 远程控制开关：客户可在本地界面暂停/恢复。暂停后所有远程接口（含只读
// 状态查询）一律拒绝，正在跑的 exec/下载/手机检测立即取消并杀进程树。
// 只读状态也拒绝的理由：暂停是客户撤销授权，下载路径、danger 确认状态、
// 刷机进度都不该在暂停期间继续给令牌持有者看；拒绝响应本身已能让客服
// 区分“被暂停”和“离线”。
var remoteEnabled int32 = 1
var activeRemoteOps int32

func remoteIsEnabled() bool { return atomic.LoadInt32(&remoteEnabled) == 1 }

// 暂停时统一取消正在运行的远程操作。开关翻转与 remoteContext 创建
// 共用 remoteCtxMu，消除竞态：暂停前创建的 ctx 会被取消，暂停后
// 创建的 ctx 直接是已取消状态，不存在“检查时未暂停、启动时已暂停
// 却拿到新 ctx 继续跑”的窗口。
var (
	remoteCtxMu     sync.Mutex
	remoteCtx       context.Context
	remoteCtxCancel context.CancelFunc
)

func remoteContext(parent context.Context) (context.Context, context.CancelFunc) {
	remoteCtxMu.Lock()
	if !remoteIsEnabled() {
		remoteCtxMu.Unlock()
		ctx, cancel := context.WithCancel(parent)
		cancel()
		return ctx, cancel
	}
	if remoteCtx == nil {
		remoteCtx, remoteCtxCancel = context.WithCancel(context.Background())
	}
	base := remoteCtx
	remoteCtxMu.Unlock()
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(base, cancel)
	return ctx, func() { stop(); cancel() }
}

// cancelRemoteOps 仅供测试/内部强制取消；正式暂停走 toggleRemote。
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

// 暂停期间客服轮询/重试会反复打接口，操作记录限流，避免刷满环形记录
// 把客户真正想看的历史挤掉。
var (
	pausedLogMu   sync.Mutex
	pausedLogLast time.Time
)

func logPausedAttempt(action string) {
	pausedLogMu.Lock()
	if time.Since(pausedLogLast) < 30*time.Second {
		pausedLogMu.Unlock()
		return
	}
	pausedLogLast = time.Now()
	pausedLogMu.Unlock()
	addOp("客服尝试" + action + "，已被您暂停")
}

func writePaused(w http.ResponseWriter) {
	writeJSON(w, map[string]any{"error": "remote control paused by customer", "paused": true})
}

// guardRemote 拦截远程操作接口：暂停时拒绝并记录尝试，正常时记录摘要。
func guardRemote(w http.ResponseWriter, action string) bool {
	if !remoteIsEnabled() {
		logPausedAttempt(action)
		writePaused(w)
		return false
	}
	addOp("客服" + action)
	return true
}

// guardRemoteReadOnly 拦截只读状态接口：暂停时同样拒绝（见文件头说明），
// 正常时不记操作记录，避免客服轮询刷满客户界面。
func guardRemoteReadOnly(w http.ResponseWriter, action string) bool {
	if !remoteIsEnabled() {
		logPausedAttempt(action)
		writePaused(w)
		return false
	}
	return true
}

// 暂停状态持久化：状态目录 remote-paused 文件（"1"=暂停），重启后恢复，
// 客户暂停了不能因程序重启被自动恢复。原子写（临时文件 fsync+改名+
// 目录 fsync）防写一半断电留下残缺内容被误读成“未暂停”，也防改名
// 未落盘回滚成旧的“开启”；首次无文件保持可连客服，文件存在但内容
// 无法识别/读不了时按暂停处理（fail closed）。
var remoteStateDir string

func initRemoteState(stateDir string) {
	remoteStateDir = stateDir
	b, err := os.ReadFile(filepath.Join(stateDir, "remote-paused"))
	if err != nil {
		if os.IsNotExist(err) {
			// 首次运行还没暂停状态文件：保持可连客服。显式置开启，
			// 与下面“文件存在但损坏/读不了则暂停”明确区分。
			atomic.StoreInt32(&remoteEnabled, 1)
		} else {
			log.Printf("read remote-paused failed, starting paused: %v", err)
			atomic.StoreInt32(&remoteEnabled, 0)
		}
		return
	}
	switch strings.TrimSpace(string(b)) {
	case "1":
		atomic.StoreInt32(&remoteEnabled, 0)
	case "0":
		atomic.StoreInt32(&remoteEnabled, 1)
	default:
		log.Printf("remote-paused content unrecognized, starting paused")
		atomic.StoreInt32(&remoteEnabled, 0)
	}
}

func persistRemoteState(enabled bool) error {
	if remoteStateDir == "" {
		return nil
	}
	v := "0"
	if !enabled {
		v = "1"
	}
	if err := os.MkdirAll(remoteStateDir, 0o700); err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(remoteStateDir, "remote-paused"), []byte(v), 0o600)
}

// syncDir fsync 目录本身，让 rename 产生的目录项落盘；只 fsync 文件
// 不 fsync 目录，断电后 rename 仍可能丢失，暂停状态会回滚成旧的
// “开启”。Windows 不支持对目录句柄 FlushFileBuffers，跳过（文件本身
// 仍 fsync）。
func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	if err := d.Sync(); err != nil {
		d.Close()
		return err
	}
	return d.Close()
}

// writeFileAtomic 写临时文件再改名，读者永远看到完整旧值或完整新值。
// 临时文件写完 fsync 再改名、改名后 fsync 目录：暂停状态（及 ui-token
// 等同样走这里的状态文件）点完立刻断电，重启读到的也必须是新值。
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp := path + ".tmp-" + randHex(4)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	// rename 已生效但目录项未确认落盘时上报失败，调用方留痕，
	// 不能假装暂停已持久化。
	return syncDir(filepath.Dir(path))
}

func toggleRemote() bool {
	remoteCtxMu.Lock()
	enabled := !remoteIsEnabled()
	if enabled {
		atomic.StoreInt32(&remoteEnabled, 1)
	} else {
		atomic.StoreInt32(&remoteEnabled, 0)
		if remoteCtxCancel != nil {
			remoteCtxCancel()
		}
		remoteCtx, remoteCtxCancel = context.WithCancel(context.Background())
	}
	if err := persistRemoteState(enabled); err != nil {
		// 持久化失败不回滚内存状态（客户当下意图优先），但必须留痕：
		// 否则重启后暂停丢失且无人知晓。
		log.Printf("persist remote state failed: %v", err)
	}
	remoteCtxMu.Unlock()
	if !enabled {
		cancelDownloadByPause()
		invalidateDangerAckOnPause()
	}
	return enabled
}

// toggleRemoteChecked 供本地 UI 调用：持久化失败时回滚内存状态并返回错误，
// 避免 UI 误报“已暂停/已恢复”但重启后丢失。
func toggleRemoteChecked() (bool, error) {
	remoteCtxMu.Lock()
	prev := remoteIsEnabled()
	enabled := !prev
	if err := persistRemoteState(enabled); err != nil {
		remoteCtxMu.Unlock()
		log.Printf("persist remote state failed: %v", err)
		return prev, err
	}
	if enabled {
		atomic.StoreInt32(&remoteEnabled, 1)
	} else {
		atomic.StoreInt32(&remoteEnabled, 0)
		if remoteCtxCancel != nil {
			remoteCtxCancel()
		}
		remoteCtx, remoteCtxCancel = context.WithCancel(context.Background())
	}
	remoteCtxMu.Unlock()
	if !enabled {
		cancelDownloadByPause()
		invalidateDangerAckOnPause()
	}
	return enabled, nil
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

// 单实例真锁：状态目录 agent.lock 文件上的 OS 独占锁（Windows LockFileEx /
// Unix flock），锁句柄持有到进程退出。进程崩溃/强杀时系统自动释放，
// 下次双击立即接管；锁被持有期间绝不删文件抢锁（删文件会让新进程锁住
// 新文件、旧进程锁着已删除文件，双开争抢 tsnet 状态目录）。
// 锁文件本身长期保留不删，内容是持有者 PID，仅供人工排查。
var (
	instanceMu       sync.Mutex
	instanceLockPath string
	instanceLockFile *os.File
)

// tryAcquireInstanceLock 尝试拿锁；成功时登记为本进程持有。
func tryAcquireInstanceLock() bool {
	instanceMu.Lock()
	defer instanceMu.Unlock()
	if instanceLockFile != nil {
		return true
	}
	if instanceLockPath == "" {
		return false
	}
	f, err := os.OpenFile(instanceLockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		log.Printf("open instance lock file: %v", err)
		return false
	}
	locked, err := tryLockFile(f)
	if err != nil {
		log.Printf("lock instance file: %v", err)
		f.Close()
		return false
	}
	if !locked {
		f.Close()
		return false
	}
	// 写 PID 供排查；Windows 下锁住的字节范围其他进程读不到，无妨。
	f.Truncate(0)
	f.Seek(0, 0)
	fmt.Fprintf(f, "%d\n", os.Getpid())
	instanceLockFile = f
	return true
}

// cleanupSingleInstance 释放 OS 锁（不删文件）。正常退出、信号、
// 管理员提权重启交接时调用；幂等。
func cleanupSingleInstance() {
	instanceMu.Lock()
	defer instanceMu.Unlock()
	if instanceLockFile != nil {
		unlockFile(instanceLockFile)
		instanceLockFile.Close()
		instanceLockFile = nil
	}
}

// reacquireSingleInstanceLock 提权重启失败后重新拿锁；
// 返回 false 表示已被其他实例接管，本进程应退出避免双开。
func reacquireSingleInstanceLock() bool {
	return tryAcquireInstanceLock()
}

func acquireSingleInstance(stateDir string) {
	os.MkdirAll(stateDir, 0o700)
	instanceLockPath = filepath.Join(stateDir, "agent.lock")
	// Ctrl+C / SIGTERM 正常退出时杀 exec 进程树并释放锁
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigCh
		killAllProcTrees()
		cleanupSingleInstance()
		os.Exit(0)
	}()
	if tryAcquireInstanceLock() {
		return
	}
	// 已有实例持有锁：等它界面起来后打开已有界面并退出。
	// 等待期间若对方退出（锁释放）则接管成为主实例。
	deadline := time.Now().Add(12 * time.Second)
	for time.Now().Before(deadline) {
		if port := probeExistingUI(); port != "" {
			fmt.Println("程序已经在运行，已为你打开已有界面，请不要重复双击。")
			log.Printf("another instance already running, opened UI on port %s", port)
			if runtime.GOOS == "windows" {
				exec.Command("rundll32", "url.dll,FileProtocolHandler", "http://127.0.0.1:"+port+"/?t="+readUITokenFile(stateDir)).Start()
			}
			os.Exit(0)
		}
		time.Sleep(time.Second)
		if tryAcquireInstanceLock() {
			return
		}
	}
	fmt.Println("程序已经在运行但界面没有响应，请先在任务管理器里结束 phone-root-agent 后再重新打开。")
	log.Printf("another instance holds the lock but UI did not respond, exiting")
	os.Exit(1)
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

// ---- danger 弹窗拒绝路径（状态本体在 phone.go，这里不改 phone.go）----
//
// 拒绝按弹窗 ID 记录：handleInstruct 推送新弹窗时 instructID 自增，
// 旧 ID 的拒绝记录自动失效，不会误伤新弹窗。拒绝同时撤销已给出的
// 确认（instructAcked=false），因此 phone.go 的
// consumeDangerConfirmation 对被拒弹窗必然失败；本地 UI 的 ack
// 入口（ui.go）另查 instructIsRejected，被拒后不能再点确认。
var (
	instructRejectedID int
	instructRejectedAt time.Time
)

// instructRejectedLocked 调用方须持有 instructMu。
func instructRejectedLocked() bool {
	return instructID != 0 && instructRejectedID == instructID
}

func instructIsRejected(id int) bool {
	instructMu.Lock()
	defer instructMu.Unlock()
	return id > 0 && id == instructID && instructRejectedLocked()
}

// rejectInstruct 本地 UI 点击拒绝时调用。已确认但尚未消费时拒绝
// 同样生效（撤销确认）；已消费的不能事后拒绝。重复拒绝幂等。
func rejectInstruct(id int) (string, bool) {
	instructMu.Lock()
	defer instructMu.Unlock()
	if id <= 0 || id != instructID || instructConsumed {
		return instructTitle, false
	}
	if instructRejectedID != id {
		instructRejectedID = id
		instructRejectedAt = time.Now()
	}
	instructAcked = false
	instructAckedAt = time.Time{}
	instructAckNonce = ""
	auditDanger("reject", instructPlanID, "rejected")
	return instructTitle, true
}

// handleInstructStatusWithReject 客服查询弹窗状态：含客户是否已拒绝。
// 明确标注未接入：phone.go 的 consumeDangerConfirmation 目前没有
// 任何真实刷机接口调用它（刷机执行接口不存在，/phone/stage 只是
// 进度展示），danger_wired=false，不得假装确认已把关刷机。
func handleInstructStatusWithReject(w http.ResponseWriter, r *http.Request) {
	if !tokenOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !guardRemoteReadOnly(w, "查看弹窗确认状态") {
		return
	}
	instructMu.Lock()
	now := time.Now()
	rejected := instructRejectedLocked()
	state := "pending"
	switch {
	case instructID == 0:
		state = "none"
	case rejected:
		state = "rejected"
	case instructConsumed:
		state = "consumed"
	case instructExpiredLocked(now):
		state = "expired"
	case instructAckedLocked(now):
		state = "acked"
	}
	rejectedAt := ""
	if rejected && !instructRejectedAt.IsZero() {
		rejectedAt = instructRejectedAt.Format(time.RFC3339)
	}
	fields := map[string]any{
		"id": instructID, "acked": instructAckedLocked(now) && !rejected,
		"danger": instructDanger, "consumed": instructConsumed,
		"expired":  instructExpiredLocked(now),
		"rejected": rejected, "rejected_at": rejectedAt, "state": state,
		"plan_id": instructPlanID, "ack_nonce": instructAckNonce,
		"expires_at": instructExpiresAtLocked(),
		"deprecated": instructDeprecated,
		// 未接入标注：真实刷机接口尚不存在，danger 确认未把关刷机。
		"danger_wired": false, "flash_execution_wired": false,
		"note": "consumeDangerConfirmation 未接入真实刷机接口：刷机执行未开放，/phone/stage 标记 flash running/done 将被拒绝",
	}
	instructMu.Unlock()
	writeJSON(w, fields)
}

// handlePhoneStageGuarded 包住 phone.go 的 handlePhoneStage（进度展示）。
// 真实刷机接口未接入 danger 确认前，拒绝把 flash 步骤标记为
// running/done（不假装已刷/正在刷）；blocked/error/idle 展示照常。
// 客户已拒绝 danger 时同样拒绝，并在响应里带 rejected 让客服看到。
func handlePhoneStageGuarded(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		if !tokenOK(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
		if err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		var req struct {
			Step   string `json:"step"`
			Status string `json:"status"`
		}
		if json.Unmarshal(body, &req) == nil && strings.TrimSpace(req.Step) == "flash" {
			switch strings.TrimSpace(req.Status) {
			case "", "running", "done":
				if !remoteIsEnabled() {
					logPausedAttempt("更新刷机步骤")
					writePaused(w)
					return
				}
				instructMu.Lock()
				rejected := instructRejectedLocked()
				instructMu.Unlock()
				addOp("客服尝试标记刷机执行，已被系统拒绝（刷机接口未接入）")
				writeJSON(w, map[string]any{
					"ok":           false,
					"error":        "真实刷机接口未接入 danger 确认（consumeDangerConfirmation 未被任何刷机接口调用），拒绝执行/标记刷入；须先实现结构化刷机接口并消费客户确认后才能开放",
					"danger_wired": false, "flash_execution_wired": false,
					"rejected": rejected, "stage": getFlashStage(),
					// 无自动回滚：给出手工救援路径入口，半刷绝不重启。
					"rescue_hint": "自动回滚未实现。GET /phone/flash/journal 查看回滚/救援命令顺序（或读备份目录 flash-journal.json）；半刷状态保持 fastboot 连接、绝不重启绝不拔线，按 rescue_plan 顺序手工刷回原厂镜像，全部成功后才重启",
				})
				return
			}
		}
	}
	handlePhoneStage(w, r)
}
