// phone-root agent: joins the operator's tailnet via tsnet and exposes a
// token-protected remote-exec HTTP endpoint so Muse can inspect hardware
// and (later) drive deployment. Runs on Windows (pre-flash) and Linux.
package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tailscale.com/tsnet"
)

const version = "0.2.0"

// buildVersion is injected at build time via -ldflags -X main.buildVersion=<git sha>.
var buildVersion = "dev"

// buildAuthKey is injected at build time from GitHub Secrets TS_AUTHKEY
// via -ldflags -X main.buildAuthKey=<key>, so customers just double-click
// the exe and it joins the operator tailnet (tag:customer) automatically.
var buildAuthKey = ""

func displayVersion() string {
	v := buildVersion
	if v == "" {
		v = "dev"
	}
	if len(v) > 7 {
		v = v[:7]
	}
	return version + " (" + v + ")"
}

// 组网机密构建时注入 exe（buildAuthKey），客户双击自动加入客服组网，ACL 隔离。

var token string

// constantTimeEqual 先哈希再常量时间比较，避免长度不同提前返回泄露长度。
func constantTimeEqual(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ah := sha256.Sum256([]byte(a))
	bh := sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(ah[:], bh[:]) == 1
}

func tokenOK(r *http.Request) bool {
	return constantTimeEqual(r.Header.Get("X-Agent-Token"), token)
}

var agentHostname string

// handleHealth 探活也要令牌：组网内其他设备不该无令牌拿到主机名/版本；
// 暂停时只回 paused，不回任何机器信息（客服凭此区分暂停与离线）。
func handleHealth(w http.ResponseWriter, r *http.Request) {
	if !tokenOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !guardRemoteReadOnly(w, "查看连接状态") {
		return
	}
	writeJSON(w, map[string]any{"ok": true, "hostname": agentHostname, "os": runtime.GOOS, "arch": runtime.GOARCH, "version": displayVersion(), "build": buildVersion})
}

var (
	tsSrvMu     sync.Mutex
	activeTsSrv *tsnet.Server
	relaunching int32
)

func setActiveTsnet(s *tsnet.Server) {
	tsSrvMu.Lock()
	activeTsSrv = s
	tsSrvMu.Unlock()
}

func closeActiveTsnet() {
	atomic.StoreInt32(&relaunching, 1)
	tsSrvMu.Lock()
	s := activeTsSrv
	activeTsSrv = nil
	tsSrvMu.Unlock()
	if s != nil {
		s.Close()
	}
}

