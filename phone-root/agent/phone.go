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
	"sort"
	"strconv"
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

// ---- 刷机安全冗余：电量门禁 / 单设备锁定 / detect 快照 ----

// minBatteryPercent 备份校验与刷机相关放行要求的最低电量：
// 半刷时断电最容易变砖，低于此值或读不到电量一律拒绝（fail closed）。
const minBatteryPercent = 50

// detectFreshWindow 备份校验要求 detect 快照新鲜：电量/fingerprint
// 是 detect 时刻的值，太旧可能已换手机/已 OTA/电量已掉，须重新 detect。
const detectFreshWindow = 30 * time.Minute

// detectSnapshot 最近一次成功 detect 的快照，备份校验与刷机门禁
// 都以它为准（传参不能替代）。BatteryKnown=false 表示读不到电量。
type detectSnapshot struct {
	Serial       string
	Device       string
	Fingerprint  string
	Model        string
	Battery      int
	BatteryKnown bool
	At           time.Time
}

func getDetectSnapshot() detectSnapshot {
	backupBindMu.Lock()
	defer backupBindMu.Unlock()
	return lastDetect
}

// batteryGateError 快照电量门禁：读不到或低于门槛都拒绝。
func batteryGateError(snap detectSnapshot) error {
	if !snap.BatteryKnown {
		return fmt.Errorf("battery level unknown: run /phone/detect and ensure battery is readable")
	}
	if snap.Battery < minBatteryPercent {
		return fmt.Errorf("battery %d%% below %d%% minimum: charge the phone first", snap.Battery, minBatteryPercent)
	}
	return nil
}

// parseDumpsysBattery 解析 `adb shell dumpsys battery` 的 level/scale。
func parseDumpsysBattery(out string) (int, bool) {
	level, scale := -1, 100
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(line, "level:"); ok {
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
				level = n
			}
		}
		if v, ok := strings.CutPrefix(line, "scale:"); ok {
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
				scale = n
			}
		}
	}
	if level < 0 || level > scale {
		return 0, false
	}
	return level * 100 / scale, true
}

// parseFastbootBattery 解析 `fastboot getvar battery-level` 的值。
// 只接受 0~100 的百分比整数；部分机型回电压（>100）视为读不到，
// 不能把电压误当电量放行。
func parseFastbootBattery(out string) (int, bool) {
	v := parseGetvar(out, "battery-level")
	v = strings.TrimSuffix(strings.TrimSpace(v), "%")
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 || n > 100 {
		return 0, false
	}
	return n, true
}

type deviceLists struct {
	ADB, Fastboot           []map[string]string
	ADBFound, FastbootFound bool
}

// listDevicesFn 枚举 adb+fastboot 设备；变量形式便于测试注入，
// 生产实现跑真实工具。工具缺失时 Found=false，门禁按读不到拒绝。
var listDevicesFn = func(ctx context.Context) deviceLists {
	adb, fb := findTool("adb"), findTool("fastboot")
	lists := deviceLists{ADBFound: adb != "", FastbootFound: fb != "",
		ADB: []map[string]string{}, Fastboot: []map[string]string{}}
	if adb != "" {
		lists.ADB = parseDeviceList(runToolCtx(ctx, 15*time.Second, adb, "devices"))
	}
	if fb != "" {
		lists.Fastboot = parseDeviceList(runToolCtx(ctx, 15*time.Second, fb, "devices"))
	}
	return lists
}

