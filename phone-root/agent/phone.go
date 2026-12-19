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
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// 刷机工具查找顺序：exe 同目录 tools/ -> platform-tools/ -> exe 同目录 -> 系统 PATH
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
			if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
				return p
			}
		}
	}
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	return ""
}

const maxToolOutput = 256 << 10

// runToolErr 跑 adb/fastboot：超时杀直系进程、输出限长、WaitDelay 防子孙
// 占管道挂死。不用进程树杀：adb server 是常驻守护进程，杀掉会打断
// 客服正在进行的 adb 操作，下次调用它自己会重启。
func runToolErr(ctx context.Context, timeout time.Duration, tool string, args ...string) (string, error) {
	if tool == "" {
		return "", errors.New("tool not found")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, tool, args...)
	cmd.WaitDelay = time.Second
	prepareToolCmd(cmd)
	cmd.Env = filteredEnv()
	capw := &cappedWriter{limit: maxToolOutput}
	cmd.Stdout = capw
	cmd.Stderr = capw
	err := cmd.Run()
	out, truncated := capw.bytes()
	text := strings.TrimSpace(string(out))
	if truncated {
		text += "\n...(output truncated)"
	}
	if ctx.Err() == context.DeadlineExceeded {
		return text, errors.New("timeout")
	}
	if ctx.Err() != nil {
		return text, ctx.Err()
	}
	return text, err
}

func runToolTimeout(timeout time.Duration, tool string, args ...string) string {
	return runToolCtx(context.Background(), timeout, tool, args...)
}

// runToolCtx 兼容旧调用的字符串版：失败时回可读标记，解析方需注意过滤。
func runToolCtx(ctx context.Context, timeout time.Duration, tool string, args ...string) string {
	out, err := runToolErr(ctx, timeout, tool, args...)
	if err != nil && out == "" {
		if err.Error() == "timeout" {
			return "(timeout)"
		}
		if err.Error() == "tool not found" {
			return "(tool not found)"
		}
		return "(" + err.Error() + ")"
	}
	return out
}

func runTool(tool string, args ...string) string {
	return runToolTimeout(20*time.Second, tool, args...)
}

// validSerial 序列号白名单：来自 adb/fastboot 输出、会作为 -s 参数回传，
// 拒绝以 - 开头或含空白/控制字符的值，防参数注入与解析串位。
func validSerial(serial string) bool {
	if serial == "" || len(serial) > 64 || strings.HasPrefix(serial, "-") {
		return false
	}
	for _, c := range serial {
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			c == '.' || c == '_' || c == ':' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

// parseDeviceList 解析 adb/fastboot devices 输出，过滤 daemon 提示行（* 开头）。
func parseDeviceList(out string) []map[string]string {
	list := []map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(strings.TrimSpace(line))
		if len(f) < 2 || f[0] == "List" || strings.HasPrefix(f[0], "*") || !validSerial(f[0]) {
			continue
		}
		list = append(list, map[string]string{"serial": f[0], "state": f[1]})
	}
	return list
}

// parseGetvar 从 fastboot getvar 输出提取值：兼容 "(bootloader) key: value"、
// "key: value"、"key:value"；提取不到返回 ""（调用方保留 raw 供人工判断）。
func parseGetvar(out, key string) string {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "(bootloader)"))
		if strings.HasPrefix(line, key+":") {
			return strings.TrimSpace(strings.TrimPrefix(line, key+":"))
		}
	}
	return ""
}

