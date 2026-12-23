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
	"path/filepath"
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
var downloadFreeBytes = func(dir string) (int64, bool) {
	_, free, ok := diskSpace(dir)
	return free, ok
}

func isCGNAT(ip net.IP) bool {
	_, n, _ := net.ParseCIDR("100.64.0.0/10")
	return n.Contains(ip)
}

// isPublicIP 判断 IP 是否为可下载的公网地址：私网/CGNAT/回环/
// 链路本地/组播/未指定一律拒绝，防下载接口被当 SSRF 打内网服务。
func isPublicIP(ip net.IP) bool {
	return ip != nil && !ip.IsPrivate() && !isCGNAT(ip) && !ip.IsLoopback() &&
		!ip.IsLinkLocalUnicast() && !ip.IsLinkLocalMulticast() &&
		!ip.IsMulticast() && !ip.IsUnspecified()
}

// validateDownloadHost 校验 URL 主机字面量：IP 字面量必须公网，
// localhost 拒绝。域名在此不解析（解析+校验在拨号时做，见
// safeDialContext，避免校验时与连接时解析结果不一致的 DNS 重绑定）。
func validateDownloadHost(host string) error {
	if host == "" {
		return errors.New("url host required")
	}
	if strings.EqualFold(host, "localhost") || strings.HasSuffix(strings.ToLower(host), ".localhost") {
		return errors.New("localhost download host not allowed")
	}
	if ip := net.ParseIP(host); ip != nil && !isPublicIP(ip) {
		return errors.New("private/loopback download host not allowed")
	}
	return nil
}

func validateDownloadURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return errors.New("only https url allowed")
	}
	if u.User != nil {
		return errors.New("url with embedded credentials not allowed")
	}
	return validateDownloadHost(u.Hostname())
}

// safeDialContext 先解析域名、逐个校验解析出的 IP 必须公网，再直连
// 校验过的 IP。只校验 URL 字面量挡不住“域名解析到 192.168.x”的
// DNS 重绑定 SSRF；直连已校验 IP 后 TLS 仍按 URL 主机名校验证书
// （Transport 用 URL host 做 ServerName，与拨号地址无关）。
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
			continue // 解析结果含私网地址时跳过该地址，绝不拨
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

// safeHTTPClient 下载专用客户端：防 SSRF 拨号、重定向逐跳校验、
// 不走环境代理（代理会绕过拨号校验）、TLS 最低 1.2、响应头超时。
// allowHTTP 仅 Debian 镜像下载使用（SHA256 钉死内容、danger 确认过，
// 国内镜像可能只有 http）；初始为 https 时重定向不许降级到 http。
func safeHTTPClient(allowHTTP bool, initialScheme string) *http.Client {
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
			if req.URL.User != nil {
				return errors.New("redirect to url with embedded credentials not allowed")
			}
			switch req.URL.Scheme {
			case "https":
			case "http":
				if !allowHTTP || initialScheme == "https" {
					return errors.New("redirect to http not allowed")
				}
			default:
				return errors.New("redirect scheme not allowed")
			}
			return validateDownloadHost(req.URL.Hostname())
		},
	}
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
	// 状态文件黑名单（任意目录层级同名都拦，防预置）：下载落盘
	// 不能覆盖、也不能预置 agent 状态/机密/审计文件——预置
	// identity.key/chat.json 等会在 agent 读状态时被当真状态
	// 采用（身份劫持/成员令牌哈希替换），预置审计日志能伪造
	// 审计记录，预置 preseed/Debian 状态能骗 staged 校验。
	base := strings.ToLower(filepath.Base(dest))
	switch base {
	case "token", "tailscale.json", "ui-token", "agent.lock",
		"setup-code.txt", "hostname", "identity.key", "chat.json", "chat.json.bak",
		"tailscaled.state", "hc2.txt",
		"exec-audit.log", "exec-audit.log.1", "danger-audit.log",
		"agent.log", "debian-install-state.json", "preseed.cfg",
		"preseed.cfg.part", "cleanup-preseed.ps1", "activation.txt":
		return errors.New("path must not overwrite agent state")
	}
	if strings.HasPrefix(base, ".preseed-") {
		return errors.New("path must not overwrite agent state")
	}
	// 状态子目录整棵不许落盘：tsnet 身份状态、Debian 安装
	// 工作目录（含 preseed 机密）都不能被下载文件预置/覆盖。
	for _, comp := range strings.Split(filepath.ToSlash(rel), "/") {
		if lc := strings.ToLower(comp); lc == "tsnet" || lc == "debian-install" {
			return errors.New("path must not overwrite agent state")
		}
	}
	// 符号链接落盘面：dest 本身是链接、或任一已存在父目录是链接
	// 指向 exe 目录外时，词法路径在目录内、真实落盘却在目录外
	// （可覆盖任意文件），必须拒绝。父目录尚不存在的部分逐级上溯
	// 到最近已存在祖先解析真实路径后再查包含关系。
	if fi, err := os.Lstat(dest); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return errors.New("path must not be a symlink")
	}
	realExeDir, err := filepath.EvalSymlinks(exeDir)
	if err != nil {
		realExeDir = filepath.Clean(exeDir)
	}
	ancestor := filepath.Dir(dest)
	suffix := []string{filepath.Base(dest)}
	for {
		if real, err := filepath.EvalSymlinks(ancestor); err == nil {
			realDest := filepath.Join(append([]string{real}, suffix...)...)
			rel, err := filepath.Rel(realExeDir, realDest)
			if err != nil || rel == "." || rel == ".." ||
				strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return errors.New("path must be inside exe directory (symlink escape)")
			}
			if exePath != "" {
				if realExe, err := filepath.EvalSymlinks(exePath); err == nil && realDest == realExe {
					return errors.New("path must not overwrite exe")
				}
			}
			break
		}
		parent := filepath.Dir(ancestor)
		if parent == ancestor {
			break
		}
		suffix = append([]string{filepath.Base(ancestor)}, suffix...)
		ancestor = parent
	}
	return nil
}