// checkSingleDevice 单设备锁定：adb 与 fastboot 合计恰好一台、
// 序列号与期望一致才放行。多台（含一台 adb 一台 fastboot、或
// unauthorized/offline 的第二台）、零台、工具缺失都拒绝，防刷错手机。
// allowFastboot=false 时手机必须在系统内（adb device 状态）。
func checkSingleDevice(ctx context.Context, wantSerial string, allowFastboot bool) (string, error) {
	lists := listDevicesFn(ctx)
	if !lists.ADBFound || !lists.FastbootFound {
		return "", fmt.Errorf("adb/fastboot tool missing: cannot confirm single device")
	}
	total := len(lists.ADB) + len(lists.Fastboot)
	if total != 1 {
		return "", fmt.Errorf("exactly one device required, found %d (adb=%d fastboot=%d): unplug other phones",
			total, len(lists.ADB), len(lists.Fastboot))
	}
	if len(lists.ADB) == 1 {
		dev := lists.ADB[0]
		if dev["state"] != "device" {
			return "", fmt.Errorf("adb device state %q, want device (authorize USB debugging)", dev["state"])
		}
		if wantSerial != "" && dev["serial"] != wantSerial {
			return "", fmt.Errorf("connected serial %s does not match detected %s", dev["serial"], wantSerial)
		}
		return "adb", nil
	}
	dev := lists.Fastboot[0]
	if !allowFastboot {
		return "", fmt.Errorf("phone is in fastboot mode: reboot into system and run /phone/detect first")
	}
	if wantSerial != "" && dev["serial"] != wantSerial {
		return "", fmt.Errorf("fastboot serial %s does not match detected %s", dev["serial"], wantSerial)
	}
	return "fastboot", nil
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
	totalDevices := len(adbList) + len(fbList)
	resp := map[string]any{
		"adb_found": adb != "", "fastboot_found": fb != "",
		"adb_state": adbState, "fastboot_state": "none",
		"adb_devices": adbOut, "adb_device_list": adbList,
		"fastboot_devices": fbOut, "fastboot_device_list": fbList,
		"total_devices": totalDevices, "single_device": totalDevices == 1,
		"battery_level": nil, "battery_ok": false,
		"battery_min_percent": minBatteryPercent,
		"version":             version,
	}
	// 恰好一台且在系统内时读电量，客服提前知道要不要先充电。
	if totalDevices == 1 && ready == 1 && adb != "" {
		serial := ""
		for _, dev := range adbList {
			if dev["state"] == "device" {
				serial = dev["serial"]
			}
		}
		if out, err := runToolErr(ctx, 8*time.Second, adb, "-s", serial, "shell", "dumpsys", "battery"); err == nil {
			if level, ok := parseDumpsysBattery(out); ok {
				resp["battery_level"] = level
				resp["battery_ok"] = level >= minBatteryPercent
			}
		}
	}
	// 手机在 fastboot 模式时补关键信息，刷机前核对型号/解锁/槽位
	if len(fbList) > 1 {
		// 多台 fastboot 设备：拒绝盲操作，让客服确认只留一台
		resp["fastboot_state"] = "multiple"
	} else if fb != "" && len(fbList) == 1 {
		resp["fastboot_state"] = "single"
		resp["fastboot_serial"] = fbList[0]["serial"]
		info := map[string]string{}
		for _, k := range []string{"product", "unlocked", "current-slot", "is-userspace", "battery-level"} {
			out := runToolCtx(ctx, 8*time.Second, fb, "-s", fbList[0]["serial"], "getvar", k)
			info[k] = parseGetvar(out, k)
			if info[k] == "" && out != "" {
				info[k+"_raw"] = out
			}
		}
		resp["fastboot_info"] = info
		if level, ok := parseFastbootBattery("battery-level: " + info["battery-level"]); ok {
			resp["battery_level"] = level
			resp["battery_ok"] = level >= minBatteryPercent
		}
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
	if len(ready) > 1 || (len(ready) == 1 && len(list) > 1) {
		// 多台手机同时连接（含第二台 unauthorized/offline）：不猜，
		// 返回列表让客服确认只留一台，防备份/刷机串到另一台。
		updateFlashStage("detect", "blocked", "检测到多台设备，请只留一台手机")
		writeJSON(w, map[string]any{"adb_state": "multiple", "adb_devices": devices, "adb_device_list": list,
			"total_devices": len(list), "single_device": false, "props": map[string]string{}})
		return
	}
	if len(ready) == 1 {
		// adb 一台 + fastboot 还有一台同样是多台：单设备锁定合计计数。
		if fb := findTool("fastboot"); fb != "" {
			fbOut := runToolCtx(ctx, 10*time.Second, fb, "devices")
			if fbList := parseDeviceList(fbOut); len(fbList) > 0 {
				updateFlashStage("detect", "blocked", "检测到多台设备（adb+fastboot），请只留一台手机")
				writeJSON(w, map[string]any{"adb_state": "multiple", "adb_devices": devices, "adb_device_list": list,
					"fastboot_devices": fbOut, "fastboot_device_list": fbList,
					"total_devices": len(list) + len(fbList), "single_device": false, "props": map[string]string{}})
				return
			}
		}
	}
	if len(ready) == 0 {
		// adb 无可用设备时看一眼 fastboot：手机可能已经在 fastboot 模式，
		// 不能误报成“等 USB 调试授权”让客户白等。
		if fb := findTool("fastboot"); fb != "" {
			fbOut := runToolCtx(ctx, 10*time.Second, fb, "devices")
			if fbList := parseDeviceList(fbOut); len(fbList) == 1 {
				updateFlashStage("detect", "blocked", "手机已在 fastboot 模式，无法读取系统版本，请先重启进系统再检测")
				resp := map[string]any{"adb_state": "fastboot", "serial": fbList[0]["serial"],
					"adb_devices": devices, "adb_device_list": list,
					"fastboot_devices": fbOut, "fastboot_device_list": fbList,
					"total_devices": 1, "single_device": true,
					"battery_level": nil, "battery_ok": false, "props": map[string]string{}}
				// fastboot 下能读到电量就带上（读不到保持 nil，门禁拒绝放行）。
				battOut := runToolCtx(ctx, 8*time.Second, fb, "-s", fbList[0]["serial"], "getvar", "battery-level")
				if level, ok := parseFastbootBattery(battOut); ok {
					resp["battery_level"] = level
					resp["battery_ok"] = level >= minBatteryPercent
				}
				writeJSON(w, resp)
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
	fingerprint := strings.TrimSpace(props["ro.build.fingerprint"])
	// 电量：dumpsys battery 读不到就标记未知，备份校验/刷机门禁拒绝。
	battery, batteryKnown := 0, false
	if out, err := runToolErr(ctx, 8*time.Second, adb, "-s", serial, "shell", "dumpsys", "battery"); err == nil {
		battery, batteryKnown = parseDumpsysBattery(out)
	}
	// 换了手机（或备份绑定与当前手机对不上，含绑定时没写序列号的情况，
	// 或同机 OTA 后 fingerprint 变了/读不到了）：旧备份校验立即作废，
	// 防拿上一台/旧版本的备份放行这一台刷机。
	backupBindMu.Lock()
	serialChanged := lastDetect.Serial != "" && lastDetect.Serial != serial
	bindMismatch := backupBind != nil && (backupBind.Serial != serial ||
		(backupBind.Device != "" && device != "" && !strings.EqualFold(backupBind.Device, device)) ||
		(backupBind.Fingerprint != "" && backupBind.Fingerprint != fingerprint))
	if serialChanged || bindMismatch {
		backupBind = nil
	}
	// device/fingerprint 读不到就置空：不能留上一台的值凑数，备份校验
	// 要求本次 detect 的 serial/device/fingerprint 都非空。
	lastDetect = detectSnapshot{
		Serial: serial, Device: device, Fingerprint: fingerprint,
		Model:   strings.TrimSpace(props["ro.product.model"]),
		Battery: battery, BatteryKnown: batteryKnown, At: time.Now(),
	}
	backupBindMu.Unlock()
	if serialChanged || bindMismatch {
		flashMu.Lock()
		flashSt.BackupVerified = false
		flashMu.Unlock()
	}
	switch {
	case device == "" && fingerprint == "":
		updateFlashStage("detect", "blocked", "手机属性读取失败，请重新插拔并授权 USB 调试")
	case !batteryKnown:
		updateFlashStage("detect", "blocked", "读不到手机电量，备份校验/刷机将被拒绝，请检查连接后重新检测")
	case battery < minBatteryPercent:
		updateFlashStage("detect", "blocked", fmt.Sprintf("手机电量 %d%% 低于 %d%%，请先充电再备份校验/刷机", battery, minBatteryPercent))
	default:
		updateFlashStage("detect", "done", strings.TrimSpace(props["ro.product.model"]+" ("+device+")"))
	}
	var batteryLevel any
	if batteryKnown {
		batteryLevel = battery
	}
	writeJSON(w, map[string]any{"adb_state": "device", "serial": serial, "device": device,
		"fingerprint": fingerprint, "props": props, "adb_devices": devices, "adb_device_list": list,
		"total_devices": 1, "single_device": true,
		"battery_level": batteryLevel, "battery_ok": batteryKnown && battery >= minBatteryPercent,
		"battery_min_percent": minBatteryPercent})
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
		Title   string      `json:"title"`
		Body    string      `json:"body"`
		Confirm string      `json:"confirm"`
		Danger  bool        `json:"danger"`
		Plan    *DangerPlan `json:"plan"`
		Note    string      `json:"note"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil || (req.Body == "" && req.Plan == nil) {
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
	deprecated := false
	if req.Danger && req.Plan != nil {
		if err := req.Plan.validate(); err != nil {
			http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
			return
		}
		req.Title, req.Body, req.Confirm = renderPlanText(req.Plan, req.Note)
	} else if req.Danger {
		deprecated = true
	}
	if !guardRemote(w, "推送弹窗："+req.Title) {
		return
	}
	instructMu.Lock()
	instructPlan, instructDeprecated = req.Plan, deprecated
	instructPlanID, instructAckNonce = "", ""
	if req.Plan != nil {
		instructPlanID = req.Plan.planID()
	}
	instructID++
	instructTitle, instructBody, instructConfirm, instructDanger = req.Title, req.Body, req.Confirm, req.Danger
	instructAcked = false
	instructConsumed = false
	instructCreatedAt = time.Now()
	instructAckedAt = time.Time{}
	id := instructID
	planID := instructPlanID
	instructMu.Unlock()
	writeJSON(w, map[string]any{"ok": true, "id": id, "plan_id": planID, "deprecated": deprecated})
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
		if instructPlan != nil {
			instructAckNonce = newAckNonce()
		}
		auditDanger("ack", instructPlanID, "ok")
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
// 防串包：备份按 backup/<device>_<serial>/ 隔离，目录名必须与当前
// detect 到的设备精确相等（仅大小写不敏感），子串/前缀命中、单目录
// 兜底一律不放行。校验前必须先成功 detect（serial/device/fingerprint
// 非空且快照新鲜、电量>=50% 且可读、adb+fastboot 合计恰好一台且为
// 本机），传参 device/serial 不能替代 detect。任何一次校验失败都清除旧绑定。
// 参数（JSON body 或 query）：
//
//	dir             备份根目录（默认 exe 同目录 backup/），也可直接指向
//	                backup/<device>_<serial>/ 本身
//	device          设备代号、serial 序列号：须与 detect 结果一致（可省略）
//	partitions      本次核验清单，如 ["init_boot","vbmeta"]，默认 boot/init_boot/vbmeta；
//	                清单内分区缺失即拒绝。vendor_boot/dtbo 即使不在清单内也会
//	                能备尽备地扫描：有则校验并记录，缺失明确记 missing_optional
//	create_manifest 首次校验且目录内无 manifest.json 时须显式传 true，
//	                按当前 detect 的 fingerprint+各分区哈希/大小生成 manifest；
//	                已有 manifest 时此参数不能覆盖，fingerprint/哈希不一致直接拒绝
//
// 兼容 boot_a.img/boot_b.img 双槽（两槽都在则都校验都记录，只有一槽
// 记 missing_slots；无槽位与带槽位同时存在视为歧义拒绝）。
// 校验通过后：manifest 落盘、复制第二副本到 <目录>.copy 并复核哈希、
// 写 flash-journal.json（含回滚/救援命令顺序），任一步失败都不放行。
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
	// 任何一次新校验（含参数解析等早期失败）都先作废旧绑定：
	// 校验失败后绝不能还留着上一次的放行结果。
	clearBackupBinding()
	rctx, rcancel := remoteContext(r.Context())
	defer rcancel()
	q := r.URL.Query()
	dir, device, serial := q.Get("dir"), q.Get("device"), q.Get("serial")
	createManifest := q.Get("create_manifest") == "true" || q.Get("create_manifest") == "1"
	var partitions []string
	if s := q.Get("partitions"); s != "" {
		partitions = strings.Split(s, ",")
	}
	if r.ContentLength != 0 {
		var req struct {
			Dir            string   `json:"dir"`
			Device         string   `json:"device"`
			Serial         string   `json:"serial"`
			Partitions     []string `json:"partitions"`
			CreateManifest bool     `json:"create_manifest"`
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
		createManifest = createManifest || req.CreateManifest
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
	for i := range partitions {
		partitions[i] = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(partitions[i])), ".img")
	}
	if err := validateBackupPartitions(partitions); err != nil {
		markBackupVerified(false, "备份校验清单不合规")
		writeJSON(w, map[string]any{"ok": false, "error": err.Error(), "partitions": partitions})
		return
	}
	// 校验前必须先成功 detect：serial/device/fingerprint 任一为空、
	// 快照过期、电量读不到或低于 50% 都拒绝，传参不能替代 detect
	// （防没连手机/旧版本/低电量就拿旧备份目录绑定放行）。
	snap := getDetectSnapshot()
	if snap.Serial == "" || snap.Device == "" || snap.Fingerprint == "" {
		markBackupVerified(false, "请先检测手机再校验备份")
		writeJSON(w, map[string]any{"ok": false,
			"error":           "detect required before backup verify: run /phone/detect first (serial/device/fingerprint must be readable)",
			"detected_serial": snap.Serial, "detected_device": snap.Device, "detected_fingerprint": snap.Fingerprint})
		return
	}
	if snap.At.IsZero() || time.Since(snap.At) > detectFreshWindow {
		markBackupVerified(false, "手机检测结果已过期，请重新检测")
		writeJSON(w, map[string]any{"ok": false,
			"error": "detect snapshot stale: run /phone/detect again before backup verify"})
		return
	}
	if err := batteryGateError(snap); err != nil {
		markBackupVerified(false, "手机电量不足或读不到，请充电后重新检测")
		var level any
		if snap.BatteryKnown {
			level = snap.Battery
		}
		writeJSON(w, map[string]any{"ok": false, "error": err.Error(),
			"battery_level": level, "battery_min_percent": minBatteryPercent})
		return
	}
	// 与最近 detect 到的手机对不上直接拒绝；绑定永远落到 detect
	// 到的这台具体手机上（用 detect 原值，不用传参的大小写）。
	if serial != "" && serial != snap.Serial {
		markBackupVerified(false, "备份序列号与当前手机不一致")
		writeJSON(w, map[string]any{"ok": false, "error": "serial does not match detected device", "detected_serial": snap.Serial})
		return
	}
	if device != "" && !strings.EqualFold(device, snap.Device) {
		markBackupVerified(false, "备份机型与当前手机不一致")
		writeJSON(w, map[string]any{"ok": false, "error": "device does not match detected device", "detected_device": snap.Device})
		return
	}
	serial, device = snap.Serial, snap.Device
	// 单设备锁定：校验放行时刻 adb+fastboot 合计必须恰好一台且为本机，
	// 第二台手机在场（任何状态/模式）都拒绝，防后续刷错手机。
	if _, err := checkSingleDevice(rctx, serial, false); err != nil {
		markBackupVerified(false, "设备数量不唯一或手机不在系统内")
		writeJSON(w, map[string]any{"ok": false, "error": "single device check failed: " + err.Error()})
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
	// 精确匹配：目录名必须恰好是 <device>_<serial>（仅大小写不敏感，
	// 兼容 Windows 文件系统与手工建目录的大小写差异）。子串/前缀/
	// 后缀命中、只有一个子目录、镜像直接堆在根目录都不放行，防串包。
	// dir 可指向备份根目录（在其子目录里找），也可直接指向该目录本身。
	// 第二副本目录 <device>_<serial>.copy 不参与匹配。
	expected := device + "_" + serial
	var matches []string
	for _, name := range subdirs {
		if strings.EqualFold(name, expected) {
			matches = append(matches, name)
		}
	}
	if dirHasImage(base) && strings.EqualFold(filepath.Base(base), expected) {
		matches = append(matches, ".")
	}
	if len(matches) == 0 {
		markBackupVerified(false, "备份目录与当前手机不匹配")
		writeJSON(w, map[string]any{"ok": false, "dir": base, "subdirs": subdirs, "expected_dir": expected,
			"error": "no backup directory exactly matches " + expected, "files": map[string]any{}, "missing": partitions})
		return
	}
	if len(matches) > 1 {
		markBackupVerified(false, "备份目录有多个同名匹配")
		writeJSON(w, map[string]any{"ok": false, "dir": base, "subdirs": subdirs, "expected_dir": expected,
			"error": "multiple backup directories exactly match " + expected, "files": map[string]any{}, "missing": partitions})
		return
	}
	target := filepath.Join(base, matches[0])
	scan := scanBackupDir(rctx, target, partitions)
	resp := map[string]any{
		"ok": false, "dir": target, "base_dir": base,
		"device": device, "serial": serial, "fingerprint": snap.Fingerprint,
		"battery_level": snap.Battery, "partitions": partitions,
		"scanned_partitions": scan.Names, "files": scan.Files,
		"missing": scan.Missing, "missing_optional": scan.MissingOptional,
		"missing_slots": scan.MissingSlots, "invalid": scan.Invalid,
		"flash_execution_wired": false,
	}
	if len(scan.Missing) > 0 || len(scan.Invalid) > 0 {
		markBackupVerified(false, "原厂分区备份不完整")
		resp["error"] = "backup incomplete or invalid images present"
		writeJSON(w, resp)
		return
	}
	// manifest 复核：已有 manifest 必须与当前 detect 的
	// device/serial/fingerprint 及每分区哈希/大小全部一致；
	// 无 manifest 须显式 create_manifest 才按当前 detect 生成。
	manifest, manifestExists, err := loadBackupManifest(target)
	if err != nil {
		markBackupVerified(false, "备份 manifest 损坏")
		resp["error"] = "backup manifest unreadable: " + err.Error()
		writeJSON(w, resp)
		return
	}
	manifestCreated := false
	if !manifestExists {
		if !createManifest {
			markBackupVerified(false, "备份缺少 manifest，须确认版本后首次生成")
			resp["error"] = "backup manifest.json missing: confirm the backup matches the phone firmware version, then retry with create_manifest=true"
			writeJSON(w, resp)
			return
		}
		manifest = &backupManifest{Version: 1, CreatedAt: time.Now().Format(time.RFC3339)}
		manifestCreated = true
	} else if err := checkManifestAgainst(manifest, snap, scan); err != nil {
		// 已有 manifest 不一致（含 fingerprint 变了=版本对不上）：
		// create_manifest 也不能覆盖，防把错版本备份重新盖章放行。
		markBackupVerified(false, "备份 manifest 与当前手机不一致")
		resp["error"] = "backup manifest mismatch: " + err.Error()
		resp["manifest_fingerprint"] = manifest.Fingerprint
		writeJSON(w, resp)
		return
	}
	// 合并写入：已有条目已复核一致，只追加新扫到的分区（如后补的
	// vendor_boot），并刷新缺失可选/槽位记录。
	manifest.Device, manifest.Serial = device, serial
	manifest.Fingerprint, manifest.Model = snap.Fingerprint, snap.Model
	manifest.UpdatedAt = time.Now().Format(time.RFC3339)
	if manifest.Partitions == nil {
		manifest.Partitions = map[string]manifestPartition{}
	}
	for _, name := range scan.Names {
		f := scan.Found[name]
		manifest.Partitions[name] = manifestPartition{
			File: filepath.Base(f.Path), SHA256: f.SHA256, Size: f.Size}
	}
	manifest.MissingOptional = scan.MissingOptional
	manifest.MissingSlots = scan.MissingSlots
	if err := writeJSONAtomic(filepath.Join(target, backupManifestName), manifest); err != nil {
		markBackupVerified(false, "备份 manifest 写入失败")
		resp["error"] = "write backup manifest failed: " + err.Error()
		writeJSON(w, resp)
		return
	}
	// 第二副本：复制到同级 <目录>.copy 并逐文件复核哈希，
	// 主副本损坏/误删时还有一份可刷回；副本做不好就不放行。
	copyDir := target + ".copy"
	if err := ensureSecondCopy(rctx, target, copyDir, scan, manifest); err != nil {
		markBackupVerified(false, "备份第二副本创建失败")
		resp["error"] = "second backup copy failed: " + err.Error()
		resp["copy_dir"] = copyDir
		writeJSON(w, resp)
		return
	}
	// 刷写 journal：落盘记录计划/分区/哈希/状态与回滚救援顺序，
	// 供 /phone/flash/journal 查询与手工刷机逐步登记。
	journal, err := writeFlashJournal(target, copyDir, snap, manifest, scan)
	if err != nil {
		markBackupVerified(false, "刷写 journal 写入失败")
		resp["error"] = "write flash journal failed: " + err.Error()
		writeJSON(w, resp)
		return
	}
	hashes := map[string]string{}
	sizes := map[string]int64{}
	files := map[string]string{}
	for _, name := range scan.Names {
		hashes[name] = scan.Found[name].SHA256
		sizes[name] = scan.Found[name].Size
		files[name] = filepath.Base(scan.Found[name].Path)
	}
	backupBindMu.Lock()
	backupBind = &backupBinding{Device: device, Serial: serial, Fingerprint: snap.Fingerprint,
		Dir: target, CopyDir: copyDir, Partitions: append([]string{}, scan.Names...),
		Hashes: hashes, Sizes: sizes, Files: files, VerifiedAt: time.Now()}
	backupBindMu.Unlock()
	markBackupVerified(true, "原厂分区校验通过（"+strings.Join(scan.Names, "、")+"）")
	resp["ok"] = true
	resp["manifest"] = filepath.Join(target, backupManifestName)
	resp["manifest_created"] = manifestCreated
	resp["copy_dir"] = copyDir
	resp["second_copy_ok"] = true
	resp["journal"] = filepath.Join(target, flashJournalName)
	resp["rescue_plan"] = journal.RescuePlan
	writeJSON(w, resp)
}

// ---- 备份扫描 / manifest / 第二副本 ----

const (
	backupManifestName = "manifest.json"
	flashJournalName   = "flash-journal.json"
)

// optionalBackupPartitions 能备尽备的可选分区：不在核验清单内也扫描，
// 有则校验记录，缺失记 missing_optional（不拒绝）；一旦在清单内
// 明确要求，缺失即按必需拒绝。dtbo/vendor_boot 刷错同样会变砖，
// 备齐了救援时才能整套刷回。
var optionalBackupPartitions = []string{"vendor_boot", "dtbo"}

// backupScanOrder 扫描/展示的固定分区顺序。
var backupScanOrder = []string{"boot", "init_boot", "vendor_boot", "dtbo", "vbmeta", "recovery"}

type scannedImage struct {
	Name   string // boot / boot_a 等条目名
	Base   string
	Path   string
	SHA256 string
	Size   int64
}

type backupScan struct {
	Found           map[string]scannedImage
	Names           []string
	Files           map[string]any
	Missing         []string // 清单内（必需）缺失
	MissingOptional []string
	MissingSlots    []string
	Invalid         []string
}

// scanBackupDir 只扫描目标目录一层（不递归，防串到其他手机子目录），
// 双槽都校验；无槽位与带槽位文件同时存在视为歧义不放行。
func scanBackupDir(ctx context.Context, target string, requested []string) backupScan {
	scan := backupScan{Found: map[string]scannedImage{}, Files: map[string]any{},
		Names: []string{}, Missing: []string{}, MissingOptional: []string{},
		MissingSlots: []string{}, Invalid: []string{}}
	want := map[string]bool{}
	for _, p := range requested {
		want[p] = true
	}
	bases := map[string]bool{}
	for _, p := range requested {
		bases[p] = true
	}
	for _, p := range optionalBackupPartitions {
		bases[p] = true
	}
	entries, _ := os.ReadDir(target)
	byName := map[string][]string{} // 小写无后缀名 -> 实际路径
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".img") {
			continue
		}
		name := strings.TrimSuffix(strings.ToLower(e.Name()), ".img")
		byName[name] = append(byName[name], filepath.Join(target, e.Name()))
	}
	for _, base := range backupScanOrder {
		if !bases[base] {
			continue
		}
		exact, slotA, slotB := byName[base], byName[base+"_a"], byName[base+"_b"]
		type cand struct{ name, path string }
		var cands []cand
		switch {
		case len(exact) > 1 || len(slotA) > 1 || len(slotB) > 1:
			scan.Invalid = append(scan.Invalid, base)
			scan.Files[base] = map[string]any{"valid": false, "error": "duplicate partition images (case variants)"}
			continue
		case len(exact) == 1 && (len(slotA) == 1 || len(slotB) == 1):
			scan.Invalid = append(scan.Invalid, base)
			scan.Files[base] = map[string]any{"valid": false, "error": "ambiguous: unslotted and slotted images both present"}
			continue
		case len(exact) == 1:
			cands = []cand{{base, exact[0]}}
		case len(slotA) == 1 || len(slotB) == 1:
			if len(slotA) == 1 {
				cands = append(cands, cand{base + "_a", slotA[0]})
			} else {
				scan.MissingSlots = append(scan.MissingSlots, base+"_a")
			}
			if len(slotB) == 1 {
				cands = append(cands, cand{base + "_b", slotB[0]})
			} else {
				scan.MissingSlots = append(scan.MissingSlots, base+"_b")
			}
		default:
			if want[base] {
				scan.Missing = append(scan.Missing, base)
			} else {
				scan.MissingOptional = append(scan.MissingOptional, base)
			}
			continue
		}
		for _, c := range cands {
			entry := verifyPartitionImageCtx(ctx, c.name, c.path)
			scan.Files[c.name] = entry
			if entry["valid"] != true {
				scan.Invalid = append(scan.Invalid, c.name)
				continue
			}
			size, _ := entry["size"].(int64)
			scan.Found[c.name] = scannedImage{Name: c.name, Base: base, Path: c.path,
				SHA256: entry["sha256"].(string), Size: size}
			scan.Names = append(scan.Names, c.name)
		}
	}
	return scan
}

type manifestPartition struct {
	File   string `json:"file"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

type backupManifest struct {
	Version         int                          `json:"version"`
	Device          string                       `json:"device"`
	Serial          string                       `json:"serial"`
	Fingerprint     string                       `json:"fingerprint"`
	Model           string                       `json:"model,omitempty"`
	CreatedAt       string                       `json:"created_at"`
	UpdatedAt       string                       `json:"updated_at"`
	Partitions      map[string]manifestPartition `json:"partitions"`
	MissingOptional []string                     `json:"missing_optional"`
	MissingSlots    []string                     `json:"missing_slots"`
}

func loadBackupManifest(dir string) (*backupManifest, bool, error) {
	data, err := os.ReadFile(filepath.Join(dir, backupManifestName))
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var m backupManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, true, err
	}
	if m.Version != 1 || len(m.Partitions) == 0 {
		return nil, true, fmt.Errorf("unsupported or empty manifest")
	}
	return &m, true, nil
}

// checkManifestAgainst manifest 与当前 detect + 本次扫描逐项复核：
// 机型/序列号/fingerprint 任一不一致、记录的分区缺失或哈希/大小
// 对不上都拒绝。本次新扫到的分区不在 manifest 内允许（合并追加）。
func checkManifestAgainst(m *backupManifest, snap detectSnapshot, scan backupScan) error {
	if !strings.EqualFold(m.Device, snap.Device) {
		return fmt.Errorf("manifest device %q != detected %q", m.Device, snap.Device)
	}
	if m.Serial != snap.Serial {
		return fmt.Errorf("manifest serial %q != detected %q", m.Serial, snap.Serial)
	}
	if m.Fingerprint == "" || m.Fingerprint != snap.Fingerprint {
		return fmt.Errorf("manifest fingerprint %q != detected %q (firmware version mismatch, do not flash)", m.Fingerprint, snap.Fingerprint)
	}
	for name, want := range m.Partitions {
		got, ok := scan.Found[name]
		if !ok {
			return fmt.Errorf("manifest partition %q missing or invalid on disk", name)
		}
		if got.SHA256 != want.SHA256 || got.Size != want.Size {
			return fmt.Errorf("manifest partition %q hash/size mismatch (file changed since backup)", name)
		}
		if !strings.EqualFold(filepath.Base(got.Path), want.File) {
			return fmt.Errorf("manifest partition %q file %q != %q", name, want.File, filepath.Base(got.Path))
		}
	}
	return nil
}

// writeJSONAtomic 先写临时文件+fsync 再改名，断电不留半截 JSON。
func writeJSONAtomic(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(data, '\n')); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ensureSecondCopy 把已校验镜像+manifest 复制到第二副本目录并复核
// 哈希；副本已一致则跳过复制，副本损坏则从主副本重拷再复核。
func ensureSecondCopy(ctx context.Context, target, copyDir string, scan backupScan, manifest *backupManifest) error {
	if err := os.MkdirAll(copyDir, 0o755); err != nil {
		return err
	}
	for _, name := range scan.Names {
		f := scan.Found[name]
		dst := filepath.Join(copyDir, filepath.Base(f.Path))
		if err := ensureCopyFile(ctx, f.Path, dst, f.SHA256); err != nil {
			return fmt.Errorf("copy %s: %w", name, err)
		}
	}
	// manifest 副本与主目录同一份内容（哈希以文件内容为准直接复制）。
	manifestPath := filepath.Join(target, backupManifestName)
	hash, err := hashFileCtx(ctx, manifestPath)
	if err != nil {
		return err
	}
	return ensureCopyFile(ctx, manifestPath, filepath.Join(copyDir, backupManifestName), hash)
}

func ensureCopyFile(ctx context.Context, src, dst, wantSHA256 string) error {
	if hash, err := hashFileCtx(ctx, dst); err == nil && hash == wantSHA256 {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	buf := make([]byte, 1<<20)
	for {
		if err := ctx.Err(); err != nil {
			out.Close()
			os.Remove(tmp)
			return err
		}
		n, rerr := in.Read(buf)
		if n > 0 {
			if _, werr := out.Write(buf[:n]); werr != nil {
				out.Close()
				os.Remove(tmp)
				return werr
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			out.Close()
			os.Remove(tmp)
			return rerr
		}
	}
	if err := out.Sync(); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		return err
	}
	hash, err := hashFileCtx(ctx, dst)
	if err != nil {
		return err
	}
	if hash != wantSHA256 {
		return fmt.Errorf("second copy hash mismatch for %s", filepath.Base(dst))
	}
	return nil
}

func hashFileCtx(ctx context.Context, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, 1<<20)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, rerr := f.Read(buf)
		if n > 0 {
			h.Write(buf[:n])
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return "", rerr
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ---- 刷写 journal / 回滚救援计划 ----
//
// 结构化刷机执行接口不存在（danger 确认未接入，见 remote.go），
// journal 只做落盘记录与救援路径生成，不执行任何 fastboot 命令，
// 绝不假装自动回滚已实现。手工刷机时客服逐步登记状态；失败时按
// rescue_plan 顺序手工刷回原厂镜像。

type journalStep struct {
	Partition string `json:"partition"`
	File      string `json:"file"`
	SHA256    string `json:"sha256"`
	Size      int64  `json:"size"`
	Status    string `json:"status"` // planned / running / done / failed
	UpdatedAt string `json:"updated_at,omitempty"`
	Note      string `json:"note,omitempty"`
}

type flashJournal struct {
	Version        int           `json:"version"`
	Device         string        `json:"device"`
	Serial         string        `json:"serial"`
	Fingerprint    string        `json:"fingerprint"`
	BackupDir      string        `json:"backup_dir"`
	CopyDir        string        `json:"copy_dir"`
	CreatedAt      string        `json:"created_at"`
	UpdatedAt      string        `json:"updated_at"`
	ExecutionWired bool          `json:"execution_wired"` // 恒 false：无自动刷入/自动回滚
	Note           string        `json:"note"`
	Steps          []journalStep `json:"steps"`
	RescuePlan     []string      `json:"rescue_plan"`
}

// rollbackOrder 刷回原厂的顺序：vbmeta 最后（它校验其它分区，
// 先刷 vbmeta 而 boot 还是坏的只会让验证更乱）；其余先外围后 boot。
var rollbackOrder = []string{"dtbo", "vendor_boot", "init_boot", "boot", "recovery", "vbmeta"}

// sortedPartitionNames 按 rollbackOrder + 槽位 a/b 排序分区条目名。
func sortedPartitionNames(names []string) []string {
	rank := map[string]int{}
	for i, base := range rollbackOrder {
		rank[base] = i
	}
	out := append([]string{}, names...)
	sort.Slice(out, func(i, j int) bool {
		bi, bj := partitionBase(out[i]), partitionBase(out[j])
		if rank[bi] != rank[bj] {
			return rank[bi] < rank[bj]
		}
		return out[i] < out[j]
	})
	return out
}

func partitionBase(name string) string {
	return strings.TrimSuffix(strings.TrimSuffix(name, "_a"), "_b")
}

// buildRollbackPlan 生成手工救援命令顺序（纯生成，不执行）。
func buildRollbackPlan(m *backupManifest, backupDir string) []string {
	plan := []string{
		"救援前提：手机保持在 fastboot 模式、数据线不要拔、电量充足；半刷状态绝不重启、绝不拔线，先按下面顺序把原厂镜像整套刷回再重启",
		"fastboot devices  # 必须恰好一台，且序列号与备份目录一致，多台先拔掉多余设备",
		"fastboot getvar product  # 核对机型与备份 manifest 的 device 一致",
		"fastboot getvar current-slot  # 核对当前槽位；双槽备份按 _a/_b 分别刷对应槽，不要把 a 槽镜像刷到 b 槽",
	}
	names := make([]string, 0, len(m.Partitions))
	for name := range m.Partitions {
		names = append(names, name)
	}
	for _, name := range sortedPartitionNames(names) {
		plan = append(plan, fmt.Sprintf("fastboot flash %s %s", name,
			filepath.Join(backupDir, m.Partitions[name].File)))
	}
	plan = append(plan,
		"任一分区刷写失败：保持 fastboot 连接不要重启，检查数据线/驱动后重试同一分区；主副本文件损坏时改用同级 .copy 第二副本的同名文件",
		"全部刷回且无报错后才执行 fastboot reboot；不要执行 erase/format，不要加 --disable-verity/--disable-verification 改 vbmeta",
		"刷回后仍进不了系统：停手，保留本 journal 与备份目录，联系客服走官方固件救援，不要反复乱刷其它版本镜像",
	)
	return plan
}

// writeFlashJournal 生成/更新 journal 并写入主目录与第二副本目录。
// 重复校验时保留同分区同哈希的既有步骤状态，不抹掉手工刷机记录。
func writeFlashJournal(target, copyDir string, snap detectSnapshot, manifest *backupManifest, scan backupScan) (*flashJournal, error) {
	now := time.Now().Format(time.RFC3339)
	journal := &flashJournal{
		Version: 1, Device: snap.Device, Serial: snap.Serial, Fingerprint: snap.Fingerprint,
		BackupDir: target, CopyDir: copyDir, CreatedAt: now, UpdatedAt: now,
		ExecutionWired: false,
		Note:           "结构化刷机执行接口未接入：本 journal 只记录计划与手工步骤状态，不自动刷入、不自动回滚；失败按 rescue_plan 手工刷回，半刷绝不重启",
		RescuePlan:     buildRollbackPlan(manifest, target),
	}
	if old, err := loadFlashJournal(target); err == nil && old.Serial == snap.Serial &&
		old.Fingerprint == snap.Fingerprint {
		journal.CreatedAt = old.CreatedAt
		oldSteps := map[string]journalStep{}
		for _, s := range old.Steps {
			oldSteps[s.Partition] = s
		}
		for _, name := range sortedPartitionNames(scan.Names) {
			f := scan.Found[name]
			step := journalStep{Partition: name, File: filepath.Base(f.Path),
				SHA256: f.SHA256, Size: f.Size, Status: "planned"}
			if prev, ok := oldSteps[name]; ok && prev.SHA256 == f.SHA256 {
				step.Status, step.UpdatedAt, step.Note = prev.Status, prev.UpdatedAt, prev.Note
			}
			journal.Steps = append(journal.Steps, step)
		}
	} else {
		for _, name := range sortedPartitionNames(scan.Names) {
			f := scan.Found[name]
			journal.Steps = append(journal.Steps, journalStep{Partition: name,
				File: filepath.Base(f.Path), SHA256: f.SHA256, Size: f.Size, Status: "planned"})
		}
	}
	if err := writeJSONAtomic(filepath.Join(target, flashJournalName), journal); err != nil {
		return nil, err
	}
	if copyDir != "" {
		if err := writeJSONAtomic(filepath.Join(copyDir, flashJournalName), journal); err != nil {
			return nil, err
		}
	}
	return journal, nil
}

func loadFlashJournal(dir string) (*flashJournal, error) {
	data, err := os.ReadFile(filepath.Join(dir, flashJournalName))
	if err != nil {
		return nil, err
	}
	var j flashJournal
	if err := json.Unmarshal(data, &j); err != nil {
		return nil, err
	}
	if j.Version != 1 {
		return nil, fmt.Errorf("unsupported journal version %d", j.Version)
	}
	return &j, nil
}

// handleFlashJournal 查询刷写 journal 与救援计划。
// 无 dir 时查当前备份绑定；带 dir 时直读该备份目录的 journal
// （exe 重启后绑定丢失也能查救援路径）。只读，不执行任何刷机命令。
func handleFlashJournal(w http.ResponseWriter, r *http.Request) {
	if !tokenOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !guardRemoteReadOnly(w, "查看刷写 journal 与救援计划") {
		return
	}
	dir := strings.TrimSpace(r.URL.Query().Get("dir"))
	if dir == "" {
		if bind := getBackupBinding(); bind != nil {
			dir = bind.Dir
		}
	}
	if dir == "" {
		writeJSON(w, map[string]any{"ok": false, "flash_execution_wired": false,
			"error":   "no verified backup binding: pass ?dir=<backup/<device>_<serial>> or run /phone/backup/verify first",
			"warning": "半刷状态绝不重启、绝不拔线；保持 fastboot 连接，按备份目录 flash-journal.json 的 rescue_plan 手工刷回原厂镜像"})
		return
	}
	journal, err := loadFlashJournal(dir)
	if err != nil {
		writeJSON(w, map[string]any{"ok": false, "dir": dir, "flash_execution_wired": false,
			"error":   "flash journal not readable: " + err.Error(),
			"warning": "半刷状态绝不重启、绝不拔线；保持 fastboot 连接，联系客服确认备份目录后再刷回"})
		return
	}
	writeJSON(w, map[string]any{"ok": true, "journal": journal,
		"flash_execution_wired": false,
		"warning":               "自动刷入/自动回滚未实现：按 rescue_plan 手工执行，半刷绝不重启"})
}

// handleFlashJournalStep 登记手工刷机一步的状态（只记录，不执行）。
// 登记 running/done 前复核单设备+电量门禁；登记 failed/planned
// 不设门禁（记录失败本身不能被电量/连接状态挡住）。
func handleFlashJournalStep(w http.ResponseWriter, r *http.Request) {
	if !tokenOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Partition string `json:"partition"`
		Status    string `json:"status"`
		Note      string `json:"note"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		http.Error(w, "bad request: invalid json body", http.StatusBadRequest)
		return
	}
	req.Partition = strings.ToLower(strings.TrimSpace(req.Partition))
	req.Status = strings.ToLower(strings.TrimSpace(req.Status))
	switch req.Status {
	case "planned", "running", "done", "failed":
	default:
		http.Error(w, "bad request: status must be planned/running/done/failed", http.StatusBadRequest)
		return
	}
	if !guardRemote(w, "登记刷写 journal 步骤："+req.Partition+"="+req.Status) {
		return
	}
	defer beginRemoteOp()()
	phoneStateMu.Lock()
	defer phoneStateMu.Unlock()
	bind := getBackupBinding()
	if bind == nil || time.Since(bind.VerifiedAt) >= 2*time.Hour {
		writeJSON(w, map[string]any{"ok": false, "flash_execution_wired": false,
			"error": "no valid backup binding: run /phone/detect and /phone/backup/verify first"})
		return
	}
	if req.Status == "running" || req.Status == "done" {
		if err := batteryGateError(getDetectSnapshot()); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		rctx, rcancel := remoteContext(r.Context())
		_, err := checkSingleDevice(rctx, bind.Serial, true)
		rcancel()
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": "single device check failed: " + err.Error()})
			return
		}
	}
	journal, err := loadFlashJournal(bind.Dir)
	if err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": "flash journal not readable: " + err.Error()})
		return
	}
	found := false
	for i := range journal.Steps {
		if journal.Steps[i].Partition == req.Partition {
			journal.Steps[i].Status = req.Status
			journal.Steps[i].UpdatedAt = time.Now().Format(time.RFC3339)
			note := strings.TrimSpace(req.Note)
			if runes := []rune(note); len(runes) > 200 {
				note = string(runes[:200])
			}
			journal.Steps[i].Note = note
			found = true
		}
	}
	if !found {
		writeJSON(w, map[string]any{"ok": false, "error": "partition not in journal plan: " + req.Partition})
		return
	}
	journal.UpdatedAt = time.Now().Format(time.RFC3339)
	if err := writeJSONAtomic(filepath.Join(bind.Dir, flashJournalName), journal); err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": "write flash journal failed: " + err.Error()})
		return
	}
	if bind.CopyDir != "" {
		// 第二副本 journal 同步失败不回滚主记录，但要明确报出。
		if err := writeJSONAtomic(filepath.Join(bind.CopyDir, flashJournalName), journal); err != nil {
			writeJSON(w, map[string]any{"ok": false, "journal": journal,
				"error": "journal saved to backup dir but second copy sync failed: " + err.Error()})
			return
		}
	}
	resp := map[string]any{"ok": true, "journal": journal, "flash_execution_wired": false}
	if req.Status == "failed" {
		resp["warning"] = "刷写失败：保持 fastboot 连接，绝不重启、绝不拔线，按 rescue_plan 顺序手工刷回原厂镜像，全部成功后才重启"
		resp["rescue_plan"] = journal.RescuePlan
	}
	writeJSON(w, resp)
}

func getBackupBinding() *backupBinding {
	backupBindMu.Lock()
	defer backupBindMu.Unlock()
	if backupBind == nil {
		return nil
	}
	cp := *backupBind
	return &cp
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
	base := partitionBase(part)
	switch base {
	case "boot", "init_boot", "recovery":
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
	case "dtbo":
		// DTBO 魔数 0xD7B7AB1E（大端存储）
		if len(head) < 4 || head[0] != 0xD7 || head[1] != 0xB7 || head[2] != 0xAB || head[3] != 0x1E {
			entry["error"] = "bad magic, not a dtbo image"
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
	Device      string
	Serial      string
	Fingerprint string
	Dir         string
	CopyDir     string
	Partitions  []string // 条目名，含 boot_a 等槽位
	Hashes      map[string]string
	Sizes       map[string]int64
	Files       map[string]string
	VerifiedAt  time.Time
}

var (
	backupBindMu sync.Mutex
	backupBind   *backupBinding
	lastDetect   detectSnapshot
	flashMu      sync.Mutex
	flashSt      = flashStageState{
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

// recheckBackupBindingHashes 进入 flash 阶段前重新哈希绑定目录与
// 第二副本的镜像并复核 manifest：校验通过后文件被替换/损坏/删掉、
// manifest 被改、fingerprint 与绑定不一致都不能再放行。失败即作废绑定。
func recheckBackupBindingHashes(ctx context.Context) bool {
	bind := getBackupBinding()
	if bind == nil || time.Since(bind.VerifiedAt) >= 2*time.Hour {
		return false
	}
	manifest, exists, err := loadBackupManifest(bind.Dir)
	if err != nil || !exists || manifest.Serial != bind.Serial ||
		!strings.EqualFold(manifest.Device, bind.Device) ||
		manifest.Fingerprint != bind.Fingerprint {
		clearBackupBinding()
		return false
	}
	for _, part := range bind.Partitions {
		want, ok := bind.Hashes[part]
		if !ok || want == "" {
			clearBackupBinding()
			return false
		}
		if mp, ok := manifest.Partitions[part]; !ok || mp.SHA256 != want ||
			(bind.Sizes != nil && mp.Size != bind.Sizes[part]) {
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
		// 第二副本同样复核：副本坏了说明冗余已失效，不能装作还有备份。
		if bind.CopyDir != "" {
			copyPath := findPartitionFile(bind.CopyDir, part)
			if copyPath == "" {
				clearBackupBinding()
				return false
			}
			copyEntry := verifyPartitionImageCtx(ctx, part, copyPath)
			if copyEntry["valid"] != true || copyEntry["sha256"] != want {
				clearBackupBinding()
				return false
			}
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
		// 纵深防御：即使将来开放结构化刷机，标记 flash running/done
		// 前仍须过电量+单设备门禁（当前 guarded 层已先行拒绝这两态，
		// blocked/error 登记不受电量/连接状态阻挡）。
		if req.Status == "running" || req.Status == "done" {
			if err := batteryGateError(getDetectSnapshot()); err != nil {
				writeJSON(w, map[string]any{"ok": false, "error": err.Error(), "stage": getFlashStage()})
				return
			}
			rctx, rcancel := remoteContext(r.Context())
			bind := getBackupBinding()
			serial := ""
			if bind != nil {
				serial = bind.Serial
			}
			_, err := checkSingleDevice(rctx, serial, true)
			rcancel()
			if err != nil {
				writeJSON(w, map[string]any{"ok": false,
					"error": "single device check failed: " + err.Error(), "stage": getFlashStage()})
				return
			}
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
