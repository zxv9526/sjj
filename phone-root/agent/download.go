package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	State      string `json:"state"` // idle / running / done / error
	URL        string `json:"url,omitempty"`
	Path       string `json:"path,omitempty"`
	Downloaded int64  `json:"downloaded"`
	Total      int64  `json:"total"`
	Percent    int    `json:"percent"`
	SHA256     string `json:"sha256,omitempty"`
	Error      string `json:"error,omitempty"`
}

var (
	downloadMu sync.Mutex
	downloadSt = downloadState{State: "idle"}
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
	if !guardRemote(w, "下载文件到 "+filepath.Base(dest)) {
		return
	}
	downloadMu.Lock()
	if downloadSt.State == "running" {
		downloadMu.Unlock()
		writeJSON(w, map[string]any{"ok": false, "error": "another download is running", "download": downloadStatus()})
		return
	}
	downloadSt = downloadState{State: "running", URL: req.URL, Path: dest}
	downloadMu.Unlock()
	go runDownload(req.URL, req.SHA256, dest)
	writeJSON(w, map[string]any{"ok": true, "download": downloadStatus()})
}

type countingWriter struct {
	w     io.Writer
	total int64 // 预期总大小，<=0 表示未知
	done  int64
	last  time.Time
}

func (c *countingWriter) Write(p []byte) (int, error) {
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

func runDownload(url, expectSHA, dest string) {
	fail := func(err error) {
		setDownload(downloadState{State: "error", URL: url, Path: dest, Error: err.Error()})
		addOp("文件下载失败：" + filepath.Base(dest))
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		fail(err)
		return
	}
	client := &http.Client{Timeout: 2 * time.Hour}
	resp, err := client.Get(url)
	if err != nil {
		fail(err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fail(fmt.Errorf("http status %d", resp.StatusCode))
		return
	}
	part := dest + ".part"
	f, err := os.Create(part)
	if err != nil {
		fail(err)
		return
	}
	h := sha256.New()
	cw := &countingWriter{w: io.MultiWriter(f, h), total: resp.ContentLength}
	downloadMu.Lock()
	downloadSt.Total = resp.ContentLength
	downloadMu.Unlock()
	_, copyErr := io.Copy(cw, resp.Body)
	closeErr := f.Close()
	if copyErr != nil {
		os.Remove(part)
		fail(copyErr)
		return
	}
	if closeErr != nil {
		os.Remove(part)
		fail(closeErr)
		return
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if expectSHA != "" && sum != expectSHA {
		os.Remove(part)
		fail(fmt.Errorf("sha256 mismatch: got %s want %s", sum, expectSHA))
		return
	}
	if err := os.Rename(part, dest); err != nil {
		fail(err)
		return
	}
	setDownload(downloadState{State: "done", URL: url, Path: dest,
		Downloaded: cw.done, Total: cw.done, Percent: 100, SHA256: sum})
	addOp("文件下载完成：" + filepath.Base(dest))
}
