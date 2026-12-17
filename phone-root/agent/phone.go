package main

import (
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// 刷机工具查找顺序：exe 同目录 tools/ -> 系统 PATH
func findTool(name string) string {
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if exe, err := os.Executable(); err == nil {
		p := filepath.Join(filepath.Dir(exe), "tools", name)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	return ""
}

func runTool(tool string, args ...string) string {
	if tool == "" {
		return "(tool not found)"
	}
	cmd := exec.Command(tool, args...)
	done := make(chan string, 1)
	go func() {
		out, err := cmd.CombinedOutput()
		s := strings.TrimSpace(string(out))
		if err != nil && s == "" {
			s = err.Error()
		}
		done <- s
	}()
	select {
	case s := <-done:
		return s
	case <-time.After(20 * time.Second):
		cmd.Process.Kill()
		return "(timeout)"
	}
}

func handlePhoneStatus(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Agent-Token") != token {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	adb, fb := findTool("adb"), findTool("fastboot")
	writeJSON(w, map[string]any{
		"adb_found": adb != "", "fastboot_found": fb != "",
		"adb_devices":      runTool(adb, "devices"),
		"fastboot_devices": runTool(fb, "devices"),
		"version":          version,
	})
}

// 检测手机型号/版本/解锁状态，刷机前必须先跑这个
func handlePhoneDetect(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Agent-Token") != token {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	adb := findTool("adb")
	props := map[string]string{}
	for _, k := range []string{
		"ro.product.model", "ro.product.device", "ro.product.brand",
		"ro.build.version.release", "ro.build.version.sdk",
		"ro.build.display.id", "ro.build.fingerprint",
		"ro.boot.flash.locked", "ro.boot.verifiedbootstate",
		"ro.build.slot_suffix",
	} {
		props[k] = runTool(adb, "shell", "getprop", k)
	}
	writeJSON(w, map[string]any{"props": props, "adb_devices": runTool(adb, "devices")})
}

// 弹窗指令：Muse 远程推送，客户电脑界面弹出，客户点确认后 Muse 能查到
var (
	instructMu      sync.Mutex
	instructID      int
	instructTitle   string
	instructBody    string
	instructConfirm string
	instructAcked   bool
)

func handleInstruct(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Agent-Token") != token {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var req struct {
		Title   string `json:"title"`
		Body    string `json:"body"`
		Confirm string `json:"confirm"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Body == "" {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if req.Title == "" {
		req.Title = "请按下面操作"
	}
	if req.Confirm == "" {
		req.Confirm = "我已完成"
	}
	instructMu.Lock()
	instructID++
	instructTitle, instructBody, instructConfirm = req.Title, req.Body, req.Confirm
	instructAcked = false
	id := instructID
	instructMu.Unlock()
	writeJSON(w, map[string]any{"ok": true, "id": id})
}

func handleInstructStatus(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Agent-Token") != token {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	instructMu.Lock()
	defer instructMu.Unlock()
	writeJSON(w, map[string]any{"id": instructID, "acked": instructAcked})
}