func main() {
	hostname := flag.String("hostname", "", "tailnet hostname (default: phone-root-<random>)")
	authKey := flag.String("authkey", "", "Tailscale auth key (or set TS_AUTHKEY)")
	hc2 := flag.String("hc2", "", "HC2 pairing code (or set HC2_CODE)")
	controlURL := flag.String("control", "", "Headscale control URL (empty = Tailscale SaaS)")
	stateDir := flag.String("state", "", "state directory")
	flag.Parse()

	if *authKey == "" {
		*authKey = os.Getenv("TS_AUTHKEY")
	}
	if *authKey == "" {
		*authKey = buildAuthKey
	}
	if *hc2 == "" {
		*hc2 = os.Getenv("HC2_CODE")
	}
	if *authKey == "" && *hc2 != "" {
		k, cu := parseHC2Full(*hc2)
		*authKey = k
		if *controlURL == "" && cu != "" {
			*controlURL = cu
		}
	}
	if *stateDir == "" {
		home, _ := os.UserHomeDir()
		*stateDir = filepath.Join(home, ".phone-root-agent")
	}
	activationFile := ""
	if *authKey == "" {
		var k, cu string
		k, cu, activationFile = readActivationFileFull(*stateDir)
		*authKey = k
		if *controlURL == "" && cu != "" {
			*controlURL = cu
		}
	}
	if *controlURL != "" && !validControlURL(*controlURL) {
		log.Printf("ignoring invalid control URL")
		*controlURL = ""
	}
	*hostname = sanitizeHostname(loadOrCreateHostname(*stateDir, *hostname, flagPassed("hostname")))
	agentHostname = *hostname
	acquireSingleInstance(*stateDir)
	setupLogFile(*stateDir)
	initRemoteState(*stateDir) // 恢复客户暂停状态，必须在 startUI/暴露接口前
	defer cleanupSingleInstance()
	token = loadOrCreateToken(*stateDir)
	setUIIdentity(*hostname, token)
	needActivation := *authKey == "" && !hasTsnetState(*stateDir)
	if needActivation {
		setUINeedActivation(true, "等待输入 Tailscale 机密或激活码")
	}
	checkTools()
	startUI() // 本地 UI 全平台启动（APK 轮询 127.0.0.1:18080/uistatus）；自动开浏览器只限 Windows，见 ui.go
	for needActivation {
		code := <-activationCh
		k, cu := parseAuthInputFull(code)
		*authKey = k
		if *controlURL == "" && cu != "" {
			*controlURL = cu
		}
		if *authKey != "" {
			break
		}
		setUINeedActivation(true, "机密或激活码不正确，请检查后重新粘贴")
	}
	// 连接/监听失败不死等：界面提供“重新连接”和“退出程序”，客户点重新连接后重试。
	for {
		srv := &tsnet.Server{
			Hostname:   *hostname,
			AuthKey:    *authKey,
			ControlURL: *controlURL,
			Dir:        filepath.Join(*stateDir, "tsnet"),
		}
		setActiveTsnet(srv)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		st, err := srv.Up(ctx)
		cancel()
		if err != nil {
			log.Printf("tsnet up failed: %v", err)
			setActiveTsnet(nil)
			srv.Close()
			if atomic.LoadInt32(&relaunching) == 1 {
				return
			}
			setUIFailed("连接失败，请检查网线或 Wi-Fi 是否联网，然后点下面的“重新连接”。错误：" + err.Error())
			waitForRetry()
			continue
		}
		ips := []string{}
		for _, ip := range st.TailscaleIPs {
			ips = append(ips, ip.String())
		}
		fmt.Println("=== phone-root agent online ===")
		fmt.Println("hostname:", *hostname)
		fmt.Println("tailnet IPs:", strings.Join(ips, ", "))
		fmt.Println("pairing token:", token)
		fmt.Println("Give the hostname and token to your operator. Keep this window open.")
		setUIConnected(strings.Join(ips, ", "))
		if activationFile != "" {
			// 激活文件里是明文组网机密，连接成功后删除，避免 exe 文件夹
			// 被转发/打包时把机密一起带走；tsnet 状态已保存，重连不需要它。
			if err := os.Remove(activationFile); err != nil {
				log.Printf("remove activation file: %v", err)
			} else {
				log.Printf("activation file removed after successful connect")
			}
			activationFile = ""
		}

		ln, err := srv.Listen("tcp", ":8765")
		if err != nil {
			log.Printf("listen: %v", err)
			setActiveTsnet(nil)
			srv.Close()
			if atomic.LoadInt32(&relaunching) == 1 {
				return
			}
			setUIFailed("启动失败，请点下面的“重新连接”，或退出程序后重新打开。错误：" + err.Error())
			waitForRetry()
			continue
		}
		mux := http.NewServeMux()
		mux.HandleFunc("/health", handleHealth)
		mux.HandleFunc("/exec", handleExec)
		mux.HandleFunc("/download", handleDownload)
		mux.HandleFunc("/download/status", handleDownloadStatus)
		mux.HandleFunc("/download/cancel", handleDownloadCancel)
		mux.HandleFunc("/phone/detect", handlePhoneDetect)
		mux.HandleFunc("/phone/status", handlePhoneStatus)
		mux.HandleFunc("/phone/backup/verify", handleBackupVerify)
		mux.HandleFunc("/phone/flash/plan", handleFlashPlan)                // 结构化刷机 dry-run 计划回显，真刷未开放不执行
		mux.HandleFunc("/phone/flash/journal", handleFlashJournal)          // 只读查询 journal/救援计划，不执行刷机
		mux.HandleFunc("/phone/flash/journal/step", handleFlashJournalStep) // 登记手工步骤状态，不执行刷机
		mux.HandleFunc("/phone/stage", handlePhoneStageGuarded)             // flash 执行未接入 danger 确认，见 remote.go
		mux.HandleFunc("/phone/instruct", handleInstruct)
		mux.HandleFunc("/phone/instruct/status", handleInstructStatusWithReject) // 含 rejected 与未接入标注，见 remote.go
		err = (&http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second, MaxHeaderBytes: 64 << 10}).Serve(ln)
		setActiveTsnet(nil)
		srv.Close()
		if atomic.LoadInt32(&relaunching) == 1 {
			return
		}
		log.Printf("serve failed: %v", err)
		setUIFailed("连接中断，请点下面的“重新连接”。错误：" + err.Error())
		waitForRetry()
	}
}

var execSem = make(chan struct{}, 2)

