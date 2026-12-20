package main

// 双系统：检测分级 + APK 控制切换（BootNext 一次性）。
// 默认方案（上游未回复先行实现）：内存>=8G、空闲>=80G、UEFI、
// BitLocker 关 → 建议双系统；否则只 Debian。切换不用 GRUB 菜单，
// 只设一次性 BootNext：目标系统起不来，下次重启回默认系统（Debian），
// 不会进不去系统。任何一步失败即停，不改默认启动项。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	dualMinRAMGB   = 8.0
	dualMinFreeGB  = 80.0
	switchCooldown = 5 * time.Minute
)

// currentSystem 当前运行系统：windows / debian / android / other。
// 两边 agent 共用同一身份/令牌，APK 按在线 agent 的此字段判当前系统。
func currentSystem() string {
	switch runtime.GOOS {
	case "windows":
		return "windows"
	case "android":
		return "android"
	case "linux":
		if b, err := os.ReadFile("/etc/os-release"); err == nil &&
			strings.Contains(strings.ToLower(string(b)), "debian") {
			return "debian"
		}
		return "linux"
	}
	return "other"
}

type dualAdvice struct {
	Recommendation string   `json:"recommendation"` // dual / debian-only
	Reasons        []string `json:"reasons"`
	RAMGB          float64  `json:"ram_gb"`
	FreeGB         float64  `json:"free_gb"`
	UEFI           bool     `json:"uefi"`
	BitLocker      string   `json:"bitlocker"` // on / off / unknown
}

// bitLockerState 从 detect 的 BitLocker 行判定；判不清一律 unknown
// （fail-closed：unknown 不建议双系统，避免缩分区撞加密卷）。
func bitLockerState(parsed map[string]any) string {
	lines, _ := parsed["BitLocker"].([]string)
	if len(lines) == 0 {
		return "unknown"
	}
	off := false
	for _, l := range lines {
		low := strings.ToLower(l)
		if strings.Contains(low, "unknown") {
			return "unknown"
		}
		if strings.Contains(l, " On ") || strings.HasSuffix(l, " On") ||
			strings.Contains(low, "fullyencrypted") || strings.Contains(l, "已启用") ||
			strings.Contains(low, "protection on") {
			return "on"
		}
		if strings.Contains(l, " Off ") || strings.HasSuffix(l, " Off") ||
			strings.Contains(low, "fullydecrypted") || strings.Contains(l, "已禁用") ||
			strings.Contains(low, "protection off") {
			off = true
		}
	}
	if off {
		return "off"
	}
	return "unknown"
}

func uefiOK(parsed map[string]any) bool {
	switch v := parsed["UEFI"].(type) {
	case bool:
		return v
	case string:
		return strings.EqualFold(v, "UEFI") || strings.EqualFold(v, "true")
	}
	return false
}

// classifyDual 检测分级：任一条件不满足 → debian-only 并给出原因。
func classifyDual(parsed map[string]any) dualAdvice {
	a := dualAdvice{Recommendation: "dual", BitLocker: bitLockerState(parsed), UEFI: uefiOK(parsed)}
	a.RAMGB, _ = parsed["RAM_GB"].(float64)
	a.FreeGB, _ = parsed["SystemDriveFreeGB"].(float64)
	if a.RAMGB < dualMinRAMGB {
		a.Recommendation = "debian-only"
		a.Reasons = append(a.Reasons, fmt.Sprintf("内存 %.1fG < %.0fG，双系统跑不动，建议只刷 Debian", a.RAMGB, dualMinRAMGB))
	}
	if a.FreeGB < dualMinFreeGB {
		a.Recommendation = "debian-only"
		a.Reasons = append(a.Reasons, fmt.Sprintf("空闲 %.1fG < %.0fG，腾不出 Debian 分区，建议只刷 Debian", a.FreeGB, dualMinFreeGB))
	}
	if !a.UEFI {
		a.Recommendation = "debian-only"
		a.Reasons = append(a.Reasons, "非 UEFI 引导，BootNext 一次性切换不可用，建议只刷 Debian")
	}
	if a.BitLocker != "off" {
		a.Recommendation = "debian-only"
		a.Reasons = append(a.Reasons, "BitLocker 未确认关闭（"+a.BitLocker+"），缩分区有风险，拒绝双系统")
	}
	if a.Recommendation == "dual" {
		a.Reasons = append(a.Reasons, "配置满足双系统：保留 Windows，缩分区装 Debian，APK 可切换")
	}
	return a
}

// ---- 切换 ----

var (
	switchMu       sync.Mutex
	lastSwitchAt   time.Time
	switchInFlight bool
	// runBootCmd 可注入便于测试；生产执行 bcdedit/efibootmgr/shutdown。
	runBootCmd = func(ctx context.Context, name string, args ...string) (string, error) {
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		out, err := exec.CommandContext(cctx, name, args...).CombinedOutput()
		return string(out), err
	}
)

