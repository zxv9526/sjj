package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// 专用下载接口：大文件（固件/ISO）异步下载，进度显示在客户界面，
// 完成后校验 SHA256，避免靠 /exec 拼命令下载超时或输出截断。
type downloadState struct {
	State      string `json:"state"` // idle / running / done / cancelled / error
	URL        string `json:"url,omitempty"`
	Path       string `json:"path,omitempty"`
	Downloaded int64  `json:"downloaded"`
	Total      int64  `json:"total"`
	Percent    int    `json:"percent"`
	SHA256     string `json:"sha256,omitempty"`
	Error      string `json:"error,omitempty"`
}

var (
	downloadMu           sync.Mutex
	downloadSt           = downloadState{State: "idle"}
	downloadCancel       context.CancelFunc
	downloadCancelReason string
	downloadGen          int64
)

const maxDownloadBytes = 8 << 30

// downloadReserveBytes 下载后必须保留的磁盘空闲下限（防变砖：系统盘
// 写满会导致小主机/客户电脑起不来、服务起不来）。已知文件大小时
// 要求 free >= 大小 + 预留；大小未知时先要求 free >= 预留，下载中
// 再定期复查（见 countingWriter），跌破预留立即中止并删 .part。
const downloadReserveBytes = 512 << 20

// ensureDownloadDestAbsent 目标已存在（文件/目录/符号链接）直接拒绝，
// 绝不静默覆盖：固件/备份等既有文件被下载冲掉不可恢复，要覆盖必须
// 由客服先显式改名/删除或换保存路径。Lstat 其它错误也拒绝（不能
// 把查不到当不存在放行）。rename 前必须再查一次防下载期间被创建。
func ensureDownloadDestAbsent(dest string) error {
	if _, err := os.Lstat(dest); err == nil {
		return fmt.Errorf("destination already exists, refusing to overwrite: %s (rename/remove it first or choose another path)", filepath.Base(dest))
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("cannot check destination %s: %w", filepath.Base(dest), err)
	}
	return nil
}

// nearestExistingDir 返回 dir 或其最近的已存在祖先目录（下载子目录
// 可能尚不存在，查磁盘空间要落到真实存在的目录上）。
func nearestExistingDir(dir string) string {
	for {
		if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return dir
		}
		dir = parent
	}
}

// checkDownloadSpace 下载前磁盘检查：contentLength>0 时要求可用空间
// 容得下整个文件且仍剩 downloadReserveBytes；<=0（大小未知）只要求
// 当前可用 >= 预留。查不到可用空间一律拒绝（防变砖宁可不下）。
func checkDownloadSpace(dir string, contentLength int64) error {
	need := int64(downloadReserveBytes)
	if contentLength > 0 {
		need += contentLength
	}
	free, ok := downloadFreeBytes(nearestExistingDir(dir))
	if !ok {
		return errors.New("cannot determine free disk space, refusing download (anti-brick reserve check)")
	}
	if free < need {
		return fmt.Errorf("insufficient disk space: %d MB free, need %d MB (file size plus 512 MB reserve kept free)", free>>20, need>>20)
	}
	return nil
}

// renameDownloadPart 落盘前最后一道防覆盖：下载期间目标被创建（竞态）
// 时拒绝 rename，保留既有文件不动；调用方负责删除 .part。
func renameDownloadPart(part, dest string) error {
	if err := ensureDownloadDestAbsent(dest); err != nil {
		return err
	}
	return os.Rename(part, dest)
}

// downloadFreeBytes 返回 dir 所在盘可用字节（变量便于测试注入）。
// phone-root 没有 agent 的 diskspace 平台文件（本文件需同时编译
// windows/linux），只能调系统工具查询：windows 用 PowerShell
// Get-PSDrive（输出纯数字、与语言无关），linux/android 用 df -kP。
// 路径/盘符只作参数传、绝不拼 shell；盘符先严格校验 A-Z。
// TODO: 后续给 phone-root 补 diskspace_unix/windows.go 后改走 syscall，删此 exec 实现。
var downloadFreeBytes = diskFreeBytesExec