func handlePhoneStatus(w http.ResponseWriter, r *http.Request) {
	if !tokenOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !guardRemote(w, "查看手机连接状态") {
		return
	}
	defer beginRemoteOp()()
	rctx, rcancel := remoteContext(r.Context())
	defer rcancel()
	ctx, cancel := context.WithTimeout(rctx, 60*time.Second)
	defer cancel()
	adb, fb := findTool("adb"), findTool("fastboot")
	adbOut := runToolCtx(ctx, 15*time.Second, adb, "devices")
	fbOut := runToolCtx(ctx, 15*time.Second, fb, "devices")
	adbList, fbList := parseDeviceList(adbOut), parseDeviceList(fbOut)
	ready := 0
	adbState := "none"
	for _, dev := range adbList {
		if dev["state"] == "device" {
			ready++
		} else if adbState == "none" {
			adbState = dev["state"]
		}
	}
	if ready == 1 {
		adbState = "single"
	} else if ready > 1 {
		adbState = "multiple"
	}
	resp := map[string]any{
		"adb_found": adb != "", "fastboot_found": fb != "",
		"adb_state": adbState, "fastboot_state": "none",
		"adb_devices": adbOut, "adb_device_list": adbList,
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
			out := runToolCtx(ctx, 8*time.Second, fb, "-s", fbList[0]["serial"], "getvar", k)
			info[k] = parseGetvar(out, k)
			if info[k] == "" && out != "" {
				info[k+"_raw"] = out
			}
		}
		resp["fastboot_info"] = info
		if info["unlocked"] == "" {
			// 部分机型 getvar unlocked 无结果，oem device-info 原始输出作辅助判断
			resp["oem_device_info"] = runToolCtx(ctx, 8*time.Second, fb, "-s", fbList[0]["serial"], "oem", "device-info")
		}
	}
	writeJSON(w, resp)
}

// phoneStateMu 串行化 detect 与 backup/verify：两者都会改备份绑定，
// 并发时不允许 verify 给旧手机的备份绑定到新手机上。
var phoneStateMu sync.Mutex

// 检测手机型号/版本/解锁状态，刷机前必须先跑这个
func handlePhoneDetect(w http.ResponseWriter, r *http.Request) {
	if !tokenOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !guardRemote(w, "检测手机型号和版本") {
		return
	}
	defer beginRemoteOp()()
	rctx, rcancel := remoteContext(r.Context())
	defer rcancel()
	ctx, cancel := context.WithTimeout(rctx, 90*time.Second)
	defer cancel()
	adb := findTool("adb")
	if adb == "" {
		updateFlashStage("detect", "blocked", "电脑缺少 adb 工具")
		writeJSON(w, map[string]any{"error": "adb not found", "adb_found": false, "fastboot_found": findTool("fastboot") != ""})
		return
	}
	devices := runToolCtx(ctx, 15*time.Second, adb, "devices")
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
		// adb 无可用设备时看一眼 fastboot：手机可能已经在 fastboot 模式，
		// 不能误报成“等 USB 调试授权”让客户白等。
		if fb := findTool("fastboot"); fb != "" {
			fbOut := runToolCtx(ctx, 10*time.Second, fb, "devices")
			if fbList := parseDeviceList(fbOut); len(fbList) == 1 {
				updateFlashStage("detect", "blocked", "手机已在 fastboot 模式，无法读取系统版本，请先重启进系统再检测")
				writeJSON(w, map[string]any{"adb_state": "fastboot", "serial": fbList[0]["serial"],
					"adb_devices": devices, "adb_device_list": list,
					"fastboot_devices": fbOut, "fastboot_device_list": fbList, "props": map[string]string{}})
				return
			} else if len(fbList) > 1 {
				updateFlashStage("detect", "blocked", "检测到多台 fastboot 设备，请只留一台手机")
				writeJSON(w, map[string]any{"adb_state": "multiple", "adb_devices": devices, "adb_device_list": list,
					"fastboot_devices": fbOut, "fastboot_device_list": fbList, "props": map[string]string{}})
				return
			}
		}
		updateFlashStage("detect", "blocked", "等待连接手机或授权 USB 调试（"+state+"）")
		writeJSON(w, map[string]any{"adb_state": state, "adb_devices": devices, "adb_device_list": list, "props": map[string]string{}})
		return
	}
	serial := ready[0]
	phoneStateMu.Lock()
	defer phoneStateMu.Unlock()
	allProps := map[string]string{}
	if bulk, err := runToolErr(ctx, 20*time.Second, adb, "-s", serial, "shell", "getprop"); err == nil {
		allProps = parseBulkGetprop(bulk)
	}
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
		} else if len(allProps) == 0 {
			// 批量 getprop 整体失败才逐个补读；批量成功时缺失即该机型无此属性，
			// 逐个补读只会白等（每项最长一个超时）。
			if v, err := runToolErr(ctx, 8*time.Second, adb, "-s", serial, "shell", "getprop", k); err == nil {
				props[k] = strings.TrimSpace(v)
			} else {
				props[k] = ""
			}
		} else {
			props[k] = ""
		}
	}
	device := strings.TrimSpace(props["ro.product.device"])
	// 换了手机（或备份绑定与当前手机对不上，含绑定时没写序列号的情况）：
	// 旧备份校验立即作废，防拿上一台的备份放行这一台刷机。
	backupBindMu.Lock()
	serialChanged := lastDetectSerial != "" && lastDetectSerial != serial
	bindMismatch := backupBind != nil && (backupBind.Serial != serial ||
		(backupBind.Device != "" && device != "" && !strings.EqualFold(backupBind.Device, device)))
	if serialChanged || bindMismatch {
		backupBind = nil
	}
	lastDetectSerial = serial
	if device != "" {
		lastDetectDevice = device
	}
	backupBindMu.Unlock()
	if serialChanged || bindMismatch {
		flashMu.Lock()
		flashSt.BackupVerified = false
		flashMu.Unlock()
	}
	if device == "" && strings.TrimSpace(props["ro.build.fingerprint"]) == "" {
		updateFlashStage("detect", "blocked", "手机属性读取失败，请重新插拔并授权 USB 调试")
	} else {
		updateFlashStage("detect", "done", strings.TrimSpace(props["ro.product.model"]+" ("+device+")"))
	}
	writeJSON(w, map[string]any{"adb_state": "device", "serial": serial, "props": props, "adb_devices": devices, "adb_device_list": list})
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
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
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
	if len([]rune(req.Title)) > 100 || len([]rune(req.Body)) > 4000 || len([]rune(req.Confirm)) > 50 {
		http.Error(w, "bad request: instruct text too long", http.StatusRequestEntityTooLarge)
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
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// danger 确认状态在暂停期间不外露（见 remote.go 只读闸门说明）。
	if !guardRemoteReadOnly(w, "查看弹窗确认状态") {
		return
	}
	writeJSON(w, instructStatusFields())
}

