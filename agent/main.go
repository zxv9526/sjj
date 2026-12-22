// family-nas agent: joins the operator's tailnet via tsnet and exposes a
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
	"net"
	"net/http"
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

// 组网机密构建时注入 exe（buildAuthKey，写死保留现行行为），客户双击
// 自动加入预置组网；ACL 隔离客户节点。注入存在时，管理员选项保存的
// 机密不会覆盖内置机密（仅命令行 -authkey / 环境变量 TS_AUTHKEY 可
// 在启动时指定，见 main 的优先级）；界面文案须如实说明，不得宣称
// “不提供组网、客户自配生效”。无注入的构建才走客户保存的配置。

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

// tokenOK 校验配对令牌。令牌只认请求头，绝不认 URL query
// （query 会进浏览器历史/代理日志）。
//
// 局域网明文 HTTP（:8766/:8768）收紧：该监听口上只接受来自
// 私有/回环来源的配对令牌（最小权限：组网 CGNAT 来源应走
// tailnet :8765，不经明文口；万一客户把 8766 端口转发到公网、
// 或主机直接有公网 IP，公网/组网来源即使拿到令牌也不能经明文
// 口冒充机主改组网配置/加成员/切换系统）；tailnet :8765 与本机
// 接口不受影响，Android 局域网（私有 IP）与本机回环照常。
// 无法判定本地监听口时（单元测试等）不额外限制，保持兼容。
func tokenOK(r *http.Request) bool {
	if !constantTimeEqual(r.Header.Get("X-Agent-Token"), token) {
		return false
	}
	if local, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok && local != nil {
		if _, port, err := net.SplitHostPort(local.String()); err == nil &&
			(port == "8766" || port == "8768") {
			src := remoteAddrIP(r.RemoteAddr)
			if src == nil || !isPrivateSourceIP(src) {
				return false
			}
		}
	}
	return true
}