// cappedWriter 限长输出收集；stdout/stderr 共用一个时 exec 会并发写，必须加锁。
type cappedWriter struct {
	mu        sync.Mutex
	buf       []byte
	limit     int
	truncated bool
}

func (c *cappedWriter) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.buf) < c.limit {
		n := c.limit - len(c.buf)
		if n > len(p) {
			n = len(p)
		}
		c.buf = append(c.buf, p[:n]...)
		if n < len(p) {
			c.truncated = true
		}
	} else if len(p) > 0 {
		c.truncated = true
	}
	return len(p), nil
}

func (c *cappedWriter) bytes() ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]byte, len(c.buf))
	copy(out, c.buf)
	return out, c.truncated
}

type execReq struct {
	Cmd     string `json:"cmd"`
	Timeout int    `json:"timeout_sec"`
}

func handleExec(w http.ResponseWriter, r *http.Request) {
	if !tokenOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req execReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil || req.Cmd == "" {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if len(req.Cmd) > 32<<10 {
		http.Error(w, "bad request: cmd too long", http.StatusRequestEntityTooLarge)
		return
	}
	if !remoteIsEnabled() {
		auditExec(req.Cmd, -1, true, "blocked_paused")
		logPausedAttempt("远程操作")
		writePaused(w)
		return
	}
	secs := req.Timeout
	if secs <= 0 {
		secs = 60
	}
	if secs > 1800 {
		secs = 1800
	}
	select {
	case execSem <- struct{}{}:
		defer func() { <-execSem }()
	default:
		auditExec(req.Cmd, -1, true, "blocked_concurrency")
		writeJSON(w, map[string]any{"error": "too many concurrent exec"})
		return
	}
	// 先建远程 ctx 再记操作：暂停竞态下 ctx 已取消就直接拒绝，不启动进程。
	rctx, rcancel := remoteContext(r.Context())
	defer rcancel()
	if rctx.Err() != nil {
		auditExec(req.Cmd, -1, true, "blocked_paused")
		logPausedAttempt("远程操作")
		writePaused(w)
		return
	}
	if destructiveCommand(req.Cmd) != "" {
		auditExec(req.Cmd, -1, true, "blocked_destructive")
		addOp("客服尝试执行危险命令，已被系统拦截")
		writeJSON(w, map[string]any{"error": "destructive command blocked: use structured install/flash flow with customer confirmation"})
		return
	}
	if err := ensureExecAuditWritable(); err != nil {
		log.Printf("exec refused: audit log not writable: %v", err)
		writeJSON(w, map[string]any{"error": "exec audit log not writable, refusing to execute unaudited command"})
		return
	}
	addOp("客服执行了远程命令")
	defer beginRemoteOp()()
	ctx, cancel := context.WithTimeout(rctx, time.Duration(secs)*time.Second)
	defer cancel()

	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-Command", "[Console]::OutputEncoding=[Text.Encoding]::UTF8; "+req.Cmd)
	} else if runtime.GOOS == "android" {
		cmd = exec.CommandContext(ctx, "sh", "-c", req.Cmd)
	} else {
		cmd = exec.CommandContext(ctx, "bash", "-lc", req.Cmd)
	}
	capw := &cappedWriter{limit: 1 << 20}
	cmd.Stdout = capw
	cmd.Stderr = capw
	cmd.Env = filteredEnv()
	if exe, err := os.Executable(); err == nil {
		// 固定工作目录为 exe 同目录：backup/、tools/ 等相对路径不依赖客户启动方式。
		cmd.Dir = filepath.Dir(exe)
	}
	// runCmdTree：暂停/超时/结束都杀整棵进程树（见 proc.go）。
	err := runCmdTree(ctx, cmd)
	out, truncated := capw.bytes()
	if truncated {
		out = append(out, []byte("\n...(output truncated)")...)
	}
	resp := map[string]any{"output": string(out), "truncated": truncated}
	exitCode := -1
	if cmd.ProcessState != nil {
		exitCode = cmd.ProcessState.ExitCode()
	}
	outcome := "executed"
	if err != nil {
		outcome = "executed_error"
		if ctx.Err() == context.DeadlineExceeded {
			outcome = "timeout"
		} else if rctx.Err() != nil {
			outcome = "cancelled"
		}
	}
	auditExec(req.Cmd, exitCode, false, outcome)
	if err != nil {
		resp["error"] = err.Error()
		if exitErr, ok := err.(*exec.ExitError); ok {
			resp["exit_code"] = exitErr.ExitCode()
		}
		if ctx.Err() == context.DeadlineExceeded {
			resp["timed_out"] = true
			resp["error"] = fmt.Sprintf("timeout after %ds: process tree killed", secs)
		} else if rctx.Err() != nil {
			resp["cancelled"] = true
			resp["error"] = "cancelled (remote paused or client disconnected): process tree killed"
		}
	}
	log.Printf("exec: %d bytes output", len(out))
	writeJSON(w, resp)
}