func diskFreeBytesExec(dir string) (int64, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if runtime.GOOS == "windows" {
		vol := filepath.VolumeName(dir)
		if len(vol) != 2 || vol[1] != ':' {
			return 0, false // UNC 等无盘符路径查不到，拒绝下载
		}
		drive := strings.ToUpper(vol[:1])
		if drive[0] < 'A' || drive[0] > 'Z' {
			return 0, false
		}
		out, err := exec.CommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive",
			"-Command", fmt.Sprintf("(Get-PSDrive -Name '%s').Free", drive)).Output()
		if err != nil {
			return 0, false
		}
		free, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
		if err != nil || free < 0 {
			return 0, false
		}
		return free, true
	}
	out, err := exec.CommandContext(ctx, "df", "-kP", "--", dir).Output()
	if err != nil {
		return 0, false
	}
	return parseDfFreeBytes(string(out))
}

// parseDfFreeBytes 解析 df -kP 输出最后一行第 4 列 Available（1K 块）。
func parseDfFreeBytes(out string) (int64, bool) {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) < 2 {
		return 0, false
	}
	fields := strings.Fields(lines[len(lines)-1])
	if len(fields) < 4 {
		return 0, false
	}
	kb, err := strconv.ParseInt(fields[3], 10, 64)
	if err != nil || kb < 0 || kb > (1<<62)/1024 {
		return 0, false
	}
	return kb * 1024, true
}

func isCGNAT(ip net.IP) bool {
	_, n, _ := net.ParseCIDR("100.64.0.0/10")
	return n.Contains(ip)
}

func isPublicIP(ip net.IP) bool {
	return ip != nil && !ip.IsPrivate() && !isCGNAT(ip) && !ip.IsLoopback() &&
		!ip.IsLinkLocalUnicast() && !ip.IsLinkLocalMulticast() &&
		!ip.IsMulticast() && !ip.IsUnspecified()
}

// safeDialContext 解析域名后逐个校验 IP 必须为公网再直连，
// 防 DNS 重绑定 SSRF；TLS 仍按 URL 主机名校验证书。
func safeDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	dialer := &net.Dialer{Timeout: 15 * time.Second}
	if ip := net.ParseIP(host); ip != nil {
		if !isPublicIP(ip) {
			return nil, fmt.Errorf("refusing to dial non-public address %s", host)
		}
		return dialer.DialContext(ctx, network, addr)
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	var lastErr error
	tried := 0
	for _, ipa := range ips {
		if !isPublicIP(ipa.IP) {
			continue
		}
		tried++
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ipa.IP.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	if tried == 0 {
		return nil, fmt.Errorf("refusing to dial %s: resolves only to non-public addresses", host)
	}
	return nil, lastErr
}

func safeHTTPClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                  nil,
			DialContext:            safeDialContext,
			TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12},
			TLSHandshakeTimeout:    15 * time.Second,
			ResponseHeaderTimeout:  30 * time.Second,
			ExpectContinueTimeout:  time.Second,
			MaxIdleConns:           4,
			IdleConnTimeout:        30 * time.Second,
			MaxResponseHeaderBytes: 64 << 10,
			ForceAttemptHTTP2:      true,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			return validateDownloadURL(req.URL.String())
		},
	}
}

const downloadStallTimeout = 5 * time.Minute

func validateDownloadURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return errors.New("only https url allowed")
	}
	if u.User != nil {
		return errors.New("download url must not contain credentials")
	}
	host := strings.ToLower(u.Hostname())
	if ip := net.ParseIP(host); ip != nil && !isPublicIP(ip) {
		return errors.New("private/loopback download host not allowed")
	}
	// 内网/组网域名直接拒绝；域名解析到私网的情况由 safeDialContext 在拨号前拦截。
	for _, suffix := range []string{"localhost", ".localhost", ".local", ".ts.net", ".internal", ".lan", ".home"} {
		if host == strings.TrimPrefix(suffix, ".") || strings.HasSuffix(host, suffix) {
			return errors.New("internal download host not allowed")
		}
	}
	return nil
}

func sanitizeDownloadURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	u.RawQuery = ""
	u.Fragment = ""
	u.User = nil
	return u.String()
}

func validateDownloadDest(dest, exeDir, exePath string) error {
	rel, err := filepath.Rel(exeDir, dest)
	if err != nil || rel == "." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || rel == ".." {
		return errors.New("path must be inside exe directory")
	}
	if exePath != "" && filepath.Clean(dest) == filepath.Clean(exePath) {
		return errors.New("path must not overwrite exe")
	}
	base := strings.ToLower(filepath.Base(dest))
	switch base {
	case "token", "tailscale.json", "ui-token", "remote-paused", "agent.lock",
		"hostname", "activation.txt", "hc2.txt", "agent.log":
		return errors.New("path must not overwrite agent state")
	}
	// tools/、platform-tools/ 里的 adb/fastboot 会被手机接口直接执行，
	// 下载接口不许覆盖它们（客服要换工具走 exec 并自负其责）。
	parts := strings.Split(rel, string(filepath.Separator))
	first := strings.ToLower(parts[0])
	if first == "tools" || first == "platform-tools" {
		return errors.New("path must not overwrite bundled tools")
	}
	// backup/ 是刷机备份预置区：下载不许往里塞/覆盖镜像，防预置
	// 假备份骗过校验（备份只能由备份流程生成）。
	if first == "backup" {
		return errors.New("path must not write into backup directory")
	}
	// exe 根目录的 adb/fastboot（及配套 DLL）会被手机接口直接执行，
	// 下载不许在根目录预置同名工具冒充。
	if len(parts) == 1 {
		switch base {
		case "adb", "adb.exe", "fastboot", "fastboot.exe",
			"adbwinapi.dll", "adbwinusbapi.dll":
			return errors.New("path must not place adb/fastboot in exe root")
		}
	}
	return nil
}

// validateDownloadDestResolved 解析父目录符号链接后再查一遍边界，
// 防 exe 目录内的链接把下载写到目录外。父目录不存在时向上找已存在的祖先。
func validateDownloadDestResolved(dest, exeDir, exePath string) error {
	if err := validateDownloadDest(dest, exeDir, exePath); err != nil {
		return err
	}
	realExeDir, err := filepath.EvalSymlinks(exeDir)
	if err != nil {
		realExeDir = exeDir
	}
	parent := filepath.Dir(dest)
	for {
		if real, err := filepath.EvalSymlinks(parent); err == nil {
			rel, rerr := filepath.Rel(realExeDir, real)
			if rerr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return errors.New("path escapes exe directory via symlink")
			}
			return nil
		}
		up := filepath.Dir(parent)
		if up == parent {
			return errors.New("path parent not resolvable")
		}
		parent = up
	}
}

var urlInTextRe = regexp.MustCompile(`https?://[^\s"'<>]+`)

// sanitizeURLsInText 错误信息里可能带完整下载 URL（含签名 query），
// 存状态/显示给客户前剥掉 query 与凭据。
func sanitizeURLsInText(text string) string {
	return urlInTextRe.ReplaceAllStringFunc(text, func(m string) string {
		return sanitizeDownloadURL(m)
	})
}

func downloadStatus() downloadState {
	downloadMu.Lock()
	defer downloadMu.Unlock()
	return downloadSt
}

func setDownload(st downloadState) {
	downloadMu.Lock()
	downloadSt = st
	downloadMu.Unlock()
}

// setDownloadGen 只允许当前代次的下载写状态，旧 goroutine 收尾不能覆盖新下载。
func setDownloadGen(gen int64, st downloadState) {
	downloadMu.Lock()
	if downloadGen == gen {
		downloadSt = st
	}
	downloadMu.Unlock()
}

