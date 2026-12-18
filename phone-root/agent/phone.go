package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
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

// parseDeviceList 解析 adb/fastboot devices 输出，过滤 daemon 提示行（* 开头）。
func parseDeviceList(out string) []map[string]string {
	list := []map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(strings.TrimSpace(line))
		if len(f) < 2 || f[0] == "List" || strings.HasPrefix(f[0], "*") {
			continue
		}
		list = append(list, map[string]string{"serial": f[0], "state": f[1]})
	}
	return list
}

func handlePhoneStatus(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Agent-Token") != token {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !guardRemote(w, "查看手机连接状态") {
		return
	}
	adb, fb := findTool("adb"), findTool("fastboot")
	adbOut, fbOut := runTool(adb, "devices"), runTool(fb, "devices")
	fbList := parseDeviceList(fbOut)
	resp := map[string]any{
		"adb_found": adb != "", "fastboot_found": fb != "",
		"adb_devices": adbOut, "adb_device_list": parseDeviceList(adbOut),
		"fastboot_devices": fbOut, "fastboot_device_list": fbList,
		"version": version,
	}
	// 手机在 fastboot 模式时补关键信息，刷机前核对型号/解锁/槽位
	if len(fbList) > 1 {
		// 多台 fastboot 设备：拒绝盲操作，让客服确认只留一台
		resp["fastboot_state"] = "multiple"
	} else if fb != "" && len(fbList) == 1 {
		resp["fastboot_state"] = "single"
		resp["fastboot_serial"] = fbList[0]["serial"]
		info := map[string]string{}
		for _, k := range []string{"product", "unlocked", "current-slot", "is-userspace"} {
			out := runTool(fb, "-s", fbList[0]["serial"], "getvar", k)
			info[k] = out
			for _, line := range strings.Split(out, "\n") {
				if strings.HasPrefix(line, k+":") {
					info[k] = strings.TrimSpace(strings.TrimPrefix(line, k+":"))
				}
			}
		}
		resp["fastboot_info"] = info
	}
	writeJSON(w, resp)
}

// 检测手机型号/版本/解锁状态，刷机前必须先跑这个
func handlePhoneDetect(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Agent-Token") != token {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !guardRemote(w, "检测手机型号和版本") {
		return
	}
	adb := findTool("adb")
	if adb == "" {
		writeJSON(w, map[string]any{"error": "adb not found", "adb_found": false, "fastboot_found": findTool("fastboot") != ""})
		return
	}
	devices := runTool(adb, "devices")
	list := parseDeviceList(devices)
	var ready []string
	state := "none"
	for _, dev := range list {
		if dev["state"] == "device" {
			ready = append(ready, dev["serial"])
		} else if state == "none" {
			state = dev["state"] // unauthorized / offline
		}
	}
	if len(ready) > 1 {
		// 多台手机同时连接：不猜，返回列表让客服确认只留一台
		writeJSON(w, map[string]any{"adb_state": "multiple", "adb_devices": devices, "adb_device_list": list, "props": map[string]string{}})
		return
	}
	if len(ready) == 0 {
		writeJSON(w, map[string]any{"adb_state": state, "adb_devices": devices, "adb_device_list": list, "props": map[string]string{}})
		return
	}
	serial := ready[0]
	state = "device"
	props := map[string]string{}
	for _, k := range []string{
		"ro.product.model", "ro.product.device", "ro.product.brand",
		"ro.build.version.release", "ro.build.version.sdk",
		"ro.build.display.id", "ro.build.fingerprint",
		"ro.boot.flash.locked", "ro.boot.verifiedbootstate",
		"ro.build.slot_suffix",
		"ro.build.ab_update", "ro.build.version.incremental",
		"sys.oem_unlock_allowed", "ro.boot.vbmeta.device_state",
		"ro.boot.dynamic_partitions", "ro.product.vendor.device",
	} {
		props[k] = runTool(adb, "-s", serial, "shell", "getprop", k)
	}
	writeJSON(w, map[string]any{"adb_state": state, "serial": serial, "props": props, "adb_devices": devices, "adb_device_list": list})
}

// 弹窗指令：Muse 远程推送，客户电脑界面弹出，客户点确认后 Muse 能查到
var (
	instructMu      sync.Mutex
	instructID      int
	instructTitle   string
	instructBody    string
	instructConfirm string
	instructAcked   bool
	instructDanger  bool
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
		Danger  bool   `json:"danger"`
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
	if !guardRemote(w, "推送弹窗："+req.Title) {
		return
	}
	instructMu.Lock()
	instructID++
	instructTitle, instructBody, instructConfirm, instructDanger = req.Title, req.Body, req.Confirm, req.Danger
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
		setUIToolsWarning("缺少刷机工具：" + strings.Join(missing, "、") +
			"。请确认 tools 文件夹和本程序放在同一个目录里，然后关闭程序重新打开。也可以先把配对码发给客服。")
	}
}

// handleBackupVerify 校验原厂分区备份完整性：backup 目录下 boot/init_boot/vbmeta
// 必须存在且大小>0，返回 SHA256 清单，刷机前客服核对后才允许刷入。
// 可选参数 dir（JSON body 或 ?dir=）指定备份目录，默认 exe 同目录 backup/ 或当前目录 backup/。
func handleBackupVerify(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Agent-Token") != token {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !guardRemote(w, "校验原厂分区备份") {
		return
	}
	dir := r.URL.Query().Get("dir")
	if dir == "" && r.Body != nil {
		var req struct {
			Dir string `json:"dir"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		dir = req.Dir
	}
	if dir == "" {
		if exe, err := os.Executable(); err == nil {
			dir = filepath.Join(filepath.Dir(exe), "backup")
		}
		if _, err := os.Stat(dir); err != nil {
			if cwd, err := os.Getwd(); err == nil {
				dir = filepath.Join(cwd, "backup")
			}
		}
	} else if !filepath.IsAbs(dir) {
		if exe, err := os.Executable(); err == nil {
			dir = filepath.Join(filepath.Dir(exe), dir)
		}
	}
	want := map[string]bool{"boot": true, "init_boot": true, "vbmeta": true}
	files := map[string]any{}
	filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		name := strings.ToLower(info.Name())
		name = strings.TrimSuffix(name, ".img")
		if !want[name] {
			return nil
		}
		// 同名多个候选时保留最大的那个
		if prev, ok := files[name].(map[string]any); ok && prev["size"].(int64) >= info.Size() {
			return nil
		}
		sum := ""
		if f, err := os.Open(path); err == nil {
			h := sha256.New()
			io.Copy(h, f)
			f.Close()
			sum = hex.EncodeToString(h.Sum(nil))
		}
		files[name] = map[string]any{"path": path, "size": info.Size(), "sha256": sum}
		return nil
	})
	missing := []string{}
	for name := range want {
		f, ok := files[name].(map[string]any)
		if !ok || f["size"].(int64) <= 0 || f["sha256"] == "" {
			missing = append(missing, name)
		}
	}
	writeJSON(w, map[string]any{
		"ok": len(missing) == 0, "dir": dir, "files": files, "missing": missing,
	})
}