// handleTailnetHealth 尾网 :8765 探活，指纹最小化：未带正确配对令牌
// 只回 ok/service（APK 只看状态码、operator 只探活，均兼容）；
// hostname/os/arch/version/build 只给已鉴权的配对令牌持有者
// （operator.py 本就带令牌请求，诊断信息不丢）。暂停时仍可探活，
// 与既有只读状态语义一致；令牌本身的校验规则不变。
func handleTailnetHealth(w http.ResponseWriter, r *http.Request, hostname string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !httpDiscoveryRateOK(r) {
		http.Error(w, "rate limited", http.StatusTooManyRequests)
		return
	}
	out := map[string]any{"ok": true, "service": discoveryServiceName}
	if tokenOK(r) {
		out["hostname"] = hostname
		out["os"] = runtime.GOOS
		out["current_system"] = currentSystem()
		out["arch"] = runtime.GOARCH
		out["version"] = displayVersion()
		out["build"] = buildVersion
	}
	writeJSON(w, out)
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

// closeActiveTsnet 关闭当前 tsnet 并标记进程退出/提权重开，main 循环据此 return。
func closeActiveTsnet() {
	atomic.StoreInt32(&relaunching, 1)
	closeActiveTsnetOnly()
}

// closeActiveTsnetForReload 仅为配置变更断开旧连接，不标记退出，main 循环应重连。
func closeActiveTsnetForReload() {
	closeActiveTsnetOnly()
}

func closeActiveTsnetOnly() {
	tsSrvMu.Lock()
	s := activeTsSrv
	activeTsSrv = nil
	tsSrvMu.Unlock()
	if s != nil {
		s.Close()
	}
}

func main() {
	hostname := flag.String("hostname", "", "tailnet hostname (default: family-nas-<random>)")
	authKey := flag.String("authkey", "", "Tailscale auth key (or set TS_AUTHKEY)")
	hc2 := flag.String("hc2", "", "HC2 pairing code (or set HC2_CODE)")
	controlURL := flag.String("control", "", "Headscale control URL (empty = Tailscale SaaS)")
	stateDir := flag.String("state", "", "state directory")
	uiPort := flag.String("uiport", "18080", "local UI port (APK uses 18090 to avoid clashing with a Termux agent on the same phone)")
	flag.Parse()
	setUIPort(*uiPort)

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
		*stateDir = filepath.Join(home, ".family-nas-agent")
	}
	savedCfg := loadTailscaleConfig(*stateDir)
	if buildAuthKey != "" && !flagPassed("authkey") && os.Getenv("TS_AUTHKEY") == "" {
		// 构建注入版：机密与官方控制面成对，旧保存配置不得覆盖/错配。
		*authKey = buildAuthKey
		if !flagPassed("control") {
			*controlURL = ""
		}
	} else {
		if *authKey == "" {
			*authKey = savedCfg.AuthKey
		}
		if *controlURL == "" {
			*controlURL = savedCfg.ControlURL
		}
	}
	if !validateControlURL(*controlURL) {
		log.Fatalf("invalid control URL (https required): %q", *controlURL)
	}
	if *authKey == "" {
		k, cu := readActivationFileFull(*stateDir)
		*authKey = k
		if *controlURL == "" && cu != "" {
			*controlURL = cu
		}
	}
	// 先拿单实例真锁再写任何状态文件：第二个实例若先写 hostname/
	// 轮转日志，会污染正在运行的第一个实例的状态。
	acquireSingleInstance(*stateDir)
	defer cleanupSingleInstance()
	*hostname = sanitizeHostname(loadOrCreateHostname(*stateDir, *hostname, flagPassed("hostname")))
	setupLogFile(*stateDir)
	token = loadOrCreateToken(*stateDir)
	initChat(*stateDir)
	// 先定身份与配置状态再暴露局域网接口，避免发现回复/首次配置窗口
	// 在状态未就绪时把已配置机器误报为未配置。
	initSetupCode(*stateDir)
	setUIIdentity(*hostname, token)
	go watchConfigFile()
	needActivation := *authKey == "" && !hasTsnetState(*stateDir)
	noteInitialConfigured(!needActivation)
	if needActivation {
		setUINeedActivation(true, "等待管理员配置 Tailscale 机密（设置→管理员选项）")
	}
	startPreseedCleanupLoop() // 后台定时清理过期 preseed 机密文件，不等查询 status
	go startChatLAN()         // 端口被占时内部重试，不能阻塞主流程            // 局域网/本机聊天接口 :8766（令牌鉴权），与 tailnet :8765 并行
	go startDiscovery(*hostname)
	go startTailnetProxy() // 本机 tailnet 代理，APK 经它连组网对端 // UDP 广播发现 :8767，管理员手机找机器/下发配置用
	startUI()              // 本地 UI 全平台启动（APK 轮询 127.0.0.1:18080/uistatus）；自动开浏览器只限 Windows，见 ui.go
	for needActivation {
		cfg := <-activationCh
		*authKey, *controlURL = cfg.AuthKey, cfg.ControlURL
		if *authKey != "" {
			break
		}
		setUINeedActivation(true, "机密不正确，请检查后重新填写")
	}
	// 连接/监听失败不死等：界面提供“重新连接”和“退出程序”，客户点重新连接后重试。
	for {
		if consumeWipeTsnetState() {
			// 换了新机密（可能换账号/网络）：旧 tsnet 身份会让新机密被忽略，必须清状态重新注册
			os.RemoveAll(filepath.Join(*stateDir, "tsnet"))
			log.Printf("tsnet state wiped for new auth key")
		}
		if buildAuthKey != "" && !flagPassed("authkey") && os.Getenv("TS_AUTHKEY") == "" {
			*authKey = buildAuthKey
			if !flagPassed("control") {
				*controlURL = ""
			}
		} else if c := currentConfig(); c.AuthKey != "" {
			*authKey, *controlURL = c.AuthKey, c.ControlURL
		}
		if !validateControlURL(*controlURL) {
			log.Printf("invalid control URL rejected: %q", *controlURL)
			*controlURL = ""
		}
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
			if !consumeConfigReload() {
				waitForRetry()
			}
			continue
		}
		ips := []string{}
		for _, ip := range st.TailscaleIPs {
			ips = append(ips, ip.String())
		}
		fmt.Println("=== family-nas agent online ===")
		fmt.Println("hostname:", *hostname)
		fmt.Println("tailnet IPs:", strings.Join(ips, ", "))
		fmt.Println("pairing token:", token)
		fmt.Println("Give the hostname and token to your operator. Keep this window open.")
		setUIConnected(strings.Join(ips, ", "))
		go refreshPeers()

		ln, err := srv.Listen("tcp", ":8765")
		if err != nil {
			log.Printf("listen: %v", err)
			setActiveTsnet(nil)
			srv.Close()
			if atomic.LoadInt32(&relaunching) == 1 {
				return
			}
			setUIFailed("启动失败，请点下面的“重新连接”，或退出程序后重新打开。错误：" + err.Error())
			if !consumeConfigReload() {
				waitForRetry()
			}
			continue
		}
		mux := http.NewServeMux()
		mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
			handleTailnetHealth(w, r, *hostname)
		})
		mux.HandleFunc("/exec", handleExec)
		mux.HandleFunc("/download", handleDownload)
		mux.HandleFunc("/download/status", handleDownloadStatus)
		mux.HandleFunc("/download/cancel", handleDownloadCancel)
		mux.HandleFunc("/detect", handleDetect)
		mux.HandleFunc("/system/status", handleSystemStatus)
		mux.HandleFunc("/system/switch", handleSystemSwitch)
		mux.HandleFunc("/system/windows/optimize", handleWindowsOptimize)
		mux.HandleFunc("/system/windows/optimize/rollback", handleWindowsOptimizeRollback)
		mux.HandleFunc("/system/windows/optimize/status", handleWindowsOptimizeStatus)
		mux.HandleFunc("/install/debian/check", handleDebianCheck)
		mux.HandleFunc("/install/debian/status", handleDebianStatus)
		mux.HandleFunc("/install/debian", handleDebianInstall)
		mux.HandleFunc("/phone/instruct", handleInstruct)
		mux.HandleFunc("/phone/instruct/status", handleInstructStatus)
		mux.HandleFunc("/api/discover", handleDiscover)
		mux.HandleFunc("/api/messages", handleChatMessages)
		mux.HandleFunc("/api/members", handleChatMembers)
		mux.HandleFunc("/api/media", handleChatMedia)
		mux.HandleFunc("/api/media/", handleChatMediaGet)
		mux.HandleFunc("/api/files", handleFiles)
		mux.HandleFunc("/api/files/", handleFiles)
		mux.HandleFunc("/api/calls", handleCalls)
		mux.HandleFunc("/api/calls/", handleCallSub)
		err = (&http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second, MaxHeaderBytes: 64 << 10}).Serve(ln)
		setActiveTsnet(nil)
		srv.Close()
		if atomic.LoadInt32(&relaunching) == 1 {
			return
		}
		log.Printf("serve failed: %v", err)
		setUIFailed("连接中断，请点下面的“重新连接”。错误：" + err.Error())
		if !consumeConfigReload() {
			waitForRetry()
		}
	}
}