func handleDownloadStatus(w http.ResponseWriter, r *http.Request) {
	if !tokenOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !guardRemoteReadOnly(w, "查看下载进度") {
		return
	}
	writeJSON(w, downloadStatus())
}

func cancelDownloadByPause() {
	downloadMu.Lock()
	cancel := downloadCancel
	running := downloadSt.State == "running"
	if running && downloadCancelReason == "" {
		downloadCancelReason = "paused"
	}
	downloadMu.Unlock()
	if running && cancel != nil {
		cancel()
	}
}

func handleDownloadCancel(w http.ResponseWriter, r *http.Request) {
	if !tokenOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !guardRemote(w, "取消文件下载") {
		return
	}
	downloadMu.Lock()
	cancel := downloadCancel
	running := downloadSt.State == "running"
	if running {
		downloadCancelReason = "cancelled"
	}
	downloadMu.Unlock()
	if running && cancel != nil {
		cancel()
	}
	writeJSON(w, map[string]any{"ok": true, "was_running": running})
}

// POST /download {"url":"https://...","sha256":"预期哈希(可选)","path":"保存路径"}
// 相对路径按 exe 同目录解析。立即返回，进度查 /download/status 或客户界面。
func handleDownload(w http.ResponseWriter, r *http.Request) {
	if !tokenOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		URL    string `json:"url"`
		SHA256 string `json:"sha256"`
		AltSHA string `json:"expected_sha256"`
		Path   string `json:"path"`
		Dest   string `json:"dest"`
		SaveTo string `json:"save_path"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil || req.URL == "" {
		http.Error(w, "bad request: url required", http.StatusBadRequest)
		return
	}
	// 暂停检查必须在“已有下载在跑”状态回显之前，暂停时不泄露下载路径/URL。
	if !guardRemoteReadOnly(w, "下载文件") {
		return
	}
	if err := validateDownloadURL(req.URL); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	if req.SHA256 == "" {
		req.SHA256 = req.AltSHA
	}
	req.SHA256 = strings.ToLower(strings.TrimSpace(req.SHA256))
	if req.SHA256 == "" {
		http.Error(w, "bad request: sha256 required", http.StatusBadRequest)
		return
	}
	if req.SHA256 != "" {
		if b, err := hex.DecodeString(req.SHA256); err != nil || len(b) != 32 {
			http.Error(w, "bad request: invalid sha256", http.StatusBadRequest)
			return
		}
	}
	dest := req.Path
	if dest == "" {
		dest = req.Dest
	}
	if dest == "" {
		dest = req.SaveTo
	}
	if dest == "" {
		http.Error(w, "bad request: path required", http.StatusBadRequest)
		return
	}
	exePath, _ := os.Executable()
	exeDir := filepath.Dir(exePath)
	if !filepath.IsAbs(dest) {
		dest = filepath.Join(exeDir, dest)
	}
	dest = filepath.Clean(dest)
	if err := validateDownloadDest(dest, exeDir, exePath); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := ensureDownloadDestAbsent(dest); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	if err := checkDownloadSpace(filepath.Dir(dest), 0); err != nil {
		http.Error(w, err.Error(), http.StatusInsufficientStorage)
		return
	}
	downloadMu.Lock()
	if downloadSt.State == "running" {
		st := downloadSt
		downloadMu.Unlock()
		writeJSON(w, map[string]any{"ok": false, "error": "another download is running", "download": st})
		return
	}
	downloadMu.Unlock()

	if !guardRemote(w, "下载文件到 "+filepath.Base(dest)) {
		return
	}
	rctx, rcancel := remoteContext(context.Background())
	ctx, timeoutCancel := context.WithTimeout(rctx, 2*time.Hour)
	cancel := func() { timeoutCancel(); rcancel() }
	if rctx.Err() != nil {
		cancel()
		writePaused(w)
		return
	}
	downloadMu.Lock()
	if downloadSt.State == "running" {
		st := downloadSt
		downloadMu.Unlock()
		cancel()
		writeJSON(w, map[string]any{"ok": false, "error": "another download is running", "download": st})
		return
	}
	downloadCancel = cancel
	downloadCancelReason = ""
	downloadGen++
	gen := downloadGen
	downloadSt = downloadState{State: "running", URL: sanitizeDownloadURL(req.URL), Path: dest}
	downloadMu.Unlock()
	go runDownload(ctx, cancel, gen, req.URL, req.SHA256, dest)
	writeJSON(w, map[string]any{"ok": true, "download": downloadStatus()})
}

type countingWriter struct {
	w      io.Writer
	total  int64 // 预期总大小，<=0 表示未知
	done   int64
	last   time.Time
	cancel context.CancelFunc
	gen    int64
	// dir 非空时下载中定期复查磁盘预留（大小未知或他人同时写盘时，
	// 预检通过也可能中途跌破 512MB 预留，必须中止防写满系统盘）。
	dir               string
	lastSpaceCheck    time.Time
	bytesAtSpaceCheck int64
	lastProgressNano  int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	if !remoteIsEnabled() {
		cancelDownloadByPause()
		return 0, errors.New("remote control paused by customer")
	}
	n, err := c.w.Write(p)
	c.done += int64(n)
	if n > 0 {
		atomic.StoreInt64(&c.lastProgressNano, time.Now().UnixNano())
	}
	if err == nil && c.dir != "" &&
		(c.done-c.bytesAtSpaceCheck >= 256<<20 || time.Since(c.lastSpaceCheck) >= 30*time.Second) {
		c.bytesAtSpaceCheck = c.done
		c.lastSpaceCheck = time.Now()
		if serr := checkDownloadSpace(c.dir, 0); serr != nil {
			return n, serr
		}
	}
	if time.Since(c.last) > 500*time.Millisecond {
		c.last = time.Now()
		downloadMu.Lock()
		if downloadGen == c.gen {
			downloadSt.Downloaded = c.done
			if c.total > 0 {
				downloadSt.Percent = int(c.done * 100 / c.total)
				if downloadSt.Percent > 100 {
					downloadSt.Percent = 100
				}
			}
		}
		downloadMu.Unlock()
	}
	return n, err
}

func runDownload(ctx context.Context, cancel context.CancelFunc, gen int64, url, expectSHA, dest string) {
	defer func() {
		cancel()
		downloadMu.Lock()
		if downloadGen == gen {
			downloadCancel = nil
			downloadCancelReason = ""
		}
		downloadMu.Unlock()
	}()
	fail := func(err error, written, total int64) {
		downloadMu.Lock()
		reason := downloadCancelReason
		downloadMu.Unlock()
		if reason == "paused" || !remoteIsEnabled() {
			setDownloadGen(gen, downloadState{State: "cancelled", URL: sanitizeDownloadURL(url), Path: dest, Downloaded: written, Total: total, Error: "已由您暂停并取消下载"})
			addOp("已暂停取消下载：" + filepath.Base(dest))
			return
		}
		if reason == "cancelled" {
			setDownloadGen(gen, downloadState{State: "cancelled", URL: sanitizeDownloadURL(url), Path: dest, Downloaded: written, Total: total, Error: "客服已取消下载"})
			addOp("已取消文件下载：" + filepath.Base(dest))
			return
		}
		setDownloadGen(gen, downloadState{State: "error", URL: sanitizeDownloadURL(url), Path: dest, Downloaded: written, Total: total, Error: sanitizeURLsInText(err.Error())})
		addOp("文件下载失败：" + filepath.Base(dest))
	}
	if err := ensureDownloadDestAbsent(dest); err != nil {
		fail(err, 0, 0)
		return
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		fail(err, 0, 0)
		return
	}
	if err := checkDownloadSpace(filepath.Dir(dest), 0); err != nil {
		fail(err, 0, 0)
		return
	}
	if exePath, err := os.Executable(); err == nil {
		if err := validateDownloadDestResolved(dest, filepath.Dir(exePath), exePath); err != nil {
			fail(err, 0, 0)
			return
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		fail(err, 0, 0)
		return
	}
	client := safeHTTPClient()
	resp, err := client.Do(req)
	if err != nil {
		fail(err, 0, 0)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fail(fmt.Errorf("http status %d", resp.StatusCode), 0, 0)
		return
	}
	if resp.ContentLength > maxDownloadBytes {
		fail(errors.New("download too large"), 0, resp.ContentLength)
		return
	}
	if err := checkDownloadSpace(filepath.Dir(dest), resp.ContentLength); err != nil {
		fail(err, 0, resp.ContentLength)
		return
	}
	// 随机后缀 + O_EXCL：预置的 .part 符号链接不能把下载引到别处覆盖文件。
	part := dest + ".part-" + randHex(6)
	f, err := os.OpenFile(part, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		fail(err, 0, resp.ContentLength)
		return
	}
	h := sha256.New()
	cw := &countingWriter{w: io.MultiWriter(f, h), total: resp.ContentLength, cancel: cancel, gen: gen,
		dir: filepath.Dir(dest), lastSpaceCheck: time.Now(), lastProgressNano: time.Now().UnixNano()}
	downloadMu.Lock()
	if downloadGen == gen {
		downloadSt.Total = resp.ContentLength
	}
	downloadMu.Unlock()
	// 5 分钟无新字节即中止，防止假活连接占槽 2 小时。
	stallDone := make(chan struct{})
	var stalled int32
	go func() {
		tick := time.NewTicker(30 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-stallDone:
				return
			case <-ctx.Done():
				return
			case <-tick.C:
				last := atomic.LoadInt64(&cw.lastProgressNano)
				if time.Since(time.Unix(0, last)) >= downloadStallTimeout {
					atomic.StoreInt32(&stalled, 1)
					cancel()
					return
				}
			}
		}
	}()
	_, copyErr := io.Copy(cw, io.LimitReader(resp.Body, maxDownloadBytes+1))
	close(stallDone)
	if atomic.LoadInt32(&stalled) == 1 {
		copyErr = errors.New("download stalled: no progress for 5 minutes")
	}
	if copyErr == nil && cw.done > maxDownloadBytes {
		copyErr = errors.New("download too large")
	}
	closeErr := f.Close()
	if copyErr != nil {
		os.Remove(part)
		fail(copyErr, cw.done, resp.ContentLength)
		return
	}
	if closeErr != nil {
		os.Remove(part)
		fail(closeErr, cw.done, resp.ContentLength)
		return
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if expectSHA != "" && sum != expectSHA {
		os.Remove(part)
		fail(fmt.Errorf("sha256 mismatch: got %s want %s", sum, expectSHA), cw.done, resp.ContentLength)
		return
	}
	if !remoteIsEnabled() {
		os.Remove(part)
		fail(errors.New("remote control paused by customer"), cw.done, resp.ContentLength)
		return
	}
	if exePath, err := os.Executable(); err == nil {
		if err := validateDownloadDestResolved(dest, filepath.Dir(exePath), exePath); err != nil {
			os.Remove(part)
			fail(err, cw.done, resp.ContentLength)
			return
		}
	}
	if err := renameDownloadPart(part, dest); err != nil {
		os.Remove(part)
		fail(err, cw.done, resp.ContentLength)
		return
	}
	setDownloadGen(gen, downloadState{State: "done", URL: sanitizeDownloadURL(url), Path: dest,
		Downloaded: cw.done, Total: cw.done, Percent: 100, SHA256: sum})
	addOp("文件下载完成：" + filepath.Base(dest))
}
