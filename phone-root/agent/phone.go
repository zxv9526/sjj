package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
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
	return runToolTimeout(20*time.Second, tool, args...)
}

func runToolTimeout(timeout time.Duration, tool string, args ...string) string {
	if tool == "" {
		return "(tool not found)"
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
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
	if !tokenOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !guardRemote(w, "查看手机连接状态") {
		return
	}
	defer beginRemoteOp()()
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
				// 高通/小米/一加等机型返回带 "(bootloader) " 前缀，先去掉再匹配
				line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "(bootloader)"))
				if strings.HasPrefix(line, k+":") {
					info[k] = strings.TrimSpace(strings.TrimPrefix(line, k+":"))
				}
			}
		}
		resp["fastboot_info"] = info
		// 部分机型 getvar unlocked 无结果，oem device-info 原始输出作辅助判断
		resp["oem_device_info"] = runTool(fb, "-s", fbList[0]["serial"], "oem", "device-info")
	}
	writeJSON(w, resp)
}

// 检测手机型号/版本/解锁状态，刷机前必须先跑这个
func handlePhoneDetect(w http.ResponseWriter, r *http.Request) {
	if !tokenOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !guardRemote(w, "检测手机型号和版本") {
		return
	}
	defer beginRemoteOp()()
	adb := findTool("adb")
	if adb == "" {
		updateFlashStage("detect", "blocked", "电脑缺少 adb 工具")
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
		updateFlashStage("detect", "blocked", "检测到多台设备，请只留一台手机")
		writeJSON(w, map[string]any{"adb_state": "multiple", "adb_devices": devices, "adb_device_list": list, "props": map[string]string{}})
		return
	}
	if len(ready) == 0 {
		updateFlashStage("detect", "blocked", "等待连接手机或授权 USB 调试（"+state+"）")
		writeJSON(w, map[string]any{"adb_state": state, "adb_devices": devices, "adb_device_list": list, "props": map[string]string{}})
		return
	}
	serial := ready[0]
	backupBindMu.Lock()
	if lastDetectSerial != "" && lastDetectSerial != serial {
		backupBind = nil
		flashMu.Lock()
		flashSt.BackupVerified = false
		flashMu.Unlock()
	}
	lastDetectSerial = serial
	backupBindMu.Unlock()
	state = "device"
	allProps := parseBulkGetprop(runTool(adb, "-s", serial, "shell", "getprop"))
	props := map[string]string{}
	for _, k := range []string{
		"ro.product.model", "ro.product.device", "ro.product.brand",
		"ro.build.version.release", "ro.build.version.sdk",
		"ro.build.display.id", "ro.build.fingerprint",
		"ro.boot.flash.locked", "ro.boot.verifiedbootstate",
		"ro.build.slot_suffix",
		"ro.build.ab_update", "ro.build.version.incremental",
		"sys.oem_unlock_allowed", "ro.boot.vbmeta.device_state",
		"ro.boot.dynamic_partitions", "ro.product.vendor.device", "ro.crypto.state",
	} {
		if v, ok := allProps[k]; ok {
			props[k] = v
		} else {
			props[k] = runTool(adb, "-s", serial, "shell", "getprop", k)
		}
	}
	if strings.TrimSpace(props["ro.product.device"]) == "" && strings.TrimSpace(props["ro.build.fingerprint"]) == "" {
		updateFlashStage("detect", "blocked", "手机属性读取失败，请重新插拔并授权 USB 调试")
	} else {
		updateFlashStage("detect", "done", strings.TrimSpace(props["ro.product.model"]+" ("+props["ro.product.device"]+")"))
	}
	writeJSON(w, map[string]any{"adb_state": state, "serial": serial, "props": props, "adb_devices": devices, "adb_device_list": list})
}