func buildSwitchPlan(target string) *DangerPlan {
	name := map[string]string{"debian": "Debian", "windows": "Windows"}[target]
	return &DangerPlan{
		Op:         "system_switch",
		Device:     "system:" + target,
		Partition:  target,
		EraseScope: "无擦除：仅设置下次启动进入 " + name + "（一次性），不改默认系统",
		Reversible: true,
		StageNote:  "切换后小主机会重启；目标系统起不来时下次重启自动回默认系统（Debian），不会进不去系统",
	}
}

// switchBusy 备份/下载/安装进行中禁止切换（重启会中断并可能损坏）。
func switchBusy() string {
	if downloadStatus().State == "running" {
		return "正在下载，禁止切换系统"
	}
	switch getDebianState().State {
	case "checking", "downloading", "staging", "installing":
		return "Debian 安装准备进行中，禁止切换系统"
	}
	return ""
}

var (
	bcdGUIDRe = regexp.MustCompile(`\{[0-9a-fA-F-]{36}\}`)
	efiBootRe = regexp.MustCompile(`(?m)^Boot([0-9A-Fa-f]{4})\*?\s+(.+)$`)
)

// findDebianBootGUID Windows 侧：bcdedit /enum firmware 找 Debian 项。
// 找不到即失败停住，绝不猜 GUID、不改默认项。
func findDebianBootGUID(ctx context.Context) (string, error) {
	out, err := runBootCmd(ctx, "bcdedit", "/enum", "firmware")
	if err != nil {
		return "", fmt.Errorf("bcdedit /enum firmware 失败: %v %s", err, strings.TrimSpace(out))
	}
	var curGUID string
	for _, line := range strings.Split(out, "\n") {
		if m := bcdGUIDRe.FindString(line); m != "" &&
			strings.Contains(strings.ToLower(line), "identifier") {
			curGUID = m
		}
		low := strings.ToLower(line)
		if curGUID != "" && strings.Contains(low, "description") &&
			(strings.Contains(low, "debian") || strings.Contains(low, "ubuntu")) {
			return curGUID, nil
		}
	}
	return "", fmt.Errorf("未找到 Debian 引导项（双系统可能未装好），已停止，未改启动项")
}

// findWindowsBootNum Debian 侧：efibootmgr 找 Windows Boot Manager 编号。
func findWindowsBootNum(ctx context.Context) (string, error) {
	out, err := runBootCmd(ctx, "efibootmgr")
	if err != nil {
		return "", fmt.Errorf("efibootmgr 失败: %v %s", err, strings.TrimSpace(out))
	}
	for _, m := range efiBootRe.FindAllStringSubmatch(out, -1) {
		if strings.Contains(strings.ToLower(m[2]), "windows") {
			return m[1], nil
		}
	}
	return "", fmt.Errorf("未找到 Windows 引导项，已停止，未改启动项")
}

// setBootNext 设一次性下次启动；只动 BootNext/bootsequence，不动默认项。
func setBootNext(ctx context.Context, target string) error {
	switch {
	case runtime.GOOS == "windows" && target == "debian":
		guid, err := findDebianBootGUID(ctx)
		if err != nil {
			return err
		}
		out, err := runBootCmd(ctx, "bcdedit", "/bootsequence", guid)
		if err != nil {
			return fmt.Errorf("bcdedit /bootsequence 失败: %v %s", err, strings.TrimSpace(out))
		}
		return nil
	case runtime.GOOS == "linux" && target == "windows":
		num, err := findWindowsBootNum(ctx)
		if err != nil {
			return err
		}
		out, err := runBootCmd(ctx, "efibootmgr", "-n", num)
		if err != nil {
			return fmt.Errorf("efibootmgr -n 失败: %v %s", err, strings.TrimSpace(out))
		}
		return nil
	}
	return fmt.Errorf("当前系统 %s 不能切换到 %s", currentSystem(), target)
}

func rebootNow(ctx context.Context) error {
	if runtime.GOOS == "windows" {
		out, err := runBootCmd(ctx, "shutdown", "/r", "/t", "10")
		if err != nil {
			return fmt.Errorf("shutdown 失败: %v %s", err, strings.TrimSpace(out))
		}
		return nil
	}
	out, err := runBootCmd(ctx, "systemctl", "reboot")
	if err != nil {
		return fmt.Errorf("systemctl reboot 失败: %v %s", err, strings.TrimSpace(out))
	}
	return nil
}