var execSem = make(chan struct{}, 2)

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

type execReq struct {
	Cmd     string `json:"cmd"`
	Timeout int    `json:"timeout_sec"`
}

// execEnv 过滤掉组网机密类环境变量再传给子进程：客服命令本身已是
// 高权限，但机密没必要进每个子进程的环境（子进程再拉起的程序、
// 崩溃转储、env 输出都可能带出去）。
func execEnv() []string {
	out := make([]string, 0, len(os.Environ()))
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(k) {
		case "TS_AUTHKEY", "HC2_CODE":
			continue
		}
		out = append(out, kv)
	}
	return out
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
		addOp("客服尝试远程操作，已被您暂停")
		writeJSON(w, map[string]any{"error": "remote control paused by customer"})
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
	defer beginRemoteOp()()
	rctx, rcancel := remoteContext(r.Context())
	defer rcancel()
	ctx, cancel := context.WithTimeout(rctx, time.Duration(secs)*time.Second)
	defer cancel()
	// 暂停竞态：remoteContext 已保证暂停后 ctx 必取消，这里在真正
	// 启动进程前再确认一次，暂停状态下绝不启动新命令。
	if ctx.Err() != nil || !remoteIsEnabled() {
		auditExec(req.Cmd, -1, true, "blocked_paused")
		addOp("客服尝试远程操作，已被您暂停")
		writeJSON(w, map[string]any{"error": "remote control paused by customer"})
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

	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-Command", "[Console]::OutputEncoding=[Text.Encoding]::UTF8; "+req.Cmd)
	} else if runtime.GOOS == "android" {
		cmd = exec.CommandContext(ctx, "sh", "-c", req.Cmd)
	} else {
		cmd = exec.CommandContext(ctx, "bash", "-lc", req.Cmd)
	}
	cmd.Env = execEnv()
	capw := &cappedWriter{limit: 1 << 20}
	cmd.Stdout = capw
	cmd.Stderr = capw
	// WaitDelay：进程树被杀后若仍有逃逸孙进程握着输出管道，
	// 最多再等 5 秒就关管道返回，不让 exec 请求无限挂住。
	cmd.WaitDelay = 5 * time.Second
	// startCmdTree 设置 cmd.Cancel 为整树杀（Windows Job Object /
	// Unix 进程组），超时、客户暂停、请求断开都走同一条杀树路径。
	tree, err := startCmdTree(cmd)
	if err != nil {
		auditExec(req.Cmd, -1, false, "start_error")
		writeJSON(w, map[string]any{"output": "", "error": err.Error()})
		return
	}
	err = cmd.Wait()
	tree.closeTree()
	capw.mu.Lock()
	out := append([]byte{}, capw.buf...)
	truncated := capw.truncated
	capw.mu.Unlock()
	if truncated {
		out = append(out, []byte("\n...(output truncated)")...)
	}
	resp := map[string]any{"output": string(out)}
	exitCode := -1
	if cmd.ProcessState != nil {
		exitCode = cmd.ProcessState.ExitCode()
		resp["exit_code"] = exitCode
	}
	outcome := "executed"
	if err != nil {
		resp["error"] = err.Error()
		outcome = "executed_error"
		if ctx.Err() == context.DeadlineExceeded {
			outcome = "timeout"
		} else if rctx.Err() != nil {
			outcome = "cancelled"
		}
	}
	auditExec(req.Cmd, exitCode, false, outcome)
	log.Printf("exec: %d bytes output", len(out))
	writeJSON(w, resp)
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
	// 响应可能含令牌/密码（如 Debian 安装结果、成员令牌）：
	// 禁止浏览器/代理缓存，避免机密落进缓存文件。
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	json.NewEncoder(w).Encode(v)
}