// invalidateDangerAckOnPause 客户暂停即撤销已给出的 danger 确认：
// 恢复后客服必须重新推送弹窗、客户重新确认，不能拿暂停前的确认继续。
func invalidateDangerAckOnPause() {
	instructMu.Lock()
	defer instructMu.Unlock()
	if instructDanger && instructAcked && !instructConsumed {
		instructConsumed = true
	}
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
// 计算在后台进行：uistatus 轮询不被 adb 调用堵住，过期时先回旧值。
var (
	phoneHintMu        sync.Mutex
	phoneHintText      string
	phoneHintAt        time.Time
	phoneHintComputing bool
)

func phoneHint() string {
	phoneHintMu.Lock()
	if phoneHintText != "" && time.Since(phoneHintAt) < 3*time.Second {
		text := phoneHintText
		phoneHintMu.Unlock()
		return text
	}
	if phoneHintComputing {
		text := phoneHintText
		phoneHintMu.Unlock()
		if text == "" {
			return "正在检测手机连接…"
		}
		return text
	}
	phoneHintComputing = true
	stale := phoneHintText
	phoneHintMu.Unlock()
	go func() {
		hint := computePhoneHint()
		phoneHintMu.Lock()
		phoneHintText, phoneHintAt, phoneHintComputing = hint, time.Now(), false
		phoneHintMu.Unlock()
	}()
	if stale == "" {
		return "正在检测手机连接…"
	}
	return stale
}

func computePhoneHint() string {
	adb, fb := findTool("adb"), findTool("fastboot")
	if adb == "" && fb == "" {
		return "缺少刷机工具，请把配对码发给客服"
	}
	var fbList, adbList []map[string]string
	if fb != "" {
		fbList = parseDeviceList(runToolTimeout(3*time.Second, fb, "devices"))
	}
	if adb != "" {
		adbList = parseDeviceList(runToolTimeout(3*time.Second, adb, "devices"))
	}
	return hintFromLists(fbList, adbList)
}

// hintFromLists 纯判定逻辑（可测）：fastboot 与 adb 同时有设备也算多台。
func hintFromLists(fbList, adbList []map[string]string) string {
	ready := 0
	unauthorized, offline := false, false
	for _, dev := range adbList {
		switch dev["state"] {
		case "device":
			ready++
		case "unauthorized":
			unauthorized = true
		case "offline":
			offline = true
		}
	}
	if len(fbList) > 1 || ready > 1 || (len(fbList) == 1 && ready >= 1) {
		return "检测到多台手机，请拔掉多余设备只保留需要刷机的一台"
	}
	if len(fbList) == 1 {
		return "手机已处于 fastboot 模式，等待客服操作"
	}
	if ready == 1 {
		return "已检测到手机，等待客服检测"
	}
	if unauthorized {
		return "请在手机屏幕上点“允许 USB 调试”"
	}
	if offline {
		return "手机连接异常，请重新插拔数据线"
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
	phoneStateMu.Lock()
	defer phoneStateMu.Unlock()
	rctx, rcancel := remoteContext(r.Context())
	defer rcancel()
	q := r.URL.Query()
	dir, device, serial := q.Get("dir"), q.Get("device"), q.Get("serial")
	var partitions []string
	if s := q.Get("partitions"); s != "" {
		partitions = strings.Split(s, ",")
	}
	if r.ContentLength != 0 {
		var req struct {
			Dir        string   `json:"dir"`
			Device     string   `json:"device"`
			Serial     string   `json:"serial"`
			Partitions []string `json:"partitions"`
		}
		// body 解析失败必须报错，不能静默退回默认目录校验错备份还绑定放行。
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
			http.Error(w, "bad request: invalid json body", http.StatusBadRequest)
			return
		}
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
	device = strings.TrimSpace(device)
	serial = strings.TrimSpace(serial)
	if serial != "" && !validSerial(serial) {
		http.Error(w, "bad request: invalid serial", http.StatusBadRequest)
		return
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
	// 与最近 detect 到的手机对不上直接拒绝；没写 device/serial 时
	// 用 detect 结果绑定，绑定永远落到一台具体手机上。
	backupBindMu.Lock()
	detectedSerial, detectedDevice := lastDetectSerial, lastDetectDevice
	backupBindMu.Unlock()
	if detectedSerial != "" && serial != "" && serial != detectedSerial {
		markBackupVerified(false, "备份序列号与当前手机不一致")
		writeJSON(w, map[string]any{"ok": false, "error": "serial does not match detected device", "detected_serial": detectedSerial})
		return
	}
	if detectedDevice != "" && device != "" && !strings.EqualFold(device, detectedDevice) {
		markBackupVerified(false, "备份机型与当前手机不一致")
		writeJSON(w, map[string]any{"ok": false, "error": "device does not match detected device", "detected_device": detectedDevice})
		return
	}
	if serial == "" {
		serial = detectedSerial
	}
	if device == "" {
		device = detectedDevice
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
	entries, err := os.ReadDir(base)
	if err != nil {
		markBackupVerified(false, "备份目录不存在")
		writeJSON(w, map[string]any{"ok": false, "dir": base, "error": "backup dir not readable: " + err.Error(), "missing": partitions})
		return
	}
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
		if match == "" && len(subdirs) == 1 {
			// 只有一个备份子目录时不强求目录名含序列号，绑定仍落到检测到的手机。
			match = subdirs[0]
		}
		if match == "" && len(subdirs) == 0 && dirHasImage(base) {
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
		exact := 0
		for _, c := range cands {
			if strings.TrimSuffix(strings.ToLower(filepath.Base(c)), ".img") == part {
				chosen = c
				exact++
			}
		}
		if exact > 1 {
			chosen = ""
		}
		if chosen == "" && len(cands) == 1 {
			chosen = cands[0]
		}
		if chosen == "" {
			invalid = append(invalid, part)
			files[part] = map[string]any{"valid": false, "error": "ambiguous slot images, specify dir", "candidates": cands}
			continue
		}
		entry := verifyPartitionImageCtx(rctx, part, chosen)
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

const maxPartitionImageBytes = 2 << 30

// verifyPartitionImage 校验镜像魔数与尺寸并算 SHA256。
func verifyPartitionImage(part, path string) map[string]any {
	return verifyPartitionImageCtx(context.Background(), part, path)
}

func verifyPartitionImageCtx(ctx context.Context, part, path string) map[string]any {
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
	if !st.Mode().IsRegular() {
		entry["error"] = "not a regular file"
		return entry
	}
	if st.Size() > maxPartitionImageBytes {
		entry["error"] = "image too large"
		return entry
	}
	head := make([]byte, 8)
	n, _ := io.ReadFull(f, head)
	head = head[:n]
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		entry["error"] = err.Error()
		return entry
	}
	h := sha256.New()
	// 分块哈希并检查 ctx：客户暂停时大镜像校验立即停，不继续读盘。
	buf := make([]byte, 1<<20)
	for {
		if err := ctx.Err(); err != nil {
			entry["error"] = "cancelled: " + err.Error()
			return entry
		}
		n, rerr := f.Read(buf)
		if n > 0 {
			h.Write(buf[:n])
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			entry["error"] = rerr.Error()
			return entry
		}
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
	lastDetectDevice string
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

// recheckBackupBindingHashes 进入 flash 阶段前重新哈希绑定目录的镜像：
// 校验通过后文件被替换/损坏/删掉都不能再放行。失败即作废绑定。
func recheckBackupBindingHashes(ctx context.Context) bool {
	backupBindMu.Lock()
	bind := backupBind
	backupBindMu.Unlock()
	if bind == nil || time.Since(bind.VerifiedAt) >= 2*time.Hour {
		return false
	}
	for _, part := range bind.Partitions {
		want, ok := bind.Hashes[part]
		if !ok || want == "" {
			clearBackupBinding()
			return false
		}
		path := findPartitionFile(bind.Dir, part)
		if path == "" {
			clearBackupBinding()
			return false
		}
		entry := verifyPartitionImageCtx(ctx, part, path)
		if entry["valid"] != true || entry["sha256"] != want {
			clearBackupBinding()
			return false
		}
	}
	return true
}

// findPartitionFile 在目录一层找分区镜像（无槽位后缀优先，歧义返回 ""）。
func findPartitionFile(dir, part string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	var exact, slotted []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := strings.TrimSuffix(strings.ToLower(e.Name()), ".img")
		switch name {
		case part:
			exact = append(exact, filepath.Join(dir, e.Name()))
		case part + "_a", part + "_b":
			slotted = append(slotted, filepath.Join(dir, e.Name()))
		}
	}
	if len(exact) == 1 {
		return exact[0]
	}
	if len(exact) == 0 && len(slotted) == 1 {
		return slotted[0]
	}
	return ""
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
		if !guardRemoteReadOnly(w, "查看刷机进度") {
			return
		}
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
	if def.Key == "flash" {
		// 哈希复检在 flashMu 外做（读盘慢，且避免与 backupBindMu 锁序交叉）。
		rctx, rcancel := remoteContext(r.Context())
		ok := recheckBackupBindingHashes(rctx)
		rcancel()
		flashMu.Lock()
		verified := flashSt.BackupVerified
		flashMu.Unlock()
		if !ok || !verified {
			writeJSON(w, map[string]any{
				"ok":    false,
				"error": "原厂分区备份尚未通过 /phone/backup/verify 校验（或校验后文件已变更），禁止进入刷入阶段",
				"stage": getFlashStage(),
			})
			return
		}
	}
	flashMu.Lock()
	flashSt.Step = def.Key
	flashSt.StepNum = def.Num
	flashSt.TotalSteps = len(flashSteps)
	flashSt.Label = def.Label
	flashSt.Status = req.Status
	detail := strings.TrimSpace(req.Detail)
	if r := []rune(detail); len(r) > 200 {
		detail = string(r[:200])
	}
	flashSt.Detail = detail
	flashSt.UpdatedAt = time.Now().Format("15:04:05")
	cur := flashSt
	flashMu.Unlock()
	writeJSON(w, map[string]any{"ok": true, "stage": cur})
}