func parseBulkGetprop(out string) map[string]string {
	m := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "[") {
			continue
		}
		sep := strings.Index(line, "]: [")
		if sep <= 1 || !strings.HasSuffix(line, "]") {
			continue
		}
		k := line[1:sep]
		v := line[sep+4 : len(line)-1]
		m[k] = v
	}
	return m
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
	if !tokenOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var req struct {
		Title   string `json:"title"`
		Body    string `json:"body"`
		Confirm string `json:"confirm"`
		Danger  bool   `json:"danger"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil || req.Body == "" {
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
	instructConsumed = false
	instructCreatedAt = time.Now()
	instructAckedAt = time.Time{}
	id := instructID
	instructMu.Unlock()
	writeJSON(w, map[string]any{"ok": true, "id": id})
}

func handleInstructStatus(w http.ResponseWriter, r *http.Request) {
	if !tokenOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	writeJSON(w, instructStatusFields())
}

// danger 确认一次一用且会过期：弹窗推送后 30 分钟内须确认，
// 确认后 10 分钟内须被消费（如 Debian 安装），消费/过期后必须重新推送确认。
const (
	dangerAckWindow     = 30 * time.Minute
	dangerConfirmWindow = 10 * time.Minute
)

var (
	instructCreatedAt time.Time
	instructAckedAt   time.Time
	instructConsumed  bool
)

// instructExpiredLocked 调用方须持有 instructMu。
func instructExpiredLocked(now time.Time) bool {
	if !instructDanger || instructID == 0 || instructConsumed {
		return instructConsumed && instructDanger
	}
	if instructAcked {
		return now.After(instructAckedAt.Add(dangerConfirmWindow))
	}
	return now.After(instructCreatedAt.Add(dangerAckWindow))
}

func instructAckedLocked(now time.Time) bool {
	return instructAcked && !instructConsumed && !instructExpiredLocked(now)
}

// ackInstruct 本地 UI 点击确认时调用；danger 过期/已消费则拒绝。
func ackInstruct(id int) (string, bool) {
	instructMu.Lock()
	defer instructMu.Unlock()
	if id <= 0 || id != instructID || instructExpiredLocked(time.Now()) {
		return instructTitle, false
	}
	if !instructAcked {
		instructAcked = true
		instructAckedAt = time.Now()
	}
	return instructTitle, true
}

// consumeDangerConfirmation 原子校验并消费一次 danger 确认，成功后不可复用。
func consumeDangerConfirmation(id int) bool {
	instructMu.Lock()
	defer instructMu.Unlock()
	now := time.Now()
	if id <= 0 || id != instructID || !instructDanger || !instructAckedLocked(now) {
		return false
	}
	instructConsumed = true
	return true
}

func instructStatusFields() map[string]any {
	instructMu.Lock()
	defer instructMu.Unlock()
	now := time.Now()
	return map[string]any{
		"id": instructID, "acked": instructAckedLocked(now),
		"danger": instructDanger, "consumed": instructConsumed,
		"expired": instructExpiredLocked(now),
	}
}

// phoneHint 给客户界面的手机连接中文提示，3 秒缓存避免频繁跑 adb/fastboot。
var (
	phoneHintMu   sync.Mutex
	phoneHintText string
	phoneHintAt   time.Time
)

func phoneHint() string {
	phoneHintMu.Lock()
	defer phoneHintMu.Unlock()
	if phoneHintText != "" && time.Since(phoneHintAt) < 3*time.Second {
		return phoneHintText
	}
	hint := computePhoneHint()
	phoneHintText, phoneHintAt = hint, time.Now()
	return hint
}

func computePhoneHint() string {
	adb, fb := findTool("adb"), findTool("fastboot")
	if adb == "" && fb == "" {
		return "缺少刷机工具，请把配对码发给客服"
	}
	if fb != "" {
		if list := parseDeviceList(runToolTimeout(3*time.Second, fb, "devices")); len(list) > 1 {
			return "检测到多台 fastboot 设备，请只保留需要刷机的手机"
		} else if len(list) == 1 {
			return "手机已处于 fastboot 模式，等待客服操作"
		}
	}
	if adb != "" {
		list := parseDeviceList(runToolTimeout(3*time.Second, adb, "devices"))
		if len(list) > 1 {
			return "检测到多台手机或模拟器，请拔掉多余设备只保留一台"
		}
		for _, dev := range list {
			switch dev["state"] {
			case "device":
				return "已检测到手机，等待客服检测"
			case "unauthorized":
				return "请在手机屏幕上点“允许 USB 调试”"
			case "offline":
				return "手机连接异常，请重新插拔数据线"
			}
		}
	}
	return "未检测到手机，请检查数据线并打开 USB 调试"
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

// handleBackupVerify 校验原厂分区备份完整性，刷机前客服核对后才允许刷入。
// 防串包：备份按 backup/<device>_<serial>/ 隔离。参数（JSON body 或 query）：
//
//	dir        备份根目录，默认 exe 同目录 backup/
//	device     设备代号、serial 序列号：限定到对应子目录
//	partitions 本次核验清单，如 ["init_boot","vbmeta"]，默认 boot/init_boot/vbmeta
//
// 无 device/serial 且根目录下有多个含镜像的子目录时拒绝混选，提示指定。
// 兼容 boot_a.img 等槽位后缀；校验魔数与最小尺寸，坏文件不放行。
func handleBackupVerify(w http.ResponseWriter, r *http.Request) {
	if !tokenOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !guardRemote(w, "校验原厂分区备份") {
		return
	}
	defer beginRemoteOp()()
	q := r.URL.Query()
	dir, device, serial := q.Get("dir"), q.Get("device"), q.Get("serial")
	var partitions []string
	if s := q.Get("partitions"); s != "" {
		partitions = strings.Split(s, ",")
	}
	if r.Body != nil {
		var req struct {
			Dir        string   `json:"dir"`
			Device     string   `json:"device"`
			Serial     string   `json:"serial"`
			Partitions []string `json:"partitions"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req) == nil {
			if dir == "" {
				dir = req.Dir
			}
			if device == "" {
				device = req.Device
			}
			if serial == "" {
				serial = req.Serial
			}
			if len(partitions) == 0 {
				partitions = req.Partitions
			}
		}
	}
	if len(partitions) == 0 {
		partitions = []string{"boot", "init_boot", "vbmeta"}
	}
	clearBackupBinding() // 任何一次新校验（含早期失败）都先作废旧结果
	for i := range partitions {
		partitions[i] = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(partitions[i])), ".img")
	}
	if err := validateBackupPartitions(partitions); err != nil {
		markBackupVerified(false, "备份校验清单不合规")
		writeJSON(w, map[string]any{"ok": false, "error": err.Error(), "partitions": partitions})
		return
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
	base := dir
	// 列出根目录下含镜像文件的子目录
	entries, _ := os.ReadDir(base)
	var subdirs []string
	for _, e := range entries {
		if e.IsDir() && dirHasImage(filepath.Join(base, e.Name())) {
			subdirs = append(subdirs, e.Name())
		}
	}
	target := base
	if device != "" || serial != "" {
		match := ""
		for _, name := range subdirs {
			lower := strings.ToLower(name)
			if serial != "" && !strings.Contains(lower, strings.ToLower(serial)) {
				continue
			}
			if device != "" && !strings.Contains(lower, strings.ToLower(device)) {
				continue
			}
			if match != "" {
				writeJSON(w, map[string]any{"ok": false, "dir": base, "subdirs": subdirs,
					"error": "multiple backup subdirectories match, specify exact dir", "files": map[string]any{}, "missing": partitions})
				return
			}
			match = name
		}
		// 根目录本身就是该机备份目录时也接受
		baseLower := strings.ToLower(filepath.Base(base))
		if match == "" && dirHasImage(base) &&
			(serial == "" || strings.Contains(baseLower, strings.ToLower(serial))) &&
			(device == "" || strings.Contains(baseLower, strings.ToLower(device))) {
			match = "."
		}
		if match == "" {
			writeJSON(w, map[string]any{"ok": false, "dir": base, "subdirs": subdirs,
				"error": "no backup subdirectory matches device/serial", "files": map[string]any{}, "missing": partitions})
			return
		}
		target = filepath.Join(base, match)
	} else if !dirHasImage(base) {
		if len(subdirs) == 1 {
			target = filepath.Join(base, subdirs[0])
		} else if len(subdirs) > 1 {
			// 多台手机备份混在一起且未指定：禁止跨目录混选，防拿旧备份救砖
			writeJSON(w, map[string]any{"ok": false, "dir": base, "subdirs": subdirs,
				"error": "multiple backup subdirectories, specify device/serial", "files": map[string]any{}, "missing": partitions})
			return
		}
	}
	// 只扫描目标目录一层，不递归，避免串到其他手机的子目录
	candidates := map[string][]string{}
	if files, err := os.ReadDir(target); err == nil {
		for _, f := range files {
			if f.IsDir() {
				continue
			}
			name := strings.TrimSuffix(strings.ToLower(f.Name()), ".img")
			for _, part := range partitions {
				if name == part || name == part+"_a" || name == part+"_b" {
					candidates[part] = append(candidates[part], filepath.Join(target, f.Name()))
				}
			}
		}
	}
	files := map[string]any{}
	missing := []string{}
	invalid := []string{}
	for _, part := range partitions {
		cands := candidates[part]
		if len(cands) == 0 {
			missing = append(missing, part)
			continue
		}
		// 优先无槽位后缀的同名文件；只有 _a/_b 两个候选时视为歧义不放行
		chosen := ""
		for _, c := range cands {
			if strings.TrimSuffix(strings.ToLower(filepath.Base(c)), ".img") == part {
				chosen = c
			}
		}
		if chosen == "" && len(cands) == 1 {
			chosen = cands[0]
		}
		if chosen == "" {
			invalid = append(invalid, part)
			files[part] = map[string]any{"valid": false, "error": "ambiguous slot images, specify dir", "candidates": cands}
			continue
		}
		entry := verifyPartitionImage(part, chosen)
		files[part] = entry
		if !entry["valid"].(bool) {
			invalid = append(invalid, part)
		}
	}
	ok := len(missing) == 0 && len(invalid) == 0
	if ok {
		hashes := map[string]string{}
		for part, e := range files {
			if m, isMap := e.(map[string]any); isMap {
				if h, isStr := m["sha256"].(string); isStr {
					hashes[part] = h
				}
			}
		}
		backupBindMu.Lock()
		backupBind = &backupBinding{Device: device, Serial: serial, Dir: target,
			Partitions: append([]string{}, partitions...), Hashes: hashes, VerifiedAt: time.Now()}
		backupBindMu.Unlock()
		markBackupVerified(true, "原厂分区校验通过（"+strings.Join(partitions, "、")+"）")
	} else {
		markBackupVerified(false, "原厂分区备份不完整")
	}
	writeJSON(w, map[string]any{
		"ok": ok, "dir": target, "base_dir": base,
		"device": device, "serial": serial, "partitions": partitions,
		"files": files, "missing": missing, "invalid": invalid,
	})
}

