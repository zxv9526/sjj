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
	"regexp"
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
// 宽松版只供展示/提示；任何放行判定必须用 parseDeviceListStrict，
// 宽松版会把解析不了的行当不存在，可能把第二台手机藏掉。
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

var adbDeviceStates = map[string]bool{
	"device": true, "unauthorized": true, "offline": true,
	"recovery": true, "sideload": true, "bootloader": true,
	"host": true, "rescue": true, "authorizing": true,
	"connecting": true, "detached": true,
}

// parseDeviceListStrict 严格解析 devices 输出：工具报错/超时由调用方
// 以 err 传入判定，这里再兜解析层——输出截断、adb 缺表头、任一行
// 序列号非法/状态未知/同序列号重复都返回 error。调用方必须把
// error 当“设备数未知”拒绝继续，绝不能当 0 台（fail closed）：
// 解析不了的那行很可能正是第二台手机。
func parseDeviceListStrict(out, kind string) ([]map[string]string, error) {
	if strings.Contains(out, "(output truncated)") {
		return nil, fmt.Errorf("%s devices output truncated: device count unknown", kind)
	}
	list := []map[string]string{}
	seen := map[string]bool{}
	headerSeen := kind != "adb"
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "* daemon") {
			continue
		}
		if kind == "adb" && line == "List of devices attached" {
			headerSeen = true
			continue
		}
		f := strings.Fields(line)
		if len(f) < 2 || !validSerial(f[0]) {
			return nil, fmt.Errorf("%s devices output unparseable line %q: device count unknown", kind, line)
		}
		state := strings.ToLower(f[1])
		if kind == "adb" && !adbDeviceStates[state] {
			return nil, fmt.Errorf("adb devices unknown state %q for %s: device count unknown", f[1], f[0])
		}
		if kind == "fastboot" && state != "fastboot" && state != "fastbootd" {
			return nil, fmt.Errorf("fastboot devices unknown state %q for %s: device count unknown", f[1], f[0])
		}
		if seen[f[0]] {
			return nil, fmt.Errorf("%s devices duplicate serial %s: device count unknown", kind, f[0])
		}
		seen[f[0]] = true
		list = append(list, map[string]string{"serial": f[0], "state": state})
	}
	if !headerSeen {
		return nil, fmt.Errorf("adb devices output missing header: device count unknown")
	}
	return list, nil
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
	Version      string // incremental/display/release 任一可读版本串
	Slot         string // "a"/"b"（A/B 机型当前槽）或 "none"（明确非 A/B）
	SlotKnown    bool   // false=槽位读不到/读不懂，备份绑定拒绝
	ABUpdate     bool
	Battery      int
	BatteryKnown bool
	// UnlockState unlocked/locked/unknown：由 detect 读到的
	// ro.boot.flash.locked / vbmeta.device_state /
	// verifiedbootstate 综合判定，冲突或读不到一律 unknown。
	// flash plan 门禁只放行 unlocked（见 unlockGateError）。
	UnlockState string
	// DevicePartitions 实际分区表（by-name 列表归一化的分区基名，
	// 如 boot/init_boot/vbmeta/super）；PartitionsKnown=false 表示
	// 分区表读不到/不可信，必需备份按最严的 boot+init_boot+vbmeta
	// 要求（fail closed），不猜机型没有某分区。
	DevicePartitions []string
	PartitionsKnown  bool
	At               time.Time
}

// unlockStateFromProps 综合判定 Bootloader 解锁状态。信号：
// ro.boot.flash.locked 0=unlocked/1=locked；
// ro.boot.vbmeta.device_state unlocked/locked；
// ro.boot.verifiedbootstate orange=unlocked、green/yellow=locked、
// red=验证失败（按 unknown）。sys.oem_unlock_allowed 只是“允许
// 解锁”开关、不是已解锁，不作信号。信号冲突/全无一律 unknown。
func unlockStateFromProps(props map[string]string) string {
	vote := ""
	conflict := false
	add := func(v string) {
		if v == "" {
			return
		}
		if vote == "" {
			vote = v
		} else if vote != v {
			conflict = true
		}
	}
	switch strings.ToLower(strings.TrimSpace(props["ro.boot.flash.locked"])) {
	case "0":
		add("unlocked")
	case "1":
		add("locked")
	}
	switch strings.ToLower(strings.TrimSpace(props["ro.boot.vbmeta.device_state"])) {
	case "unlocked":
		add("unlocked")
	case "locked":
		add("locked")
	}
	switch strings.ToLower(strings.TrimSpace(props["ro.boot.verifiedbootstate"])) {
	case "orange":
		add("unlocked")
	case "green", "yellow":
		add("locked")
	case "red":
		conflict = true
	}
	if conflict || vote == "" {
		return "unknown"
	}
	return vote
}

// unlockGateError flash plan 解锁门禁：只有明确 unlocked 放行，
// locked/unknown/空一律拒绝（fail closed）。锁定状态刷入会被
// Bootloader 拒绝甚至触发验证失败，状态不明不能赌。
func unlockGateError(snap detectSnapshot) error {
	switch snap.UnlockState {
	case "unlocked":
		return nil
	case "locked":
		return fmt.Errorf("bootloader is locked: unlock it first (unlocking wipes all data), then re-run /phone/detect")
	default:
		return fmt.Errorf("bootloader unlock state unknown: re-run /phone/detect and ensure ro.boot.flash.locked/vbmeta.device_state/verifiedbootstate are readable and consistent")
	}
}

var partitionNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]*$`)

// parsePartitionTable 解析 `ls -1 /dev/block/by-name` 输出为分区
// 基名集合（boot_a/boot_b 归一为 boot）。可信条件：条目足够多、
// 含 boot、且含 super/system/vendor/product/userdata 之一；
// 否则视为读不到（known=false），调用方按最严必需清单 fail closed，
// 不能凭一份残缺列表断定机型没有 init_boot/vbmeta。
func parsePartitionTable(out string) ([]string, bool) {
	lower := strings.ToLower(out)
	if strings.Contains(lower, "permission denied") ||
		strings.Contains(lower, "no such file") ||
		strings.Contains(lower, "not found") {
		return nil, false
	}
	bases := map[string]bool{}
	raw := 0
	for _, line := range strings.Split(out, "\n") {
		name := strings.ToLower(strings.TrimSpace(line))
		if name == "" || !partitionNameRe.MatchString(name) {
			continue
		}
		raw++
		bases[partitionBase(name)] = true
	}
	anchor := bases["super"] || bases["system"] || bases["vendor"] ||
		bases["product"] || bases["userdata"]
	if raw < 8 || !bases["boot"] || !anchor {
		return nil, false
	}
	parts := make([]string, 0, len(bases))
	for b := range bases {
		parts = append(parts, b)
	}
	sort.Strings(parts)
	return parts, true
}

// hasDevicePartition 机型实际分区表是否含该分区基名；
// known=false 表示分区表不可信，不能据此放宽。
func (snap detectSnapshot) hasDevicePartition(base string) (present, known bool) {
	if !snap.PartitionsKnown {
		return false, false
	}
	for _, p := range snap.DevicePartitions {
		if p == base {
			return true, true
		}
	}
	return false, true
}

// requiredBackupPartitionsFor 按机型档案（detect 快照）定必需备份：
// 分区表可信时 boot 必需，init_boot/vbmeta 仅在机型实际有该
// 分区时必需（老机型/无 AVB 机型不再永远过不了）；分区表读不到
// 时维持 boot+init_boot+vbmeta 全必需（fail closed，不猜）。
func requiredBackupPartitionsFor(snap detectSnapshot) []string {
	if !snap.PartitionsKnown {
		return append([]string{}, requiredBackupPartitions...)
	}
	req := []string{"boot"}
	for _, p := range []string{"init_boot", "vbmeta"} {
		if present, _ := snap.hasDevicePartition(p); present {
			req = append(req, p)
		}
	}
	return req
}

func sameStringSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	set := map[string]bool{}
	for _, s := range a {
		set[s] = true
	}
	for _, s := range b {
		if !set[s] {
			return false
		}
	}
	return true
}

// slotFromProps 由 ro.build.slot_suffix + ro.build.ab_update 判定槽位。
// slot_suffix=_a/_b 是 A/B 当前槽；ab_update 明确 false 是非 A/B；
// 两者都读不到或值不认识一律 unknown（调用方 fail closed），
// 不能猜当前槽——猜错会把 a 槽备份当 b 槽的救援镜像。
func slotFromProps(props map[string]string) (slot string, known, ab bool) {
	switch strings.ToLower(strings.TrimSpace(props["ro.build.slot_suffix"])) {
	case "_a", "a":
		return "a", true, true
	case "_b", "b":
		return "b", true, true
	case "":
		// 继续看 ab_update
	default:
		return "", false, false
	}
	switch strings.ToLower(strings.TrimSpace(props["ro.build.ab_update"])) {
	case "true", "1":
		// 是 A/B 却读不到当前槽：同样 unknown。
		return "", false, true
	case "false", "0":
		return "none", true, false
	}
	return "", false, false
}

// detectBindingError 备份绑定要求 detect 快照字段齐全：序列号/机型
// 代号/机型名/fingerprint/槽位任一缺失都拒绝（fail closed），
// 传参不能替代。Version 与 fingerprint 二选一已有 fingerprint
// 兜底，Version 读到则一并绑定复核（见 checkManifestAgainst）。
func detectBindingError(snap detectSnapshot) error {
	var missing []string
	if snap.Serial == "" {
		missing = append(missing, "serial")
	}
	if snap.Device == "" {
		missing = append(missing, "device")
	}
	if snap.Model == "" {
		missing = append(missing, "model")
	}
	if snap.Fingerprint == "" {
		missing = append(missing, "fingerprint")
	}
	if !snap.SlotKnown || snap.Slot == "" {
		missing = append(missing, "slot")
	}
	if len(missing) > 0 {
		return fmt.Errorf("detect incomplete (%s unreadable): run /phone/detect first and ensure model/serial/fingerprint/slot are readable",
			strings.Join(missing, "/"))
	}
	return nil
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

// detectFreshError detect 快照新鲜度门禁：超过 detectFreshWindow
// （30 分钟）或无时间戳都拒绝，电量/fingerprint 可能已变，须重新 detect。
// flash plan / journal 登记 running|done / stage flash running|done 共用。
func detectFreshError(snap detectSnapshot) error {
	if snap.At.IsZero() || time.Since(snap.At) > detectFreshWindow {
		return fmt.Errorf("detect snapshot stale (older than %s): run /phone/detect again", detectFreshWindow)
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
	// ADBErr/FastbootErr 非空表示该工具超时/报错/输出解析失败：
	// 设备数未知，绝不等于 0 台。旧实现吞掉错误把超时当空列表，
	// adb 超时+fastboot 一台时合计恰好 1 台会误放行。
	ADBErr, FastbootErr error
	ADBRaw, FastbootRaw string
}

// err 任一工具枚举失败即整体未知（fail closed）。
func (l deviceLists) err() error {
	if l.ADBErr != nil {
		return l.ADBErr
	}
	return l.FastbootErr
}

// listDevicesFn 枚举 adb+fastboot 设备；变量形式便于测试注入，
// 生产实现跑真实工具。工具缺失时 Found=false，门禁按读不到拒绝；
// 工具超时/报错/解析失败记 Err，门禁同样拒绝且不报 0 台。
var listDevicesFn = func(ctx context.Context) deviceLists {
	adb, fb := findTool("adb"), findTool("fastboot")
	lists := deviceLists{ADBFound: adb != "", FastbootFound: fb != "",
		ADB: []map[string]string{}, Fastboot: []map[string]string{}}
	if adb != "" {
		out, err := runToolErr(ctx, 15*time.Second, adb, "devices")
		lists.ADBRaw = out
		if err != nil {
			lists.ADBErr = fmt.Errorf("adb devices failed (%v): device count unknown, refusing to continue", err)
		} else if lists.ADB, err = parseDeviceListStrict(out, "adb"); err != nil {
			lists.ADBErr = err
		}
	}
	if fb != "" {
		out, err := runToolErr(ctx, 15*time.Second, fb, "devices")
		lists.FastbootRaw = out
		if err != nil {
			lists.FastbootErr = fmt.Errorf("fastboot devices failed (%v): device count unknown, refusing to continue", err)
		} else if lists.Fastboot, err = parseDeviceListStrict(out, "fastboot"); err != nil {
			lists.FastbootErr = err
		}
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
	if err := lists.err(); err != nil {
		// 超时/解析失败不等于 0 台：另一台可能就藏在没读到的列表里。
		return "", err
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
	lists := listDevicesFn(ctx)
	adbOut, fbOut := lists.ADBRaw, lists.FastbootRaw
	adbList, fbList := lists.ADB, lists.Fastboot
	if adbList == nil {
		adbList = []map[string]string{}
	}
	if fbList == nil {
		fbList = []map[string]string{}
	}
	// 枚举超时/解析失败：设备数未知，single_device 必须报 false，
	// total_devices 只作已解析到的下限并带 device_list_error 说明。
	listErr := lists.err()
	if (!lists.ADBFound || !lists.FastbootFound) && listErr == nil {
		listErr = fmt.Errorf("adb/fastboot tool missing: device count unknown")
	}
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
		"adb_found": lists.ADBFound, "fastboot_found": lists.FastbootFound,
		"adb_state": adbState, "fastboot_state": "none",
		"adb_devices": adbOut, "adb_device_list": adbList,
		"fastboot_devices": fbOut, "fastboot_device_list": fbList,
		"total_devices": totalDevices,
		"single_device": listErr == nil && totalDevices == 1,
		"battery_level": nil, "battery_ok": false,
		"battery_min_percent": minBatteryPercent,
		"version":             version,
	}
	if listErr != nil {
		resp["device_list_error"] = listErr.Error()
		resp["device_count_unknown"] = true
		if adbState == "none" && lists.ADBErr != nil {
			resp["adb_state"] = "unknown"
		}
	}
	// 恰好一台且枚举可信、在系统内时读电量，客服提前知道要不要先充电。
	if listErr == nil && totalDevices == 1 && ready == 1 && adb != "" {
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
	// 手机在 fastboot 模式时补关键信息，刷机前核对型号/解锁/槽位。
	// fastboot 枚举本身失败时状态报 unknown，不报 single/none。
	if lists.FastbootErr != nil {
		resp["fastboot_state"] = "unknown"
	} else if len(fbList) > 1 {
		// 多台 fastboot 设备：拒绝盲操作，让客服确认只留一台
		resp["fastboot_state"] = "multiple"
	} else if fb != "" && len(fbList) == 1 && listErr == nil {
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
	adb, fb := findTool("adb"), findTool("fastboot")
	if adb == "" || fb == "" {
		// 缺任一工具就无法确认合计台数，detect 不写快照（fail closed）。
		updateFlashStage("detect", "blocked", "电脑缺少 adb/fastboot 工具，无法确认只连接了一台手机")
		writeJSON(w, map[string]any{"error": "adb/fastboot not found: cannot confirm single device",
			"adb_found": adb != "", "fastboot_found": fb != "", "single_device": false,
			"device_count_unknown": true, "props": map[string]string{}})
		return
	}
	lists := listDevicesFn(ctx)
	devices, list := lists.ADBRaw, lists.ADB
	fbOut, fbList := lists.FastbootRaw, lists.Fastboot
	if list == nil {
		list = []map[string]string{}
	}
	if fbList == nil {
		fbList = []map[string]string{}
	}
	if err := lists.err(); err != nil {
		// 工具超时/解析失败不等于 0 台：不写 detect 快照、不报
		// single_device，拒绝继续（第二台可能藏在没读到的列表里）。
		updateFlashStage("detect", "blocked", "手机枚举失败（工具超时或输出无法解析），无法确认只连接了一台，请重新插拔后重试")
		writeJSON(w, map[string]any{"adb_state": "unknown", "error": err.Error(),
			"device_count_unknown": true, "single_device": false,
			"adb_devices": devices, "adb_device_list": list,
			"fastboot_devices": fbOut, "fastboot_device_list": fbList,
			"props": map[string]string{}})
		return
	}
	var ready []string
	state := "none"
	for _, dev := range list {
		if dev["state"] == "device" {
			ready = append(ready, dev["serial"])
		} else if state == "none" {
			state = dev["state"] // unauthorized / offline
		}
	}
	if len(list)+len(fbList) > 1 {
		// 多台手机同时连接（含第二台 unauthorized/offline、或一台
		// adb 一台 fastboot）：不猜，防备份/刷机串到另一台。
		updateFlashStage("detect", "blocked", "检测到多台设备，请只留一台手机")
		writeJSON(w, map[string]any{"adb_state": "multiple", "adb_devices": devices, "adb_device_list": list,
			"fastboot_devices": fbOut, "fastboot_device_list": fbList,
			"total_devices": len(list) + len(fbList), "single_device": false, "props": map[string]string{}})
		return
	}
	if len(ready) == 0 {
		// adb 无可用设备时看一眼 fastboot：手机可能已经在 fastboot 模式，
		// 不能误报成“等 USB 调试授权”让客户白等。
		if len(fbList) == 1 {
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
		}
		updateFlashStage("detect", "blocked", "等待连接手机或授权 USB 调试（"+state+"）")
		writeJSON(w, map[string]any{"adb_state": state, "adb_devices": devices, "adb_device_list": list,
			"fastboot_devices": fbOut, "fastboot_device_list": fbList,
			"total_devices": len(list) + len(fbList), "single_device": false, "props": map[string]string{}})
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
	model := strings.TrimSpace(props["ro.product.model"])
	version := strings.TrimSpace(props["ro.build.version.incremental"])
	if version == "" {
		version = strings.TrimSpace(props["ro.build.display.id"])
	}
	if version == "" {
		version = strings.TrimSpace(props["ro.build.version.release"])
	}
	slot, slotKnown, abUpdate := slotFromProps(props)
	unlockState := unlockStateFromProps(props)
	// 实际分区表：by-name 列表决定 init_boot/vbmeta 是否为该机型
	// 必需备份；读不到/不可信标 known=false，必需清单按最严要求。
	var devicePartitions []string
	partitionsKnown := false
	for _, byName := range []string{"/dev/block/by-name", "/dev/block/bootdevice/by-name"} {
		if out, err := runToolErr(ctx, 8*time.Second, adb, "-s", serial, "shell", "ls", "-1", byName); err == nil {
			if parts, known := parsePartitionTable(out); known {
				devicePartitions, partitionsKnown = parts, true
				break
			}
		}
	}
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
	requiredNow := requiredBackupPartitionsFor(detectSnapshot{
		DevicePartitions: devicePartitions, PartitionsKnown: partitionsKnown})
	bindMismatch := backupBind != nil && (backupBind.Serial != serial ||
		(len(backupBind.RequiredPartitions) > 0 &&
			!sameStringSet(backupBind.RequiredPartitions, requiredNow)) ||
		backupBind.Device == "" || !strings.EqualFold(backupBind.Device, device) ||
		backupBind.Fingerprint == "" || backupBind.Fingerprint != fingerprint ||
		backupBind.Model == "" || backupBind.Model != model ||
		backupBind.Slot == "" || !slotKnown || backupBind.Slot != slot ||
		(backupBind.Version != "" && backupBind.Version != version))
	if serialChanged || bindMismatch {
		backupBind = nil
	}
	// device/fingerprint/model/slot 读不到就置空/标未知：不能留上一台
	// 的值凑数，备份校验要求本次 detect 字段齐全（detectBindingError）。
	lastDetect = detectSnapshot{
		Serial: serial, Device: device, Fingerprint: fingerprint,
		Model: model, Version: version,
		Slot: slot, SlotKnown: slotKnown, ABUpdate: abUpdate,
		Battery: battery, BatteryKnown: batteryKnown,
		UnlockState: unlockState, DevicePartitions: devicePartitions,
		PartitionsKnown: partitionsKnown, At: time.Now(),
	}
	backupBindMu.Unlock()
	if serialChanged || bindMismatch {
		flashMu.Lock()
		flashSt.BackupVerified = false
		flashMu.Unlock()
	}
	switch {
	case device == "" || fingerprint == "" || model == "" || !slotKnown:
		updateFlashStage("detect", "blocked", "手机机型/版本/槽位读取不全，备份校验将被拒绝，请重新插拔并授权 USB 调试后重试")
	case !batteryKnown:
		updateFlashStage("detect", "blocked", "读不到手机电量，备份校验/刷机将被拒绝，请检查连接后重新检测")
	case battery < minBatteryPercent:
		updateFlashStage("detect", "blocked", fmt.Sprintf("手机电量 %d%% 低于 %d%%，请先充电再备份校验/刷机", battery, minBatteryPercent))
	case unlockState != "unlocked":
		updateFlashStage("detect", "blocked", "Bootloader 未解锁或解锁状态未知（"+unlockState+"），刷机计划将被拒绝；备份校验可继续，解锁会清空数据请先备份")
	default:
		updateFlashStage("detect", "done", strings.TrimSpace(props["ro.product.model"]+" ("+device+")"))
	}
	var batteryLevel any
	if batteryKnown {
		batteryLevel = battery
	}
	writeJSON(w, map[string]any{"adb_state": "device", "serial": serial, "device": device,
		"model": model, "version": version, "slot": slot, "slot_known": slotKnown,
		"ab_update":   abUpdate,
		"fingerprint": fingerprint, "props": props, "adb_devices": devices, "adb_device_list": list,
		"total_devices": 1, "single_device": true,
		"battery_level": batteryLevel, "battery_ok": batteryKnown && battery >= minBatteryPercent,
		"battery_min_percent": minBatteryPercent,
		"unlock_state":        unlockState, "device_partitions": devicePartitions,
		"partition_table_known":      partitionsKnown,
		"required_backup_partitions": requiredNow})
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
		PlanID  string      `json:"plan_id"`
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
	if req.Danger && (strings.TrimSpace(req.PlanID) != "" ||
		(req.Plan != nil && req.Plan.Op == "phone_flash")) {
		// phone_flash 确认只能引用 dry-run 已保存的服务端计划：
		// 客服另拼参数、计划被新计划顶替或已过期一律拒绝，
		// 弹窗文案从已保存计划渲染，参数以服务端对象为准。
		planID := strings.TrimSpace(req.PlanID)
		if req.Plan != nil {
			if err := req.Plan.validate(); err != nil {
				http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
				return
			}
			if planID == "" {
				planID = req.Plan.planID()
			} else if planID != req.Plan.planID() {
				http.Error(w, "bad request: plan_id does not match plan", http.StatusBadRequest)
				return
			}
		}
		stored, _, ok := getStoredFlashPlan(planID)
		if !ok {
			http.Error(w, "bad request: flash plan not found or expired: regenerate via /phone/flash/plan first", http.StatusBadRequest)
			return
		}
		snap := getDetectSnapshot()
		if snap.Serial != stored.Serial {
			http.Error(w, "bad request: detected serial does not match flash plan: re-run /phone/detect and /phone/flash/plan", http.StatusBadRequest)
			return
		}
		if err := unlockGateError(snap); err != nil {
			http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
			return
		}
		req.Plan = stored
		req.Title, req.Body, req.Confirm = renderPlanText(req.Plan, req.Note)
	} else if req.Danger && req.Plan != nil {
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
	instructRejectedID = 0
	instructRejectedAt = time.Time{}
	instructCreatedAt = time.Now()
	instructAckedAt = time.Time{}
	id := instructID
	planID := instructPlanID
	expiresAt := instructExpiresAtLocked()
	instructMu.Unlock()
	// danger_wired=false：确认尚未接入任何真实刷机接口（真刷未开放，
	// 只有 /phone/flash/plan dry-run），不得假装确认已把关刷机。
	writeJSON(w, map[string]any{"ok": true, "id": id, "plan_id": planID,
		"deprecated": deprecated, "expires_at": expiresAt,
		"danger_wired": false, "flash_execution_wired": false})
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

// invalidateDangerAckOnPause 客户暂停即撤销待确认或已给出的 danger 弹窗：
// 恢复后客服必须重新推送弹窗、客户重新确认，不能拿暂停前的弹窗/确认继续。
func invalidateDangerAckOnPause() {
	instructMu.Lock()
	defer instructMu.Unlock()
	if instructDanger && instructID > 0 && !instructConsumed {
		instructConsumed = true
		instructRejectedID = instructID
		instructRejectedAt = time.Now()
	}
}

// danger 确认一次一用且会过期：与 planAckTTL/flashPlanTTL 统一 5 分钟——
// 弹窗推送后 5 分钟内须确认，确认后 5 分钟内须被消费，
// 消费/过期后必须重新推送确认。
const (
	dangerAckWindow     = 5 * time.Minute
	dangerConfirmWindow = 5 * time.Minute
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

// ackInstruct 本地 UI 点击确认时调用；已拒绝/过期/已消费则拒绝。
// 拒绝检查放在核心层（不只靠 UI 入口）：客户点过拒绝后，任何
// 路径都不能再把同一弹窗确认回来。
func ackInstruct(id int) (string, bool) {
	instructMu.Lock()
	defer instructMu.Unlock()
	if id <= 0 || id != instructID || instructRejectedLocked() ||
		instructConsumed || instructExpiredLocked(time.Now()) {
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
	if id <= 0 || id != instructID || !instructDanger ||
		instructRejectedLocked() || !instructAckedLocked(now) {
		return false
	}
	instructConsumed = true
	return true
}

// instructExpiresAtLocked 当前弹窗的过期时刻（RFC3339，空=无弹窗/
// 非 danger 不设过期）。未确认按推送后 dangerAckWindow，已确认按
// 确认后 dangerConfirmWindow，与 instructExpiredLocked 同口径。
func instructExpiresAtLocked() string {
	if !instructDanger || instructID == 0 {
		return ""
	}
	if instructAcked && !instructAckedAt.IsZero() {
		return instructAckedAt.Add(dangerConfirmWindow).Format(time.RFC3339)
	}
	if !instructCreatedAt.IsZero() {
		return instructCreatedAt.Add(dangerAckWindow).Format(time.RFC3339)
	}
	return ""
}

func instructStatusFields() map[string]any {
	instructMu.Lock()
	defer instructMu.Unlock()
	now := time.Now()
	rejected := instructRejectedLocked()
	return map[string]any{
		"id": instructID, "acked": instructAckedLocked(now) && !rejected,
		"danger": instructDanger, "consumed": instructConsumed,
		"expired": instructExpiredLocked(now), "rejected": rejected,
		"expires_at": instructExpiresAtLocked(),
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
	// 枚举超时/解析失败时提示“未知”而不是“未检测到”：把超时当
	// 0 台会让客户误以为没插好、或掩盖第二台手机。
	var fbList, adbList []map[string]string
	if fb != "" {
		out, err := runToolErr(context.Background(), 3*time.Second, fb, "devices")
		if err != nil {
			return "手机连接状态未知（检测超时），请保持数据线连接并把配对码发给客服"
		}
		if fbList, err = parseDeviceListStrict(out, "fastboot"); err != nil {
			return "手机连接状态未知（检测结果无法解析），请把配对码发给客服"
		}
	}
	if adb != "" {
		out, err := runToolErr(context.Background(), 3*time.Second, adb, "devices")
		if err != nil {
			return "手机连接状态未知（检测超时），请保持数据线连接并把配对码发给客服"
		}
		if adbList, err = parseDeviceListStrict(out, "adb"); err != nil {
			return "手机连接状态未知（检测结果无法解析），请把配对码发给客服"
		}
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
	// 必需备份按机型档案（detect 分区表）定：无 init_boot/vbmeta
	// 的机型不要求备不存在的分区；分区表读不到时按最严三件套。
	snap := getDetectSnapshot()
	required := requiredBackupPartitionsFor(snap)
	if len(partitions) == 0 {
		partitions = append([]string{}, required...)
	}
	for i := range partitions {
		partitions[i] = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(partitions[i])), ".img")
	}
	if err := validateBackupPartitionsFor(partitions, required); err != nil {
		markBackupVerified(false, "备份校验清单不合规")
		writeJSON(w, map[string]any{"ok": false, "error": err.Error(), "partitions": partitions})
		return
	}
	// 校验前必须先成功 detect：序列号/机型代号/机型名/fingerprint/
	// 槽位任一读不到、快照过期、电量读不到或低于 50% 都拒绝，
	// 传参不能替代 detect（防没连手机/旧版本/低电量/槽位不明就拿
	// 旧备份目录绑定放行）。
	if err := detectBindingError(snap); err != nil {
		markBackupVerified(false, "请先检测手机再校验备份")
		writeJSON(w, map[string]any{"ok": false,
			"error":           "detect required before backup verify: " + err.Error(),
			"detected_serial": snap.Serial, "detected_device": snap.Device,
			"detected_model": snap.Model, "detected_fingerprint": snap.Fingerprint,
			"detected_slot": snap.Slot, "detected_version": snap.Version})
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
	// 清单里明确要求了机型实际没有的分区：直接拒绝并说明，
	// 不让客服去找不存在的 init_boot/vbmeta 镜像凑数。
	if snap.PartitionsKnown {
		for _, part := range partitions {
			if present, _ := snap.hasDevicePartition(part); !present {
				markBackupVerified(false, "校验清单含本机不存在的分区")
				writeJSON(w, map[string]any{"ok": false,
					"error":               fmt.Sprintf("partition %q not present on this device per partition table: required partitions for this device are %s", part, strings.Join(required, ",")),
					"required_partitions": required, "device_partitions": snap.DevicePartitions})
				return
			}
		}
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
	if err := rejectSymlink(base); err != nil {
		markBackupVerified(false, "备份目录是符号链接，已拒绝")
		writeJSON(w, map[string]any{"ok": false, "dir": base,
			"error": "backup base dir is a symlink, refusing: " + err.Error(), "missing": partitions})
		return
	}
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
	if err := rejectSymlink(target); err != nil {
		// 备份目录本身是符号链接：可能指向别的手机/任意位置，拒绝。
		markBackupVerified(false, "备份目录是符号链接，已拒绝")
		writeJSON(w, map[string]any{"ok": false, "dir": target,
			"error": "backup dir is a symlink, refusing: " + err.Error(),
			"files": map[string]any{}, "missing": partitions})
		return
	}
	scan := scanBackupDir(rctx, target, partitions, snap.Slot)
	resp := map[string]any{
		"ok": false, "dir": target, "base_dir": base,
		"device": device, "serial": serial, "fingerprint": snap.Fingerprint,
		"model": snap.Model, "version": snap.Version, "slot": snap.Slot,
		"battery_level": snap.Battery, "partitions": partitions,
		"scanned_partitions": scan.Names, "files": scan.Files,
		"missing": scan.Missing, "missing_optional": scan.MissingOptional,
		"missing_slots": scan.MissingSlots, "invalid": scan.Invalid,
		"required_partitions": required, "unlock_state": snap.UnlockState,
		"device_partitions":     snap.DevicePartitions,
		"partition_table_known": snap.PartitionsKnown,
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
	manifest.VersionStr, manifest.Slot = snap.Version, snap.Slot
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
	manifest.RequiredPartitions = required
	manifest.DevicePartitions = snap.DevicePartitions
	manifest.PartitionTableKnown = snap.PartitionsKnown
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
		Model: snap.Model, Version: snap.Version, Slot: snap.Slot,
		Dir: target, CopyDir: copyDir, Partitions: append([]string{}, scan.Names...),
		RequiredPartitions: required, DevicePartitions: snap.DevicePartitions,
		PartitionsKnown: snap.PartitionsKnown,
		Hashes:          hashes, Sizes: sizes, Files: files, VerifiedAt: time.Now()}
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

// rejectSymlink 路径存在且是符号链接则拒绝（不存在不算错，调用方
// 按缺失处理）。备份镜像/manifest/journal/第二副本都走这条：
// 符号链接可指向别的手机的备份或任意文件，哈希再对也不是这台
// 手机目录里的实文件，fail closed 不跟随。
func rejectSymlink(path string) error {
	st, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s is a symlink", filepath.Base(path))
	}
	return nil
}

// scanBackupDir 只扫描目标目录一层（不递归，防串到其他手机子目录），
// 双槽都校验；无槽位与带槽位文件同时存在视为歧义不放行。
// slot 是 detect 到的当前槽（a/b/none）：带槽位镜像必须覆盖当前槽，
// 只有另一槽的镜像对当前系统没有救援价值，按缺失/无效拒绝；
// 非 A/B（none）出现 _a/_b 镜像视为串包歧义拒绝。另一槽缺失仍
// 记 missing_slots 放行（当前槽可救援），但绑定记录槽位，换槽后
// detect 会作废绑定。符号链接/目录冒充镜像一律 invalid。
func scanBackupDir(ctx context.Context, target string, requested []string, slot string) backupScan {
	scan := backupScan{Found: map[string]scannedImage{}, Files: map[string]any{},
		Names: []string{}, Missing: []string{}, MissingOptional: []string{},
		MissingSlots: []string{}, Invalid: []string{}}
	want := map[string]bool{}
	for _, p := range requested {
		want[p] = true
	}
	if slot != "a" && slot != "b" && slot != "none" {
		// 槽位未知不扫描放行（正常路径已被 detectBindingError 拦下）。
		scan.Missing = append(scan.Missing, requested...)
		scan.Invalid = append(scan.Invalid, "slot_unknown")
		return scan
	}
	bases := map[string]bool{}
	for _, p := range requested {
		bases[p] = true
	}
	for _, p := range optionalBackupPartitions {
		bases[p] = true
	}
	// recovery 能备尽备地机会扫描：manifest 里已有 recovery 条目时
	// 必须扫到并复核（否则 checkManifestAgainst 会误拒含 recovery 的
	// 合法 manifest）；缺失不记 missing_optional（多数 A/B 机型无
	// 独立 recovery 分区），在清单里明确要求时才按必需拒绝。
	bases["recovery"] = true
	entries, err := os.ReadDir(target)
	if err != nil {
		scan.Missing = append(scan.Missing, requested...)
		scan.Invalid = append(scan.Invalid, "backup_dir_unreadable")
		scan.Files["dir"] = map[string]any{"valid": false, "error": "backup dir unreadable: " + err.Error()}
		return scan
	}
	type candFile struct {
		path    string
		badKind string // 非空=符号链接/目录等非普通文件，拒绝原因
	}
	byName := map[string][]candFile{} // 小写无后缀名 -> 实际路径
	for _, e := range entries {
		if !strings.HasSuffix(strings.ToLower(e.Name()), ".img") {
			continue
		}
		name := strings.TrimSuffix(strings.ToLower(e.Name()), ".img")
		cf := candFile{path: filepath.Join(target, e.Name())}
		switch {
		case e.Type()&os.ModeSymlink != 0:
			cf.badKind = "symlink image refused"
		case e.IsDir():
			cf.badKind = "directory masquerading as image"
		case !e.Type().IsRegular():
			cf.badKind = "not a regular file"
		}
		byName[name] = append(byName[name], cf)
	}
	for _, base := range backupScanOrder {
		if !bases[base] {
			continue
		}
		exact, slotA, slotB := byName[base], byName[base+"_a"], byName[base+"_b"]
		type cand struct {
			name string
			file candFile
		}
		var cands []cand
		invalid := func(reason string) {
			scan.Invalid = append(scan.Invalid, base)
			scan.Files[base] = map[string]any{"valid": false, "error": reason}
		}
		switch {
		case len(exact) > 1 || len(slotA) > 1 || len(slotB) > 1:
			invalid("duplicate partition images (case variants)")
			continue
		case len(exact) == 1 && (len(slotA) == 1 || len(slotB) == 1):
			invalid("ambiguous: unslotted and slotted images both present")
			continue
		case len(exact) == 1:
			cands = []cand{{base, exact[0]}}
		case len(slotA) == 1 || len(slotB) == 1:
			if slot == "none" {
				invalid("slotted images present but device is not A/B (slot=none)")
				continue
			}
			cur, other := slotA, slotB
			curName, otherName := base+"_a", base+"_b"
			if slot == "b" {
				cur, other = slotB, slotA
				curName, otherName = base+"_b", base+"_a"
			}
			if len(cur) == 0 {
				// 只有另一槽：当前槽必需分区缺失，fail closed。
				scan.MissingSlots = append(scan.MissingSlots, curName)
				if want[base] {
					scan.Missing = append(scan.Missing, curName)
				}
				invalid("only other-slot image present, current slot " + slot + " image missing")
				continue
			}
			cands = append(cands, cand{curName, cur[0]})
			if len(other) == 1 {
				cands = append(cands, cand{otherName, other[0]})
			} else {
				scan.MissingSlots = append(scan.MissingSlots, otherName)
			}
		default:
			if want[base] {
				scan.Missing = append(scan.Missing, base)
			} else if base != "recovery" {
				scan.MissingOptional = append(scan.MissingOptional, base)
			}
			continue
		}
		for _, c := range cands {
			if c.file.badKind != "" {
				scan.Files[c.name] = map[string]any{"path": c.file.path, "valid": false, "error": c.file.badKind}
				scan.Invalid = append(scan.Invalid, c.name)
				continue
			}
			entry := verifyPartitionImageCtx(ctx, c.name, c.file.path)
			scan.Files[c.name] = entry
			if entry["valid"] != true {
				scan.Invalid = append(scan.Invalid, c.name)
				continue
			}
			size, _ := entry["size"].(int64)
			scan.Found[c.name] = scannedImage{Name: c.name, Base: base, Path: c.file.path,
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
	VersionStr      string                       `json:"firmware_version,omitempty"`
	Slot            string                       `json:"slot,omitempty"`
	CreatedAt       string                       `json:"created_at"`
	UpdatedAt       string                       `json:"updated_at"`
	Partitions      map[string]manifestPartition `json:"partitions"`
	MissingOptional []string                     `json:"missing_optional"`
	MissingSlots    []string                     `json:"missing_slots"`
	// RequiredPartitions 生成 manifest 时按机型分区表定的必需清单；
	// DevicePartitions/PartitionTableKnown 记录当时实际分区表。
	// 旧 manifest 无此字段时按当前 detect 必需清单复核（迁移）。
	RequiredPartitions  []string `json:"required_partitions,omitempty"`
	DevicePartitions    []string `json:"device_partitions,omitempty"`
	PartitionTableKnown bool     `json:"partition_table_known,omitempty"`
}

// readJSONFileCapped 读 manifest/journal：符号链接拒绝、大小封顶，
// 防链接逃逸到目录外与超大文件拖垮解析。文件不存在返回 IsNotExist。
func readJSONFileCapped(path string) ([]byte, error) {
	if err := rejectSymlink(path); err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", filepath.Base(path))
	}
	if st.Size() > 1<<20 {
		return nil, fmt.Errorf("%s too large", filepath.Base(path))
	}
	return io.ReadAll(io.LimitReader(f, (1<<20)+1))
}

func loadBackupManifest(dir string) (*backupManifest, bool, error) {
	data, err := readJSONFileCapped(filepath.Join(dir, backupManifestName))
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, true, err
	}
	var m backupManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, true, err
	}
	if m.Version != 1 || len(m.Partitions) == 0 {
		return nil, true, fmt.Errorf("unsupported or empty manifest")
	}
	// 条目本身先验格式：未知分区、文件名带路径/与条目名对不上、
	// 哈希非 64 hex、大小非正都算损坏，拒绝而不是合并盖章。
	for name, part := range m.Partitions {
		base := partitionBase(name)
		if !knownBackupPartitions[base] ||
			(name != base && name != base+"_a" && name != base+"_b") {
			return nil, true, fmt.Errorf("manifest unknown partition %q", name)
		}
		if part.File != filepath.Base(part.File) ||
			!strings.EqualFold(part.File, name+".img") {
			return nil, true, fmt.Errorf("manifest partition %q bad file %q", name, part.File)
		}
		if !planSHARe.MatchString(part.SHA256) || part.Size <= 0 {
			return nil, true, fmt.Errorf("manifest partition %q bad hash/size", name)
		}
	}
	return &m, true, nil
}

// manifestCoversRequired manifest 必须覆盖全部必需分区且覆盖当前槽：
// 无槽位条目算覆盖，带槽位条目必须是当前槽（或双槽齐全含当前槽）。
// 只有另一槽条目的 manifest 不能放行。required 为按机型分区表
// 定的必需清单，空时按最严三件套（fail closed）。
func manifestCoversRequired(m *backupManifest, slot string, required []string) error {
	if len(required) == 0 {
		required = requiredBackupPartitions
	}
	for _, req := range required {
		if _, ok := m.Partitions[req]; ok {
			continue
		}
		if slot == "a" || slot == "b" {
			if _, ok := m.Partitions[req+"_"+slot]; ok {
				continue
			}
		}
		return fmt.Errorf("manifest missing required partition %q for slot %q", req, slot)
	}
	return nil
}

// checkManifestAgainst manifest 与当前 detect + 本次扫描逐项复核：
// 机型代号/机型名/序列号/fingerprint/版本/槽位任一不一致、必需
// 分区覆盖缺失、记录的分区缺失或哈希/大小对不上都拒绝。
// 旧版 manifest 没有 model/slot/firmware_version 字段时，只有在
// device/serial/fingerprint 与全部分区哈希都已精确对上的前提下
// 才允许本次校验把新字段补写（兼容迁移）；字段一旦存在就必须
// 与当前 detect 一致，不能靠删字段绕过。本次新扫到的分区不在
// manifest 内允许（合并追加），但必需分区覆盖先查 manifest 本身，
// 防只有 boot 的残缺 manifest 被合并盖章成完整备份。
func checkManifestAgainst(m *backupManifest, snap detectSnapshot, scan backupScan) error {
	if m.Device == "" || !strings.EqualFold(m.Device, snap.Device) {
		return fmt.Errorf("manifest device %q != detected %q", m.Device, snap.Device)
	}
	if m.Serial == "" || m.Serial != snap.Serial {
		return fmt.Errorf("manifest serial %q != detected %q", m.Serial, snap.Serial)
	}
	if m.Fingerprint == "" || m.Fingerprint != snap.Fingerprint {
		return fmt.Errorf("manifest fingerprint %q != detected %q (firmware version mismatch, do not flash)", m.Fingerprint, snap.Fingerprint)
	}
	if m.Model != "" && m.Model != snap.Model {
		return fmt.Errorf("manifest model %q != detected %q", m.Model, snap.Model)
	}
	if m.Slot != "" && m.Slot != snap.Slot {
		return fmt.Errorf("manifest slot %q != detected slot %q", m.Slot, snap.Slot)
	}
	if m.VersionStr != "" && m.VersionStr != snap.Version {
		return fmt.Errorf("manifest firmware_version %q != detected %q", m.VersionStr, snap.Version)
	}
	required := requiredBackupPartitionsFor(snap)
	if len(m.RequiredPartitions) > 0 && !sameStringSet(m.RequiredPartitions, required) {
		return fmt.Errorf("manifest required_partitions %v != device profile required %v (partition table changed, re-verify backup)", m.RequiredPartitions, required)
	}
	if err := manifestCoversRequired(m, snap.Slot, required); err != nil {
		return err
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
// 目标/临时文件/父目录任一是符号链接都拒绝：预埋 tmp 链接会让
// O_TRUNC 跟随到目录外任意文件，父目录链接则整目录逃逸。
func writeJSONAtomic(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if err := rejectSymlink(filepath.Dir(path)); err != nil {
		return err
	}
	if err := rejectSymlink(path); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := rejectSymlink(tmp); err != nil {
		return err
	}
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
	// 第二副本目录预埋成符号链接会把副本写到目录外，拒绝跟随。
	if err := rejectSymlink(target); err != nil {
		return err
	}
	if err := rejectSymlink(copyDir); err != nil {
		return err
	}
	if err := os.MkdirAll(copyDir, 0o755); err != nil {
		return err
	}
	if err := rejectSymlink(copyDir); err != nil {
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
	// 源/目标/临时文件是符号链接一律拒绝，不跟随、不借 rename 洗白。
	if err := rejectSymlink(src); err != nil {
		return err
	}
	if err := rejectSymlink(dst); err != nil {
		return err
	}
	if err := rejectSymlink(dst + ".tmp"); err != nil {
		return err
	}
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
	if err := rejectSymlink(path); err != nil {
		return "", err
	}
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
	Model          string        `json:"model,omitempty"`
	VersionStr     string        `json:"firmware_version,omitempty"`
	Slot           string        `json:"slot,omitempty"`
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

// quoteRescuePath 救援命令里的镜像路径加双引号（客户电脑本地终端
// 手工执行，路径含空格也不会断词）；路径本身含双引号时拒绝原样
// 拼命令，改提示人工核对，避免引号逃逸拼出别的命令。
func quoteRescuePath(path string) string {
	if strings.ContainsAny(path, "\"\r\n") {
		return "<路径含引号/换行，请人工核对备份目录后手工填写镜像路径>"
	}
	return "\"" + path + "\""
}

// buildRollbackPlan 生成手工救援命令顺序（纯生成，不执行）。
// 每条针对本机的命令都带 -s <serial> 锁定目标手机（多台在场时
// fastboot 也不会刷错机），镜像路径加引号。救援只能在客户电脑
// 本地终端手工执行：经 /exec 执行会被黑名单拦截，真刷未开放。
func buildRollbackPlan(m *backupManifest, backupDir string) []string {
	files := map[string]string{}
	for name, part := range m.Partitions {
		files[name] = part.File
	}
	return rollbackPlan(m.Serial, backupDir, files)
}

func rollbackPlan(serial, backupDir string, files map[string]string) []string {
	if !validSerial(serial) {
		serial = "<serial>"
	}
	plan := []string{
		"救援前提：手机保持在 fastboot 模式、数据线不要拔、电量充足；半刷状态绝不重启、绝不拔线，先按下面顺序把原厂镜像整套刷回再重启",
		"执行方式：以下命令只能在客户电脑本地终端（cmd/PowerShell，tools 目录下）手工逐条执行；经远程 /exec 执行会被黑名单拦截，结构化真刷/自动回滚未开放，不要绕过",
		"fastboot devices  # 必须恰好一台，且序列号与备份目录一致（" + serial + "），多台先拔掉多余设备",
		"fastboot -s " + serial + " getvar product  # 核对机型与备份 manifest 的 device 一致",
		"fastboot -s " + serial + " getvar current-slot  # 核对当前槽位；双槽备份按 _a/_b 分别刷对应槽，不要把 a 槽镜像刷到 b 槽",
	}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	for _, name := range sortedPartitionNames(names) {
		plan = append(plan, fmt.Sprintf("fastboot -s %s flash %s %s", serial, name,
			quoteRescuePath(filepath.Join(backupDir, files[name]))))
	}
	plan = append(plan,
		"任一分区刷写失败：保持 fastboot 连接不要重启，检查数据线/驱动后重试同一分区；主副本文件损坏时改用同级 .copy 第二副本的同名文件（命令里的目录换成 .copy 目录，-s 序列号不变）",
		"全部刷回且无报错后才执行 fastboot -s "+serial+" reboot；不要执行 erase/format，不要加 --disable-verity/--disable-verification 改 vbmeta",
		"刷回后仍进不了系统：停手，保留本 journal 与备份目录，联系客服走官方固件救援，不要反复乱刷其它版本镜像",
	)
	return plan
}

// refreshRescuePlan 按 journal 当前步骤重建救援计划：旧版 journal
// 落盘的 rescue_plan 可能没有 -s/路径引号，读出时一律重建，
// 不把旧格式命令交给客户手工执行。
func (j *flashJournal) refreshRescuePlan(dir string) {
	files := map[string]string{}
	for _, step := range j.Steps {
		files[step.Partition] = step.File
	}
	if len(files) > 0 {
		j.RescuePlan = rollbackPlan(j.Serial, dir, files)
	}
}

// writeFlashJournal 生成/更新 journal 并写入主目录与第二副本目录。
// 重复校验时保留同分区同哈希的既有步骤状态，不抹掉手工刷机记录。
func writeFlashJournal(target, copyDir string, snap detectSnapshot, manifest *backupManifest, scan backupScan) (*flashJournal, error) {
	now := time.Now().Format(time.RFC3339)
	journal := &flashJournal{
		Version: 1, Device: snap.Device, Serial: snap.Serial, Fingerprint: snap.Fingerprint,
		Model: snap.Model, VersionStr: snap.Version, Slot: snap.Slot,
		BackupDir: target, CopyDir: copyDir, CreatedAt: now, UpdatedAt: now,
		ExecutionWired: false,
		Note:           "结构化刷机执行接口未接入：本 journal 只记录计划与手工步骤状态，不自动刷入、不自动回滚；失败按 rescue_plan 手工刷回，半刷绝不重启",
		RescuePlan:     buildRollbackPlan(manifest, target),
	}
	if old, err := loadFlashJournal(target); err == nil && old.Serial == snap.Serial &&
		old.Fingerprint == snap.Fingerprint &&
		(old.Slot == "" || old.Slot == snap.Slot) &&
		(old.Model == "" || old.Model == snap.Model) {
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
	if err := rejectSymlink(dir); err != nil {
		return nil, err
	}
	data, err := readJSONFileCapped(filepath.Join(dir, flashJournalName))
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

// journalDirAllowed journal 读取只限备份根：当前备份绑定目录/第二
// 副本，或 exe 同目录 backup/、当前目录 backup/ 之下的子目录。
// 带任意 dir 直读会把本接口变成任意目录 flash-journal.json 读取器
// （含路径/序列号/fingerprint），重启后绑定丢失时也只认备份根。
func journalDirAllowed(dir string) bool {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return false
	}
	abs = filepath.Clean(abs)
	if bind := getBackupBinding(); bind != nil {
		for _, allowed := range []string{bind.Dir, bind.CopyDir} {
			if allowed == "" {
				continue
			}
			if a, err := filepath.Abs(allowed); err == nil && filepath.Clean(a) == abs {
				return true
			}
		}
	}
	roots := []string{}
	if exe, err := os.Executable(); err == nil {
		roots = append(roots, filepath.Join(filepath.Dir(exe), "backup"))
	}
	if cwd, err := os.Getwd(); err == nil {
		roots = append(roots, filepath.Join(cwd, "backup"))
	}
	for _, root := range roots {
		rootAbs, err := filepath.Abs(root)
		if err != nil {
			continue
		}
		rootAbs = filepath.Clean(rootAbs)
		// 解析符号链接后再判包含，防备份根内链接逃逸到目录外；
		// 根或目标不存在则该根不放行。
		realRoot, err1 := filepath.EvalSymlinks(rootAbs)
		realAbs, err2 := filepath.EvalSymlinks(abs)
		if err1 != nil || err2 != nil {
			continue
		}
		if realAbs != realRoot && strings.HasPrefix(realAbs, realRoot+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// handleFlashJournal 查询刷写 journal 与救援计划。
// 无 dir 时查当前备份绑定；带 dir 时只读备份根之下的 journal
// （exe 重启后绑定丢失也能查救援路径，任意目录拒绝）。
// 只读，不执行任何刷机命令。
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
	if !journalDirAllowed(dir) {
		writeJSON(w, map[string]any{"ok": false, "dir": dir, "flash_execution_wired": false,
			"error":   "journal dir outside backup root refused: pass a backup/<device>_<serial> dir under the exe backup/ root, or run /phone/backup/verify first",
			"warning": "半刷状态绝不重启、绝不拔线；保持 fastboot 连接，联系客服确认备份目录后再刷回"})
		return
	}
	journal, err := loadFlashJournal(dir)
	if err != nil {
		writeJSON(w, map[string]any{"ok": false, "dir": dir, "flash_execution_wired": false,
			"error":   "flash journal not readable: " + err.Error(),
			"warning": "半刷状态绝不重启、绝不拔线；保持 fastboot 连接，联系客服确认备份目录后再刷回"})
		return
	}
	journal.refreshRescuePlan(dir)
	writeJSON(w, map[string]any{"ok": true, "journal": journal,
		"flash_execution_wired": false,
		"warning":               "自动刷入/自动回滚未实现：救援命令只能在客户电脑本地终端手工执行（经 /exec 会被拦截），半刷绝不重启"})
}

// journalTransitionOK journal 步骤状态机合法跳转：
// planned -> running/done/failed（手工一步到位登记 done/failed 合法）；
// running -> done/failed/planned（放弃本次回到 planned）；
// failed  -> running/done/planned（重试）；done 为终态，只许幂等
// 重登记 done，done->running/planned/failed 一律拒绝（已刷完的
// 记录不能被改回未刷/失败掩盖历史）；未知现状态拒绝。
func journalTransitionOK(from, to string) bool {
	switch from {
	case "planned":
		return to == "planned" || to == "running" || to == "done" || to == "failed"
	case "running":
		return to == "running" || to == "done" || to == "failed" || to == "planned"
	case "failed":
		return to == "failed" || to == "running" || to == "done" || to == "planned"
	case "done":
		return to == "done"
	}
	return false
}

// handleFlashJournalStep 登记手工刷机一步的状态（只记录，不执行）。
// 登记 running/done 前复核 detect 新鲜度（30 分钟）+电量+单设备
// 门禁，登记 done 另复核该分区镜像哈希（主副本+第二副本与 journal
// 记录一致才算数）；状态跳转须合法（done 终态）。登记 failed/
// planned 不设电量/连接门禁（记录失败本身不能被挡住）。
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
		snap := getDetectSnapshot()
		if err := detectFreshError(snap); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		if snap.Serial != bind.Serial {
			writeJSON(w, map[string]any{"ok": false, "error": "detected serial does not match backup binding: re-run /phone/detect and /phone/backup/verify"})
			return
		}
		if err := batteryGateError(snap); err != nil {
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
	if journal.Serial != bind.Serial || journal.Fingerprint != bind.Fingerprint {
		writeJSON(w, map[string]any{"ok": false, "error": "flash journal does not match backup binding (serial/fingerprint): re-run /phone/backup/verify"})
		return
	}
	// 状态机 + done 哈希复核先于落盘：非法跳转（如 done->planned）
	// 或镜像已被换/损坏时拒绝登记，不改 journal。
	for i := range journal.Steps {
		if journal.Steps[i].Partition != req.Partition {
			continue
		}
		step := journal.Steps[i]
		if !journalTransitionOK(step.Status, req.Status) {
			writeJSON(w, map[string]any{"ok": false,
				"error": fmt.Sprintf("illegal journal transition %s -> %s for %s (done is terminal)", step.Status, req.Status, req.Partition)})
			return
		}
		if req.Status == "done" {
			rctx, rcancel := remoteContext(r.Context())
			dirs := []string{bind.Dir}
			if bind.CopyDir != "" {
				dirs = append(dirs, bind.CopyDir)
			}
			for _, d := range dirs {
				hash, herr := hashFileCtx(rctx, filepath.Join(d, step.File))
				if herr != nil || hash != step.SHA256 ||
					(bind.Hashes[req.Partition] != "" && hash != bind.Hashes[req.Partition]) {
					rcancel()
					writeJSON(w, map[string]any{"ok": false,
						"error": "backup image hash recheck failed for " + req.Partition + " in " + d + ": refusing to mark done, re-run /phone/backup/verify"})
					return
				}
			}
			rcancel()
		}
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
	journal.refreshRescuePlan(bind.Dir)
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
		// 符号链接镜像也算“有镜像”让目录成为候选，再由扫描明确
		// 报 invalid，而不是当没镜像悄悄跳过。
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
	if err := rejectSymlink(path); err != nil {
		entry["error"] = "symlink image refused: " + err.Error()
		return entry
	}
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
	Model       string
	Version     string
	Slot        string
	Dir         string
	CopyDir     string
	Partitions  []string // 条目名，含 boot_a 等槽位
	// RequiredPartitions 校验时按机型分区表定的必需清单，
	// 复检/flash plan 按它判覆盖，不再一刀切三件套。
	RequiredPartitions []string
	DevicePartitions   []string
	PartitionsKnown    bool
	Hashes             map[string]string
	Sizes              map[string]int64
	Files              map[string]string
	VerifiedAt         time.Time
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
	if bind.Model == "" || bind.Slot == "" || bind.Serial == "" ||
		bind.Device == "" || bind.Fingerprint == "" {
		clearBackupBinding()
		return false
	}
	if err := rejectSymlink(bind.Dir); err != nil {
		clearBackupBinding()
		return false
	}
	if bind.CopyDir != "" {
		if err := rejectSymlink(bind.CopyDir); err != nil {
			clearBackupBinding()
			return false
		}
	}
	manifest, exists, err := loadBackupManifest(bind.Dir)
	if err != nil || !exists || manifest.Serial != bind.Serial ||
		!strings.EqualFold(manifest.Device, bind.Device) ||
		manifest.Fingerprint != bind.Fingerprint ||
		manifest.Model != bind.Model || manifest.Slot != bind.Slot ||
		(bind.Version != "" && manifest.VersionStr != bind.Version) ||
		(len(manifest.RequiredPartitions) > 0 && len(bind.RequiredPartitions) > 0 &&
			!sameStringSet(manifest.RequiredPartitions, bind.RequiredPartitions)) ||
		manifestCoversRequired(manifest, bind.Slot, bind.RequiredPartitions) != nil {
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
		if e.IsDir() || e.Type()&os.ModeSymlink != 0 || !e.Type().IsRegular() {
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

// validateBackupPartitions 最严口径（分区表未知时）校验清单。
func validateBackupPartitions(parts []string) error {
	return validateBackupPartitionsFor(parts, requiredBackupPartitions)
}

// validateBackupPartitionsFor 清单必须含全部机型必需分区；
// 机型没有的 init_boot/vbmeta 不在 required 里，不再误拒。
func validateBackupPartitionsFor(parts, required []string) error {
	if len(required) == 0 {
		required = requiredBackupPartitions
	}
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
	for _, req := range required {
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
			snap := getDetectSnapshot()
			if err := detectFreshError(snap); err != nil {
				writeJSON(w, map[string]any{"ok": false, "error": err.Error(), "stage": getFlashStage()})
				return
			}
			if err := batteryGateError(snap); err != nil {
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
