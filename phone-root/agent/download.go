package main

import (
	"context"
	"crypto/sha256"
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
	"regexp"
	"strings"
	"sync"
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

func isCGNAT(ip net.IP) bool {
	_, n, _ := net.ParseCIDR("100.64.0.0/10")
	return n.Contains(ip)
}

func validateDownloadURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return errors.New("only https url allowed")
	}
	if u.User != nil {
		return errors.New("download url must not contain credentials")
	}
	host := strings.ToLower(u.Hostname())
	if ip := net.ParseIP(host); ip != nil && (ip.IsPrivate() || isCGNAT(ip) || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() || ip.IsMulticast()) {
		return errors.New("private/loopback download host not allowed")
	}
	// 内网/组网域名直接拒绝（DNS 解析到私网的公网域名靠证书校验兜底，
	// 令牌持有者本有 exec，这里防的是下载接口被当内网探针）。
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
	first := strings.ToLower(strings.Split(rel, string(filepath.Separator))[0])
	if first == "tools" || first == "platform-tools" {
		return errors.New("path must not overwrite bundled tools")
	}
	return nil
}

// validateDownloadDestResolved 解析父目录符号链接后再查一遍边界，
// 防 exe 目录内的链接把下载写到目录外。父目录不存在时向上找已存在的祖先。
func validateDownloadDestResolved(dest, exeDir, exePath string) error {
	if err := validateDownloadDestResolved(dest, exeDir, exePath); err != nil {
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
}

func (c *countingWriter) Write(p []byte) (int, error) {
	if !remoteIsEnabled() {
		cancelDownloadByPause()
		return 0, errors.New("remote control paused by customer")
	}
	n, err := c.w.Write(p)
	c.done += int64(n)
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
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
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
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{Timeout: 15 * time.Second}).DialContext
	transport.TLSHandshakeTimeout = 15 * time.Second
	transport.ResponseHeaderTimeout = 60 * time.Second
	client := &http.Client{Transport: transport, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		return validateDownloadURL(req.URL.String())
	}}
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
	// 随机后缀 + O_EXCL：预置的 .part 符号链接不能把下载引到别处覆盖文件。
	part := dest + ".part-" + randHex(6)
	f, err := os.OpenFile(part, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		fail(err, 0, resp.ContentLength)
		return
	}
	h := sha256.New()
	cw := &countingWriter{w: io.MultiWriter(f, h), total: resp.ContentLength, cancel: cancel, gen: gen}
	downloadMu.Lock()
	if downloadGen == gen {
		downloadSt.Total = resp.ContentLength
	}
	downloadMu.Unlock()
	_, copyErr := io.Copy(cw, io.LimitReader(resp.Body, maxDownloadBytes+1))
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
	if err := os.Rename(part, dest); err != nil {
		os.Remove(part)
		fail(err, cw.done, resp.ContentLength)
		return
	}
	setDownloadGen(gen, downloadState{State: "done", URL: sanitizeDownloadURL(url), Path: dest,
		Downloaded: cw.done, Total: cw.done, Percent: 100, SHA256: sum})
	addOp("文件下载完成：" + filepath.Base(dest))
}