func dirHasImage(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".img") {
			return true
		}
	}
	return false
}

// verifyPartitionImage 校验镜像魔数与最小尺寸并算 SHA256。
func verifyPartitionImage(part, path string) map[string]any {
	entry := map[string]any{"path": path, "valid": false}
	f, err := os.Open(path)
	if err != nil {
		entry["error"] = err.Error()
		return entry
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		entry["error"] = err.Error()
		return entry
	}
	entry["size"] = st.Size()
	head := make([]byte, 8)
	n, _ := io.ReadFull(f, head)
	head = head[:n]
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		entry["error"] = err.Error()
		return entry
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		entry["error"] = err.Error()
		return entry
	}
	entry["sha256"] = hex.EncodeToString(h.Sum(nil))
	base := strings.TrimSuffix(part, "_a")
	base = strings.TrimSuffix(base, "_b")
	switch base {
	case "boot", "init_boot":
		if string(head) != "ANDROID!" {
			entry["error"] = "bad magic, not an Android boot image"
			return entry
		}
		if st.Size() <= 1<<20 {
			entry["error"] = "image too small"
			return entry
		}
	case "vendor_boot":
		if string(head) != "VNDRBOOT" {
			entry["error"] = "bad magic, not a vendor_boot image"
			return entry
		}
		if st.Size() <= 1<<20 {
			entry["error"] = "image too small"
			return entry
		}
	case "vbmeta":
		if len(head) < 4 || string(head[:4]) != "AVB0" {
			entry["error"] = "bad magic, not a vbmeta image"
			return entry
		}
		if st.Size() <= 4<<10 {
			entry["error"] = "image too small"
			return entry
		}
	default:
		if st.Size() <= 0 {
			entry["error"] = "empty file"
			return entry
		}
	}
	entry["magic_ok"] = true
	entry["valid"] = true
	return entry
}