// handleSystemStatus GET /system/status：当前系统 + 分级建议。
// ?detect=0 只回当前系统（APK 轮询切换结果用，不跑检测）。
func handleSystemStatus(w http.ResponseWriter, r *http.Request) {
	if !tokenOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	resp := map[string]any{
		"current_system": currentSystem(),
		"default_system": "debian",
		"os":             runtime.GOOS,
	}
	if r.URL.Query().Get("detect") != "0" {
		report, err := runDetect(r.Context())
		if err != nil {
			resp["detect_error"] = err.Error()
		}
		resp["advice"] = classifyDual(parseDetectReport(report))
	}
	writeJSON(w, resp)
}

// handleSystemSwitch POST /system/switch
// {target, dry_run} → 回 required_plan；带 instruct_id/plan_id/
// ack_nonce 正式执行（danger plan 本机确认后）。reboot=true 时
// 设好 BootNext 后重启。冷却 5 分钟、忙碌禁止、失败即停。
func handleSystemSwitch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !tokenOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !guardRemote(w, "切换系统") {
		return
	}
	var req struct {
		Target     string `json:"target"`
		DryRun     bool   `json:"dry_run"`
		Reboot     bool   `json:"reboot"`
		InstructID int    `json:"instruct_id"`
		PlanID     string `json:"plan_id"`
		AckNonce   string `json:"ack_nonce"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	req.Target = strings.ToLower(strings.TrimSpace(req.Target))
	if req.Target != "debian" && req.Target != "windows" {
		http.Error(w, "bad request: target must be debian/windows", http.StatusBadRequest)
		return
	}
	if req.Target == currentSystem() {
		writeJSON(w, map[string]any{"ok": false, "error": "已经在 " + req.Target + " 系统，无需切换",
			"current_system": currentSystem()})
		return
	}
	if busy := switchBusy(); busy != "" {
		writeJSON(w, map[string]any{"ok": false, "error": busy})
		return
	}
	plan := buildSwitchPlan(req.Target)
	if req.DryRun {
		// dry-run 只验引导项存在，不消费确认、不改启动项。
		var err error
		if runtime.GOOS == "windows" {
			_, err = findDebianBootGUID(r.Context())
		} else if runtime.GOOS == "linux" {
			_, err = findWindowsBootNum(r.Context())
		} else {
			err = fmt.Errorf("当前系统 %s 不支持切换", currentSystem())
		}
		resp := map[string]any{"ok": err == nil, "dry_run": true,
			"required_plan": plan, "plan_id": plan.planID(),
			"current_system": currentSystem(), "target": req.Target}
		if err != nil {
			resp["error"] = err.Error()
		}
		writeJSON(w, resp)
		return
	}
	switchMu.Lock()
	if switchInFlight {
		switchMu.Unlock()
		writeJSON(w, map[string]any{"ok": false, "error": "切换进行中"})
		return
	}
	if !lastSwitchAt.IsZero() && time.Since(lastSwitchAt) < switchCooldown {
		left := int((switchCooldown - time.Since(lastSwitchAt)).Seconds())
		switchMu.Unlock()
		writeJSON(w, map[string]any{"ok": false,
			"error": fmt.Sprintf("切换冷却中，还需 %d 秒", left)})
		return
	}
	switchInFlight = true
	switchMu.Unlock()
	defer func() {
		switchMu.Lock()
		switchInFlight = false
		switchMu.Unlock()
	}()
	if req.PlanID != plan.planID() ||
		!consumePlanConfirmationForInstruct(req.InstructID, req.PlanID, req.AckNonce, plan.Device) {
		writeJSON(w, map[string]any{"ok": false,
			"error":         "danger 结构化 plan 确认未匹配或已过期/已使用：请把 required_plan 原样以 {danger:true, plan:required_plan} 推送 /phone/instruct，客户确认后带 instruct_id/plan_id/ack_nonce 重试",
			"required_plan": plan, "plan_id": plan.planID()})
		return
	}
	if err := setBootNext(r.Context(), req.Target); err != nil {
		auditDanger("system_switch", req.PlanID, "bootnext_failed")
		writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	switchMu.Lock()
	lastSwitchAt = time.Now()
	switchMu.Unlock()
	auditDanger("system_switch", req.PlanID, "bootnext_set:"+req.Target)
	resp := map[string]any{"ok": true, "target": req.Target,
		"current_system": currentSystem(), "boot_next": req.Target,
		"message": "已设置下次启动进入 " + req.Target + "（一次性）"}
	if req.Reboot {
		if err := rebootNow(r.Context()); err != nil {
			resp["ok"] = false
			resp["error"] = "BootNext 已设但重启失败（手动重启仍会进目标系统）: " + err.Error()
		} else {
			resp["message"] = "已设置下次启动并开始重启，约 1-2 分钟后在 APK 看当前系统"
		}
	}
	writeJSON(w, resp)
}