// createPartFile 独占创建 .part 临时文件：残留 .part（上次崩溃）先
// 清掉，但若它是符号链接只删链接本身、绝不跟随写入目标；O_EXCL
// 保证不会写进别人预置的文件。
func createPartFile(part string) (*os.File, error) {
	if fi, err := os.Lstat(part); err == nil {
		if fi.IsDir() {
			return nil, fmt.Errorf("part path is a directory: %s", part)
		}
		if err := os.Remove(part); err != nil {
			return nil, err
		}
	}
	return os.OpenFile(part, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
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

func handleDownloadStatus(w http.ResponseWriter, r *http.Request) {
	if !tokenOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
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
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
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
	paused := !remoteIsEnabled()
	if paused {
		// 暂停发生在 guardRemote 检查之后、注册之前：暂停的取消
		// 没赶上本次注册，必须自取消，绝不在暂停状态下启动下载。
		downloadCancelReason = "paused"
	}
	downloadMu.Unlock()
	if paused {
		cancel()
	}
	go runDownload(ctx, cancel, gen, req.URL, req.SHA256, dest)
	writeJSON(w, map[string]any{"ok": true, "download": downloadStatus()})
}

type countingWriter struct {
	w      io.Writer
	total  int64 // 预期总大小，<=0 表示未知
	done   atomic.Int64
	gen    int64
	last   time.Time
	cancel context.CancelFunc
	// dir 非空时下载中定期复查磁盘预留（大小未知或他人同时写盘时，
	// 预检通过也可能中途跌破 512MB 预留，必须中止防写满系统盘）。
	dir               string
	lastSpaceCheck    time.Time
	bytesAtSpaceCheck int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	if !remoteIsEnabled() {
		cancelDownloadByPause()
		return 0, errors.New("remote control paused by customer")
	}
	n, err := c.w.Write(p)
	done := c.done.Add(int64(n))
	if err == nil && c.dir != "" &&
		(done-c.bytesAtSpaceCheck >= 256<<20 || time.Since(c.lastSpaceCheck) >= 30*time.Second) {
		c.bytesAtSpaceCheck = done
		c.lastSpaceCheck = time.Now()
		if serr := checkDownloadSpace(c.dir, 0); serr != nil {
			return n, serr
		}
	}
	if time.Since(c.last) > 500*time.Millisecond {
		c.last = time.Now()
		downloadMu.Lock()
		// 代际校验：旧下载的进度绝不能串写到新下载的状态上。
		if downloadGen == c.gen && downloadSt.State == "running" {
			downloadSt.Downloaded = done
			if c.total > 0 {
				pct := int(done * 100 / c.total)
				if pct > 100 {
					pct = 100
				}
				downloadSt.Percent = pct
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
		if downloadGen != gen {
			downloadMu.Unlock()
			return // 已有新下载接管状态，旧 goroutine 不得串写
		}
		reason := downloadCancelReason
		downloadMu.Unlock()
		if reason == "paused" || !remoteIsEnabled() {
			setDownload(downloadState{State: "cancelled", URL: sanitizeDownloadURL(url), Path: dest, Downloaded: written, Total: total, Error: "已由您暂停并取消下载"})
			addOp("已暂停取消下载：" + filepath.Base(dest))
			return
		}
		if reason == "cancelled" {
			setDownload(downloadState{State: "cancelled", URL: sanitizeDownloadURL(url), Path: dest, Downloaded: written, Total: total, Error: "客服已取消下载"})
			addOp("已取消文件下载：" + filepath.Base(dest))
			return
		}
		setDownload(downloadState{State: "error", URL: sanitizeDownloadURL(url), Path: dest, Downloaded: written, Total: total, Error: err.Error()})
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
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		fail(err, 0, 0)
		return
	}
	client := safeHTTPClient(false, "https")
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
	total := resp.ContentLength
	if total < 0 {
		total = 0 // 未知大小统一报 0，不把 -1 漏给界面/调用方
	}
	if resp.ContentLength > maxDownloadBytes {
		fail(errors.New("download too large"), 0, total)
		return
	}
	if err := checkDownloadSpace(filepath.Dir(dest), resp.ContentLength); err != nil {
		fail(err, 0, total)
		return
	}
	part := dest + ".part-" + randHex(6)
	f, err := createPartFile(part)
	if err != nil {
		fail(err, 0, total)
		return
	}
	h := sha256.New()
	cw := &countingWriter{w: io.MultiWriter(f, h), total: total, gen: gen, cancel: cancel,
		dir: filepath.Dir(dest), lastSpaceCheck: time.Now()}
	downloadMu.Lock()
	if downloadGen == gen {
		downloadSt.Total = total
	}
	downloadMu.Unlock()
	// 停滞看门狗：连接挂住但不传数据时，2 小时总超时太久；
	// 连续 5 分钟无新数据即取消，避免下载槽被僵尸连接长期占用。
	stallDone := make(chan struct{})
	var stalled atomic.Bool
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		lastDone := int64(-1)
		lastProgress := time.Now()
		for {
			select {
			case <-stallDone:
				return
			case now := <-ticker.C:
				if d := cw.done.Load(); d != lastDone {
					lastDone, lastProgress = d, now
				} else if now.Sub(lastProgress) > 5*time.Minute {
					stalled.Store(true)
					cancel()
					return
				}
			}
		}
	}()
	_, copyErr := io.Copy(cw, io.LimitReader(resp.Body, maxDownloadBytes+1))
	close(stallDone)
	doneBytes := cw.done.Load()
	if stalled.Load() {
		copyErr = errors.New("download stalled: no progress for 5 minutes")
	} else if copyErr == nil && doneBytes > maxDownloadBytes {
		copyErr = errors.New("download too large")
	}
	closeErr := f.Close()
	if copyErr != nil {
		os.Remove(part)
		fail(copyErr, doneBytes, total)
		return
	}
	if closeErr != nil {
		os.Remove(part)
		fail(closeErr, doneBytes, total)
		return
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if expectSHA != "" && sum != expectSHA {
		os.Remove(part)
		fail(fmt.Errorf("sha256 mismatch: got %s want %s", sum, expectSHA), doneBytes, total)
		return
	}
	if !remoteIsEnabled() {
		os.Remove(part)
		fail(errors.New("remote control paused by customer"), doneBytes, total)
		return
	}
	// 落盘前复检落盘面：下载期间父目录被换成符号链接时，
	// rename 会跟随链接把文件落到 exe 目录外，必须拦下。
	if exePath, err := os.Executable(); err == nil {
		if err := validateDownloadDest(dest, filepath.Dir(exePath), exePath); err != nil {
			os.Remove(part)
			fail(err, doneBytes, total)
			return
		}
	}
	if err := renameDownloadPart(part, dest); err != nil {
		os.Remove(part)
		fail(err, doneBytes, total)
		return
	}
	downloadMu.Lock()
	if downloadGen == gen {
		downloadSt = downloadState{State: "done", URL: sanitizeDownloadURL(url), Path: dest,
			Downloaded: doneBytes, Total: doneBytes, Percent: 100, SHA256: sum}
	}
	downloadMu.Unlock()
	addOp("文件下载完成：" + filepath.Base(dest))
}