func parseHC2(code string) string {
	k, _ := parseHC2Full(code)
	return k
}

// parseHC2Full 解析手动粘贴的 HC2 授权码：HC2:<base64url(JSON)>，
// JSON 含 authKey，可选 controlURL/familyName/expiresAt 等。
// 容忍粘贴带入的换行、空格和首尾引号，前缀大小写不敏感；
// expiresAt 已过期则拒绝（一次性码过期再用只会连不上，还容易误判）。
// 不记录码和机密原文到日志。
func parseHC2Full(code string) (string, string) {
	s := strings.Join(strings.Fields(strings.TrimSpace(code)), "")
	s = strings.Trim(s, `"'`)
	if len(s) >= 4 && strings.EqualFold(s[:4], "HC2:") {
		s = s[4:]
	}
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		raw, err = base64.URLEncoding.DecodeString(s)
		if err != nil {
			log.Printf("bad HC2 code")
			return "", ""
		}
	}
	var v struct {
		AuthKey    string          `json:"authKey"`
		AuthKeyAlt string          `json:"auth_key"`
		ControlURL string          `json:"controlURL"`
		ControlAlt string          `json:"control_url"`
		ExpiresAt  json.RawMessage `json:"expiresAt"`
		ExpiresAlt json.RawMessage `json:"expires_at"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		log.Printf("bad HC2 payload")
		return "", ""
	}
	key := strings.TrimSpace(v.AuthKey)
	if key == "" {
		key = strings.TrimSpace(v.AuthKeyAlt)
	}
	if key == "" {
		log.Printf("bad HC2 payload: no authKey")
		return "", ""
	}
	exp := v.ExpiresAt
	if len(exp) == 0 {
		exp = v.ExpiresAlt
	}
	if t, ok := parseHC2Expiry(exp); ok && time.Now().After(t) {
		log.Printf("HC2 code expired at %s", t.Format(time.RFC3339))
		return "", ""
	}
	cu := strings.TrimSpace(v.ControlURL)
	if cu == "" {
		cu = strings.TrimSpace(v.ControlAlt)
	}
	return key, cu
}

// parseHC2Expiry 兼容秒/毫秒数字与 ISO8601 字符串；解析不了按未写有效期处理。
func parseHC2Expiry(raw json.RawMessage) (time.Time, bool) {
	if len(raw) == 0 {
		return time.Time{}, false
	}
	var n int64
	if json.Unmarshal(raw, &n) == nil {
		if n <= 0 {
			return time.Time{}, false
		}
		if n < 100_000_000_000 {
			return time.Unix(n, 0), true
		}
		return time.UnixMilli(n), true
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return time.Time{}, false
	}
	s = strings.TrimSpace(s)
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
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
	if err := os.WriteFile(p, []byte(t), 0o600); err != nil {
		log.Fatalf("cannot persist pairing token: %v", err)
	}
	_ = os.Chmod(p, 0o600) // 已存在弱令牌文件权限可能过宽，写后收紧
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

func readActivationFileFull(stateDir string) (string, string) {
	candidates := []string{filepath.Join(stateDir, "activation.txt")}
	if exe, err := os.Executable(); err == nil {
		d := filepath.Dir(exe)
		candidates = append(candidates, filepath.Join(d, "activation.txt"), filepath.Join(d, "hc2.txt"))
	}
	for _, p := range candidates {
		if b, err := os.ReadFile(p); err == nil {
			code := strings.TrimSpace(string(b))
			if code != "" {
				return normalizeAuthInput(code, "")
			}
		}
	}
	return "", ""
}

func loadOrCreateHostname(dir, given string, explicit bool) string {
	os.MkdirAll(dir, 0o700)
	p := filepath.Join(dir, "hostname")
	if explicit && given != "" {
		os.WriteFile(p, []byte(given), 0o600)
		return given
	}
	if b, err := os.ReadFile(p); err == nil && strings.TrimSpace(string(b)) != "" {
		return strings.TrimSpace(string(b))
	}
	if given == "" {
		given = "family-nas-" + randHex(3)
	}
	os.WriteFile(p, []byte(given), 0o600)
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