type flashStepDef struct {
	Key   string `json:"key"`
	Num   int    `json:"num"`
	Label string `json:"label"`
}

var flashSteps = []flashStepDef{
	{Key: "detect", Num: 1, Label: "检测手机型号与解锁状态"},
	{Key: "backup", Num: 2, Label: "备份并校验原厂分区"},
	{Key: "patch", Num: 3, Label: "准备并修补 Root 镜像"},
	{Key: "flash", Num: 4, Label: "刷入修补镜像"},
	{Key: "verify", Num: 5, Label: "重启验证 Root 与系统"},
}

type flashStageState struct {
	Step           string `json:"step"`
	StepNum        int    `json:"step_num"`
	TotalSteps     int    `json:"total_steps"`
	Label          string `json:"label"`
	Status         string `json:"status"` // idle / running / done / blocked / error
	Detail         string `json:"detail,omitempty"`
	BackupVerified bool   `json:"backup_verified"`
	UpdatedAt      string `json:"updated_at,omitempty"`
}

type backupBinding struct {
	Device     string
	Serial     string
	Dir        string
	Partitions []string
	Hashes     map[string]string
	VerifiedAt time.Time
}

var (
	backupBindMu     sync.Mutex
	backupBind       *backupBinding
	lastDetectSerial string
	flashMu          sync.Mutex
	flashSt          = flashStageState{
		Step:       "detect",
		StepNum:    1,
		TotalSteps: len(flashSteps),
		Label:      flashSteps[0].Label,
		Status:     "idle",
	}
)