// filteredEnv 子进程环境剔除组网机密：令牌持有者本就能完全控制本机，
// 但 TS_AUTHKEY/HC2_CODE 是可复用的入网机密，不能让 exec 把它读走后
// 在客户暂停/卸载后还能继续入网。
func filteredEnv() []string {
	env := os.Environ()
	out := env[:0]
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if strings.EqualFold(name, "TS_AUTHKEY") || strings.EqualFold(name, "HC2_CODE") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func validControlURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil
}

// ---- exec 审计落盘 ----
// 追加写 state 目录 exec-audit.log（JSON 行，0600，5MB 轮转一份 .1）：
// 只记时间/命令 SHA256/命令长度/退出码/是否拦截/结果类别，
// 绝不记命令原文与任何令牌（命令里可能带机密）。审计文件不可写时
// 拒绝执行新命令（fail closed），不做无审计的远程执行。
var (
	execAuditMu   sync.Mutex
	execAuditPath string
)

func setExecAuditDir(dir string) {
	if dir == "" {
		return
	}
	execAuditMu.Lock()
	execAuditPath = filepath.Join(dir, "exec-audit.log")
	execAuditMu.Unlock()
}

// execAuditFileLocked 调用方须持有 execAuditMu；未设 state 目录时
// 退到 exe 同目录。
func execAuditFileLocked() string {
	if execAuditPath != "" {
		return execAuditPath
	}
	if exe, err := os.Executable(); err == nil {
		return filepath.Join(filepath.Dir(exe), "exec-audit.log")
	}
	return ""
}

func ensureExecAuditWritable() error {
	execAuditMu.Lock()
	defer execAuditMu.Unlock()
	p := execAuditFileLocked()
	if p == "" {
		return fmt.Errorf("exec audit path unavailable")
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return f.Close()
}

// auditExec 追加一条审计记录；exitCode=-1 表示未执行（被拦截/启动失败）。
func auditExec(cmd string, exitCode int, blocked bool, outcome string) {
	sum := sha256.Sum256([]byte(cmd))
	rec := map[string]any{
		"time":       time.Now().Format(time.RFC3339),
		"cmd_sha256": hex.EncodeToString(sum[:]),
		"cmd_len":    len(cmd),
		"exit_code":  exitCode,
		"blocked":    blocked,
		"outcome":    outcome,
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return
	}
	execAuditMu.Lock()
	defer execAuditMu.Unlock()
	p := execAuditFileLocked()
	if p == "" {
		log.Printf("exec audit: no audit path")
		return
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		log.Printf("exec audit mkdir failed: %v", err)
		return
	}
	if st, err := os.Stat(p); err == nil && st.Size() >= maxLogBytes {
		backup := p + ".1"
		os.Remove(backup)
		os.Rename(p, backup)
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		log.Printf("exec audit open failed: %v", err)
		return
	}
	defer f.Close()
	_ = os.Chmod(p, 0o600)
	if _, err := f.Write(append(line, '\n')); err != nil {
		log.Printf("exec audit write failed: %v", err)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	json.NewEncoder(w).Encode(v)
}

func parseHC2(code string) string {
	k, _ := parseHC2Full(code)
	return k
}

func parseAuthInputFull(code string) (string, string) {
	s := strings.TrimSpace(code)
	if strings.HasPrefix(s, "tskey-") {
		if len(s) >= 20 {
			return s, ""
		}
		return "", ""
	}
	return parseHC2Full(s)
}

func parseHC2Full(code string) (string, string) {
	s := strings.Trim(strings.TrimSpace(code), "\"'")
	s = strings.TrimSpace(strings.TrimPrefix(s, "HC2:"))
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		raw, err = base64.URLEncoding.DecodeString(s)
		if err != nil {
			log.Printf("bad HC2 code: %v", err)
			return "", ""
		}
	}
	var v struct {
		AuthKey    string `json:"authKey"`
		ControlURL string `json:"controlURL"`
		ExpiresAt  string `json:"expiresAt"`
	}
	if err := json.Unmarshal(raw, &v); err != nil || strings.TrimSpace(v.AuthKey) == "" {
		log.Printf("bad HC2 payload")
		return "", ""
	}
	if exp := strings.TrimSpace(v.ExpiresAt); exp != "" {
		t, perr := time.Parse(time.RFC3339, exp)
		if perr != nil || time.Now().After(t) {
			log.Printf("expired or invalid HC2 code")
			return "", ""
		}
	}
	return strings.TrimSpace(v.AuthKey), strings.TrimSpace(v.ControlURL)
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		log.Fatalf("secure random unavailable: %v", err)
	}
	return hex.EncodeToString(b)
}

