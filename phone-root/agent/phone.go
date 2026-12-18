package main

import (
	"context"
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
		d := filepath.Dir(exe)
		for _, p := range []string{
			filepath.Join(d, "tools", name),
			filepath.Join(d, "platform-tools", name),
			filepath.Join(d, name),
		} {
			if _, err := os.Stat(p); err == nil {
				return p
			}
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
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, tool, args...).CombinedOutput()
	if ctx.Err() == context.DeadlineExceeded {
		return "(timeout)"
	}
	s := strings.TrimSpace(string(out))
	if err != nil && s == "" {
		s = err.Error()
	}
	return s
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
	if adb == "" {
		writeJSON(w, map[string]any{"error": "adb not found", "adb_found": false, "fastboot_found": findTool("fastboot") != ""})
		return
	}
	devices := runTool(adb, "devices")
	state := "none"
	for _, line := range strings.Split(devices, "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && f[0] != "List" {
			state = f[1] // device / unauthorized / offline
		}
	}
	if state != "device" {
		writeJSON(w, map[string]any{"adb_state": state, "adb_devices": devices, "props": map[string]string{}})
		return
	}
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
	writeJSON(w, map[string]any{"adb_state": state, "props": props, "adb_devices": devices})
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

// checkTools runs at startup so the customer sees missing adb/fastboot
// in the UI immediately instead of failing mid-flash.
func checkTools() {
	var missing []string
	if findTool("adb") == "" {
		missing = append(missing, "adb")
	}
	if findTool("fastboot") == "" {
		missing = append(missing, "fastboot")
	}
	if len(missing) > 0 {
		uiToolsWarning = "缺少刷机工具：" + strings.Join(missing, "、") +
			"。请确认 tools 文件夹和本程序放在同一个目录里，然后关闭程序重新打开。也可以先把配对码发给客服。"
	}
}