func findFlashStep(key string) (flashStepDef, bool) {
	for _, s := range flashSteps {
		if s.Key == key {
			return s, true
		}
	}
	return flashStepDef{}, false
}

func getFlashStage() flashStageState {
	flashMu.Lock()
	defer flashMu.Unlock()
	return flashSt
}

func updateFlashStage(step, status, detail string) {
	def, ok := findFlashStep(step)
	if !ok {
		return
	}
	flashMu.Lock()
	flashSt.Step = def.Key
	flashSt.StepNum = def.Num
	flashSt.TotalSteps = len(flashSteps)
	flashSt.Label = def.Label
	flashSt.Status = status
	flashSt.Detail = detail
	flashSt.UpdatedAt = time.Now().Format("15:04:05")
	flashMu.Unlock()
}

func clearBackupBinding() {
	backupBindMu.Lock()
	backupBind = nil
	backupBindMu.Unlock()
	flashMu.Lock()
	flashSt.BackupVerified = false
	flashMu.Unlock()
}

func backupBindingValid() bool {
	backupBindMu.Lock()
	defer backupBindMu.Unlock()
	return backupBind != nil && time.Since(backupBind.VerifiedAt) < 2*time.Hour
}

var requiredBackupPartitions = []string{"boot", "init_boot", "vbmeta"}
var knownBackupPartitions = map[string]bool{
	"boot": true, "init_boot": true, "vendor_boot": true, "vbmeta": true,
	"dtbo": true, "recovery": true,
}

func validateBackupPartitions(parts []string) error {
	seen := map[string]bool{}
	for _, part := range parts {
		if !knownBackupPartitions[part] {
			return fmt.Errorf("unknown partition %q", part)
		}
		if seen[part] {
			return fmt.Errorf("duplicate partition %q", part)
		}
		seen[part] = true
	}
	for _, req := range requiredBackupPartitions {
		if !seen[req] {
			return fmt.Errorf("required partition %q missing from verify list", req)
		}
	}
	return nil
}

func markBackupVerified(verified bool, detail string) {
	flashMu.Lock()
	flashSt.BackupVerified = verified
	flashMu.Unlock()
	if verified {
		updateFlashStage("backup", "done", detail)
	} else {
		updateFlashStage("backup", "blocked", detail)
	}
}

func handlePhoneStage(w http.ResponseWriter, r *http.Request) {
	if !tokenOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method == http.MethodGet {
		writeJSON(w, map[string]any{"stage": getFlashStage(), "steps": flashSteps})
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Step   string `json:"step"`
		Status string `json:"status"`
		Detail string `json:"detail"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil || req.Step == "" {
		http.Error(w, "bad request: step required", http.StatusBadRequest)
		return
	}
	def, ok := findFlashStep(strings.TrimSpace(req.Step))
	if !ok {
		http.Error(w, "bad request: unknown step", http.StatusBadRequest)
		return
	}
	if req.Status == "" {
		req.Status = "running"
	}
	switch req.Status {
	case "idle", "running", "done", "blocked", "error":
	default:
		http.Error(w, "bad request: invalid status", http.StatusBadRequest)
		return
	}
	if !guardRemote(w, "更新刷机步骤："+def.Label) {
		return
	}
	flashMu.Lock()
	if def.Key == "flash" && (!flashSt.BackupVerified || !backupBindingValid()) {
		flashMu.Unlock()
		writeJSON(w, map[string]any{
			"ok":    false,
			"error": "原厂分区备份尚未通过 /phone/backup/verify 校验，禁止进入刷入阶段",
			"stage": getFlashStage(),
		})
		return
	}
	flashSt.Step = def.Key
	flashSt.StepNum = def.Num
	flashSt.TotalSteps = len(flashSteps)
	flashSt.Label = def.Label
	flashSt.Status = req.Status
	flashSt.Detail = strings.TrimSpace(req.Detail)
	flashSt.UpdatedAt = time.Now().Format("15:04:05")
	cur := flashSt
	flashMu.Unlock()
	writeJSON(w, map[string]any{"ok": true, "stage": cur})
}