func validPairingToken(s string) bool {
	if len(s) != 32 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func loadOrCreateToken(dir string) string {
	os.MkdirAll(dir, 0o700)
	p := filepath.Join(dir, "token")
	if b, err := os.ReadFile(p); err == nil {
		if s := strings.TrimSpace(string(b)); validPairingToken(s) {
			os.Chmod(p, 0o600)
			return s
		}
		// 弱/损坏令牌不接受：隔离后重新生成，避免可猜令牌长期有效。
		os.Rename(p, p+".weak-"+time.Now().Format("20060102150405"))
	}
	t := randHex(16)
	if err := writeFileAtomic(p, []byte(t), 0o600); err != nil {
		log.Fatalf("cannot persist pairing token: %v", err)
	}
	return t
}

func flagPassed(name string) bool {
	found := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == name {
			found = true
		}
	})
	return found
}

func hasTsnetState(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "tsnet", "tailscaled.state"))
	return err == nil
}

// readActivationFileFull 返回机密、control URL 与命中的文件路径（连接成功后删除该文件）。
func readActivationFileFull(stateDir string) (string, string, string) {
	candidates := []string{filepath.Join(stateDir, "activation.txt")}
	if exe, err := os.Executable(); err == nil {
		d := filepath.Dir(exe)
		candidates = append(candidates, filepath.Join(d, "activation.txt"), filepath.Join(d, "hc2.txt"))
	}
	for _, p := range candidates {
		if b, err := os.ReadFile(p); err == nil {
			code := strings.TrimSpace(string(b))
			if code != "" {
				k, cu := parseAuthInputFull(code)
				if k != "" {
					return k, cu, p
				}
			}
		}
	}
	return "", "", ""
}

func loadOrCreateHostname(dir, given string, explicit bool) string {
	os.MkdirAll(dir, 0o700)
	p := filepath.Join(dir, "hostname")
	if explicit && given != "" {
		if err := os.WriteFile(p, []byte(given), 0o600); err != nil {
			log.Printf("persist hostname failed: %v", err)
		}
		return given
	}
	if b, err := os.ReadFile(p); err == nil && strings.TrimSpace(string(b)) != "" {
		return strings.TrimSpace(string(b))
	}
	if given == "" {
		given = "phone-root-" + randHex(3)
	}
	if err := os.WriteFile(p, []byte(given), 0o600); err != nil {
		log.Printf("persist hostname failed: %v", err)
	}
	return given
}

const maxLogBytes = 5 << 20

type rotatingLogWriter struct {
	mu   sync.Mutex
	path string
	f    *os.File
	size int64
}

func (w *rotatingLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return len(p), nil
	}
	if w.size+int64(len(p)) >= maxLogBytes {
		w.f.Close()
		backup := w.path + ".1"
		os.Remove(backup)
		os.Rename(w.path, backup)
		f, err := os.OpenFile(w.path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
		if err != nil {
			w.f = nil
			w.size = 0
			return len(p), err
		}
		w.f = f
		w.size = 0
	}
	n, err := w.f.Write(p)
	w.size += int64(n)
	return n, err
}

func setupLogFile(dir string) {
	setExecAuditDir(dir)
	os.MkdirAll(dir, 0o700)
	p := filepath.Join(dir, "agent.log")
	if st, err := os.Stat(p); err == nil && st.Size() >= maxLogBytes {
		backup := p + ".1"
		os.Remove(backup)
		os.Rename(p, backup)
	}
	if f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
		var sz int64
		if st, err := f.Stat(); err == nil {
			sz = st.Size()
		}
		log.SetOutput(io.MultiWriter(os.Stderr, &rotatingLogWriter{path: p, f: f, size: sz}))
	}
}

func sanitizeHostname(h string) string {
	h = strings.ToLower(strings.TrimSpace(h))
	var b strings.Builder
	for _, c := range h {
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' {
			b.WriteRune(c)
		} else {
			b.WriteRune('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		out = "agent-" + randHex(3)
	}
	if len(out) > 63 {
		out = strings.Trim(out[:63], "-")
	}
	return out
}
