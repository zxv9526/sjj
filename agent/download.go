package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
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
)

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
	if r.Header.Get("X-Agent-Token") != token {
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
	if r.Header.Get("X-Agent-Token") != token {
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
	if r.Header.Get("X-Agent-Token") != token {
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
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.URL == "" {
		http.Error(w, "bad request: url required", http.StatusBadRequest)
		return
	}
	if !strings.HasPrefix(req.URL, "http://") && !strings.HasPrefix(req.URL, "https://") {
		http.Error(w, "bad request: only http/https url", http.StatusBadRequest)
		return
	}
	if req.SHA256 == "" {
		req.SHA256 = req.AltSHA
	}
	req.SHA256 = strings.ToLower(strings.TrimSpace(req.SHA256))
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
	if !filepath.IsAbs(dest) {
		if exe, err := os.Executable(); err == nil {
			dest = filepath.Join(filepath.Dir(exe), dest)
		}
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
	downloadSt = downloadState{State: "running", URL: req.URL, Path: dest}
	downloadMu.Unlock()
	go runDownload(ctx, cancel, req.URL, req.SHA256, dest)
	writeJSON(w, map[string]any{"ok": true, "download": downloadStatus()})
}

type countingWriter struct {
	w      io.Writer
	total  int64 // 预期总大小，<=0 表示未知
	done   int64
	last   time.Time
	cancel context.CancelFunc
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
		downloadSt.Downloaded = c.done
		if c.total > 0 {
			downloadSt.Percent = int(c.done * 100 / c.total)
		}
		downloadMu.Unlock()
	}
	return n, err
}

func runDownload(ctx context.Context, cancel context.CancelFunc, url, expectSHA, dest string) {
	defer func() {
		cancel()
		downloadMu.Lock()
		downloadCancel = nil
		downloadCancelReason = ""
		downloadMu.Unlock()
	}()
	fail := func(err error, written, total int64) {
		downloadMu.Lock()
		reason := downloadCancelReason
		downloadMu.Unlock()
		if reason == "paused" || !remoteIsEnabled() {
			setDownload(downloadState{State: "cancelled", URL: url, Path: dest, Downloaded: written, Total: total, Error: "已由您暂停并取消下载"})
			addOp("已暂停取消下载：" + filepath.Base(dest))
			return
		}
		if reason == "cancelled" {
			setDownload(downloadState{State: "cancelled", URL: url, Path: dest, Downloaded: written, Total: total, Error: "客服已取消下载"})
			addOp("已取消文件下载：" + filepath.Base(dest))
			return
		}
		setDownload(downloadState{State: "error", URL: url, Path: dest, Downloaded: written, Total: total, Error: err.Error()})
		addOp("文件下载失败：" + filepath.Base(dest))
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		fail(err, 0, 0)
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		fail(err, 0, 0)
		return
	}
	client := &http.Client{}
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
	part := dest + ".part"
	f, err := os.Create(part)
	if err != nil {
		fail(err, 0, resp.ContentLength)
		return
	}
	h := sha256.New()
	cw := &countingWriter{w: io.MultiWriter(f, h), total: resp.ContentLength, cancel: cancel}
	downloadMu.Lock()
	downloadSt.Total = resp.ContentLength
	downloadMu.Unlock()
	_, copyErr := io.Copy(cw, resp.Body)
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
	if err := os.Rename(part, dest); err != nil {
		os.Remove(part)
		fail(err, cw.done, resp.ContentLength)
		return
	}
	setDownload(downloadState{State: "done", URL: url, Path: dest,
		Downloaded: cw.done, Total: cw.done, Percent: 100, SHA256: sum})
	addOp("文件下载完成：" + filepath.Base(dest))
}
