package main

// 双系统：检测分级 + APK 控制切换（BootNext 一次性）。
// 默认方案（上游未回复先行实现）：内存>=8G、空闲>=80G、UEFI、
// BitLocker 关 → 建议双系统；否则只 Debian。切换不用 GRUB 菜单，
// 只设一次性 BootNext：目标系统起不来，下次重启回固件默认启动项。
// 固件默认项到底是哪个系统取决于安装时 BootOrder/默认项的实际
// 设置，本 agent 不无条件宣称默认是 Debian：能回读确认才报系统名，
// 确认不了明说未确认（见 defaultSystem）。任何一步失败即停，
// 不改默认启动项。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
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

// buildSwitchPlan reboot 必须进 plan：客户确认的是“设 BootNext”
// 还是“设 BootNext 并立即重启”是两个不同操作，reboot 进文案且进
// BindingSHA256，plan_id 随之不同。执行时 reboot 与已确认 plan
// 不一致即拒绝并回 required_plan，绝不拿只确认了“下次启动”的
// 确认去立即重启（反之亦然）。
// buildSwitchPlan entry 为预检实测到的实际引导项（GUID/编号），
// 进 BindingSHA256 与 BootEntry 双重绑定：确认后引导项被删/被
// 替换成另一个 GUID，plan_id 变化、旧确认自动失效，必须重新
// 预检+重新确认，绝不拿旧确认切未经确认的引导项。
func buildSwitchPlan(target string, reboot bool, entry string) *DangerPlan {
	name := map[string]string{"debian": "Debian", "windows": "Windows"}[target]
	sum := sha256.Sum256([]byte(fmt.Sprintf("system_switch|target=%s|reboot=%v|boot_entry=%s",
		target, reboot, strings.ToLower(entry))))
	plan := &DangerPlan{
		Op:            "system_switch",
		Device:        "system:" + target,
		Partition:     target,
		Reversible:    true,
		BindingSHA256: hex.EncodeToString(sum[:]),
		BootEntry:     entry,
	}
	if reboot {
		plan.EraseScope = "无擦除：设置下次启动进入 " + name + "（一次性）并立即重启，不改默认系统"
		plan.StageNote = "确认后小主机会立即重启进入 " + name + "；目标系统起不来时下次重启回固件默认启动项（默认是哪个系统未确认，以固件 BootOrder/默认项实际设置为准）"
	} else {
		plan.EraseScope = "无擦除：仅设置下次启动进入 " + name + "（一次性），不立即重启，不改默认系统"
		plan.StageNote = "本次不重启：下次手动重启时进入 " + name + "；目标系统起不来时再下次重启回固件默认启动项（默认是哪个系统未确认，以固件 BootOrder/默认项实际设置为准）"
	}
	return plan
}

// switchBusy 下载/安装/exec/其他远程操作进行中禁止切换（重启会
// 中断并可能损坏）。selfCounted=true 时调用方已 beginRemoteOp
// （activeRemoteOps 含自己一个），只看除自己外是否还有操作。
func switchBusy(selfCounted bool) string {
	if downloadStatus().State == "running" {
		return "正在下载，禁止切换系统"
	}
	switch getDebianState().State {
	case "checking", "downloading", "staging", "installing":
		return "Debian 安装准备进行中，禁止切换系统"
	}
	if len(execSem) > 0 {
		return "远程命令执行中，禁止切换系统"
	}
	others := atomic.LoadInt32(&activeRemoteOps)
	if selfCounted {
		others--
	}
	if others > 0 {
		return "其他远程操作进行中，禁止切换系统"
	}
	return ""
}

// switchPrivilegePrecheck 切换入口权限预检，在消费 danger 确认
// 之前执行：权限不够时不烧客户确认，提权后可带同一确认重试。
// Windows 需管理员（bcdedit/shutdown）；Linux 需 root，或
// efibootmgr 存在且 efivars 目录对当前用户可写（见
// platform_unix.go / platform_windows.go 的 switchPrivilegeOK）。
// 变量便于测试注入。
var switchPrivilegePrecheck = func(ctx context.Context) error {
	ok, why := switchPrivilegeOK(ctx)
	if !ok {
		return fmt.Errorf("权限不足，无法设置下次启动项：%s", why)
	}
	return nil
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

// parseBootSequenceGUIDs 从 bcdedit /enum {bootmgr} 输出解析
// bootsequence 列表（首行 bootsequence {guid}，后续纯 GUID 行续列）。
func parseBootSequenceGUIDs(out string) []string {
	var guids []string
	inSeq := false
	for _, line := range strings.Split(out, "\n") {
		low := strings.ToLower(strings.TrimSpace(line))
		if strings.HasPrefix(low, "bootsequence") {
			inSeq = true
			guids = append(guids, bcdGUIDRe.FindAllString(line, -1)...)
			continue
		}
		if inSeq {
			if m := bcdGUIDRe.FindString(line); m != "" &&
				strings.TrimSpace(line) == m {
				guids = append(guids, m)
				continue
			}
			inSeq = false
		}
	}
	return guids
}

// parseEFIBootNext 从 efibootmgr 输出解析 BootNext 编号；无则 ""。
func parseEFIBootNext(out string) string {
	for _, line := range strings.Split(out, "\n") {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), "BootNext:")
		if ok {
			return strings.ToUpper(strings.TrimSpace(rest))
		}
	}
	return ""
}

// resolveSwitchBootEntry 正式执行/dry-run 前预检目标引导项真实
// 存在并返回其 GUID/编号（只读枚举，不改启动项）。找不到即
// 失败停住：调用方必须在消费 danger 确认之前调用，预检不过不
// 烧客户确认，修好引导项后可带同一确认重试（但引导项变化会
// 让 plan_id 变化，仍须重新确认，见 buildSwitchPlan）。
func resolveSwitchBootEntry(ctx context.Context, target string) (string, error) {
	switch {
	case runtime.GOOS == "windows" && target == "debian":
		return findDebianBootGUID(ctx)
	case runtime.GOOS == "linux" && target == "windows":
		return findWindowsBootNum(ctx)
	}
	return "", fmt.Errorf("当前系统 %s 不能切换到 %s", currentSystem(), target)
}

// setBootNext 设一次性下次启动并回读校验；只动 BootNext/
// bootsequence，不动默认项。回读不到目标即报错（调用方审计），
// 绝不把“命令没报错”当“已生效”报给 APK。
func setBootNext(ctx context.Context, target, entry string) error {
	// 写入前复核引导项仍是客户确认的那个：预检与写入之间引导
	// 项被删/替换即停住，不写 BootNext、不猜新引导项。
	cur, err := resolveSwitchBootEntry(ctx, target)
	if err != nil {
		return err
	}
	if entry == "" || !strings.EqualFold(cur, entry) {
		return fmt.Errorf("目标引导项已变化（确认时 %s，当前 %s），已停止，未改启动项；请重新预检并重新确认", entry, cur)
	}
	switch {
	case runtime.GOOS == "windows" && target == "debian":
		guid := entry
		out, err := runBootCmd(ctx, "bcdedit", "/bootsequence", guid)
		if err != nil {
			return fmt.Errorf("bcdedit /bootsequence 失败: %v %s", err, strings.TrimSpace(out))
		}
		out, err = runBootCmd(ctx, "bcdedit", "/enum", "{bootmgr}")
		if err != nil {
			return fmt.Errorf("BootNext 已设置但回读校验失败（bcdedit /enum {bootmgr}: %v %s），请勿假定已生效", err, strings.TrimSpace(out))
		}
		for _, g := range parseBootSequenceGUIDs(out) {
			if strings.EqualFold(g, guid) {
				return nil
			}
		}
		return fmt.Errorf("BootNext 回读校验失败：bootsequence 中未找到目标 %s，未确认已生效，已停止（未重启）", guid)
	case runtime.GOOS == "linux" && target == "windows":
		num := entry
		out, err := runBootCmd(ctx, "efibootmgr", "-n", num)
		if err != nil {
			return fmt.Errorf("efibootmgr -n 失败: %v %s", err, strings.TrimSpace(out))
		}
		out, err = runBootCmd(ctx, "efibootmgr")
		if err != nil {
			return fmt.Errorf("BootNext 已设置但回读校验失败（efibootmgr: %v %s），请勿假定已生效", err, strings.TrimSpace(out))
		}
		if got := parseEFIBootNext(out); !strings.EqualFold(got, num) {
			return fmt.Errorf("BootNext 回读校验失败：BootNext=%q，期望 %s，未确认已生效，已停止（未重启）", got, num)
		}
		return nil
	}
	return fmt.Errorf("当前系统 %s 不能切换到 %s", currentSystem(), target)
}

// ---- 固件默认系统（回读确认，确认不了明说未确认）----

var (
	defaultSysMu       sync.Mutex
	defaultSysName     string
	defaultSysOK       bool
	defaultSysCachedAt time.Time
)

// parseDefaultSystemLinux efibootmgr 输出：BootOrder 首项的描述
// 含 windows/debian/ubuntu 才认，其余未确认。
func parseDefaultSystemLinux(out string) (string, bool) {
	var orderFirst string
	descs := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		t := strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(t, "BootOrder:"); ok {
			parts := strings.Split(strings.TrimSpace(rest), ",")
			if len(parts) > 0 {
				orderFirst = strings.ToUpper(strings.TrimSpace(parts[0]))
			}
		}
	}
	for _, m := range efiBootRe.FindAllStringSubmatch(out, -1) {
		descs[strings.ToUpper(m[1])] = strings.ToLower(m[2])
	}
	desc, ok := descs[orderFirst]
	if !ok || orderFirst == "" {
		return "", false
	}
	switch {
	case strings.Contains(desc, "windows"):
		return "windows", true
	case strings.Contains(desc, "debian"), strings.Contains(desc, "ubuntu"):
		return "debian", true
	}
	return "", false
}

// parseDefaultSystemWindows bcdedit /enum {bootmgr} 的 default 行
// 与 /enum firmware 的 GUID→description 对照；default={current}
// 即当前 Windows。映射不到（如 default 指向未知 GUID）未确认。
func parseDefaultSystemWindows(bootmgrOut, firmwareOut string) (string, bool) {
	var def string
	for _, line := range strings.Split(bootmgrOut, "\n") {
		low := strings.ToLower(strings.TrimSpace(line))
		if strings.HasPrefix(low, "default") {
			if strings.Contains(low, "{current}") {
				return "windows", true
			}
			def = bcdGUIDRe.FindString(line)
		}
	}
	if def == "" {
		return "", false
	}
	var curGUID string
	for _, line := range strings.Split(firmwareOut, "\n") {
		if m := bcdGUIDRe.FindString(line); m != "" &&
			strings.Contains(strings.ToLower(line), "identifier") {
			curGUID = m
		}
		low := strings.ToLower(line)
		if curGUID != "" && strings.EqualFold(curGUID, def) &&
			strings.Contains(low, "description") {
			switch {
			case strings.Contains(low, "windows"):
				return "windows", true
			case strings.Contains(low, "debian"), strings.Contains(low, "ubuntu"):
				return "debian", true
			}
			return "", false
		}
	}
	return "", false
}

// defaultSystem 回读固件默认启动系统（缓存 60 秒，APK 轮询不反复
// 跑 bcdedit/efibootmgr）。权限不足/命令失败/映射不到一律
// ("unknown", false)，状态与文案如实报未确认，不猜 Debian。
func defaultSystem(ctx context.Context) (string, bool) {
	defaultSysMu.Lock()
	if time.Since(defaultSysCachedAt) < time.Minute && defaultSysName != "" {
		name, ok := defaultSysName, defaultSysOK
		defaultSysMu.Unlock()
		return name, ok
	}
	defaultSysMu.Unlock()
	name, ok := "unknown", false
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	switch runtime.GOOS {
	case "windows":
		if bm, err := runBootCmd(cctx, "bcdedit", "/enum", "{bootmgr}"); err == nil {
			fw, _ := runBootCmd(cctx, "bcdedit", "/enum", "firmware")
			if n, good := parseDefaultSystemWindows(bm, fw); good {
				name, ok = n, true
			}
		}
	case "linux":
		if out, err := runBootCmd(cctx, "efibootmgr"); err == nil {
			if n, good := parseDefaultSystemLinux(out); good {
				name, ok = n, true
			}
		}
	}
	defaultSysMu.Lock()
	defaultSysName, defaultSysOK, defaultSysCachedAt = name, ok, time.Now()
	defaultSysMu.Unlock()
	return name, ok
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
// 暂停远程控制时 detect 检测一律不跑（detect=1 或未带参数都只回
// 最小信息），不让暂停状态下还能经此口摸硬件指纹；detect=0 的
// 最小轮询照常。default_system 回读确认才报系统名，确认不了
// 报 unknown 并明说未确认，绝不无条件宣称 Debian。
func handleSystemStatus(w http.ResponseWriter, r *http.Request) {
	if !tokenOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	resp := map[string]any{
		"current_system": currentSystem(),
		"os":             runtime.GOOS,
		"identity_ok":    identityOK(),
	}
	paused := !remoteIsEnabled()
	resp["paused"] = paused
	if paused {
		resp["windows_optimize"] = winOptimizeStatusSummary(nil, true)
		resp["default_system"] = "unknown"
		resp["default_system_confirmed"] = false
		resp["default_system_note"] = "远程控制已暂停，未回读确认固件默认启动系统"
		if r.URL.Query().Get("detect") != "0" {
			resp["detect_skipped"] = "paused"
			resp["error"] = "remote control paused by customer"
		}
		writeJSON(w, resp)
		return
	}
	defName, defOK := defaultSystem(r.Context())
	resp["default_system"] = defName
	resp["default_system_confirmed"] = defOK
	if !defOK {
		resp["default_system_note"] = "未确认固件默认启动系统（权限不足或引导项无法映射）；BootNext 为一次性，失效后回固件默认项"
	}
	if r.URL.Query().Get("detect") != "0" {
		defer beginRemoteOp()()
		rctx, rcancel := remoteContext(r.Context())
		defer rcancel()
		report, err := runDetect(rctx)
		if err != nil {
			resp["detect_error"] = err.Error()
		}
		advice := classifyDual(parseDetectReport(report))
		resp["advice"] = advice
		resp["windows_optimize"] = winOptimizeStatusSummary(&advice, false)
	} else {
		resp["windows_optimize"] = winOptimizeStatusSummary(nil, false)
	}
	writeJSON(w, resp)
}

// handleSystemSwitch POST /system/switch
// {target, reboot, dry_run} → 回 required_plan（plan 绑定 target、
// reboot 与预检实测的实际引导项 GUID/编号，文案明说是否立即
// 重启）；带 instruct_id/plan_id/
// ack_nonce 正式执行（danger plan 本机确认后）。执行 reboot 必须
// 与已确认 plan 一致，不一致拒绝并回 required_plan。权限预检、
// 引导项预检、忙碌检查都在消费确认之前；执行挂 remoteContext/beginRemoteOp，
// 客户确认后暂停能中止（暂停发生在 BootNext 已设、重启前时不
// 重启）。冷却 5 分钟（失败尝试也记冷却）、失败即停并审计。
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
	// 权限预检与引导项预检都在消费确认之前：权限不够/引导项不
	// 存在不烧客户确认，修好后可带同一确认重试。plan 绑定预检
	// 实测的实际 GUID/编号，引导项变化 plan_id 即变化。
	permErr := switchPrivilegePrecheck(r.Context())
	pctx, pcancel := remoteContext(r.Context())
	entry, entryErr := resolveSwitchBootEntry(pctx, req.Target)
	pcancel()
	if entryErr != nil {
		auditDanger("system_switch", "", "boot_entry_precheck_failed")
		resp := map[string]any{"ok": false, "dry_run": req.DryRun,
			"error": entryErr.Error(), "current_system": currentSystem(),
			"target": req.Target, "reboot": req.Reboot,
			"permission_ok": permErr == nil, "boot_entry_ok": false}
		writeJSON(w, resp)
		return
	}
	plan := buildSwitchPlan(req.Target, req.Reboot, entry)
	if busy := switchBusy(false); busy != "" && !req.DryRun {
		writeJSON(w, map[string]any{"ok": false, "error": busy,
			"required_plan": plan, "plan_id": plan.planID(), "boot_entry": entry})
		return
	}
	if req.DryRun {
		// dry-run 只验引导项存在与权限，不消费确认、不改启动项；
		// 回的 required_plan 已绑定实际引导项，可原样推送确认。
		resp := map[string]any{"ok": permErr == nil, "dry_run": true,
			"required_plan": plan, "plan_id": plan.planID(),
			"boot_entry": entry, "boot_entry_ok": true,
			"current_system": currentSystem(), "target": req.Target,
			"reboot": req.Reboot, "permission_ok": permErr == nil}
		if permErr != nil {
			resp["error"] = permErr.Error()
		}
		writeJSON(w, resp)
		return
	}
	if permErr != nil {
		auditDanger("system_switch", plan.planID(), "permission_denied")
		writeJSON(w, map[string]any{"ok": false, "error": permErr.Error(),
			"required_plan": plan, "plan_id": plan.planID()})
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
		auditDanger("system_switch", plan.planID(), "cooldown_rejected")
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
	// 执行挂远程操作计数与可取消上下文：确认后客户暂停能中止
	// 正在跑的 bcdedit/efibootmgr，暂停后也不会再发起重启。
	defer beginRemoteOp()()
	rctx, rcancel := remoteContext(r.Context())
	defer rcancel()
	// 取 inFlight 后复查忙碌与暂停：预检与取锁之间可能刚起
	// exec/下载，或客户刚暂停。复查不过不消费确认。
	if busy := switchBusy(true); busy != "" {
		auditDanger("system_switch", plan.planID(), "busy_rejected")
		writeJSON(w, map[string]any{"ok": false, "error": busy,
			"required_plan": plan, "plan_id": plan.planID()})
		return
	}
	if rctx.Err() != nil || !remoteIsEnabled() {
		auditDanger("system_switch", plan.planID(), "paused_rejected")
		writeJSON(w, map[string]any{"ok": false,
			"error": "remote control paused by customer"})
		return
	}
	if req.PlanID != plan.planID() {
		// 含 reboot 与已确认 plan 不一致：拒绝并回与本次
		// target+reboot 对应的 required_plan 重新走确认。
		auditDanger("system_switch", req.PlanID, "plan_mismatch")
		writeJSON(w, map[string]any{"ok": false,
			"error":         "plan_id 与本次 target/reboot 不匹配（reboot 必须与客户已确认的 plan 一致）：请把 required_plan 原样以 {danger:true, plan:required_plan} 推送 /phone/instruct，客户确认后带 instruct_id/plan_id/ack_nonce 重试",
			"required_plan": plan, "plan_id": plan.planID()})
		return
	}
	if !consumePlanConfirmationForInstruct(req.InstructID, req.PlanID, req.AckNonce, plan.Device) {
		writeJSON(w, map[string]any{"ok": false,
			"error":         "danger 结构化 plan 确认未匹配或已过期/已使用：请把 required_plan 原样以 {danger:true, plan:required_plan} 推送 /phone/instruct，客户确认后带 instruct_id/plan_id/ack_nonce 重试",
			"required_plan": plan, "plan_id": plan.planID()})
		return
	}
	// 消费后、动引导项前再查暂停：暂停已撤销未消费确认，能走到
	// 这里说明暂停发生在消费竞态窗口内，仍须中止且不重启。
	if rctx.Err() != nil || !remoteIsEnabled() {
		auditDanger("system_switch", req.PlanID, "paused_after_consume")
		writeJSON(w, map[string]any{"ok": false,
			"error": "remote control paused by customer（确认已消费、未改启动项，请恢复后重新推送确认）"})
		return
	}
	if err := setBootNext(rctx, req.Target, entry); err != nil {
		// 失败尝试也记冷却，防反复试错刷引导项；并审计。
		switchMu.Lock()
		lastSwitchAt = time.Now()
		switchMu.Unlock()
		auditDanger("system_switch", req.PlanID, "bootnext_failed")
		writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	switchMu.Lock()
	lastSwitchAt = time.Now()
	switchMu.Unlock()
	auditDanger("system_switch", req.PlanID, "bootnext_set:"+req.Target)
	resp := map[string]any{"ok": true, "target": req.Target, "boot_entry": entry,
		"current_system": currentSystem(), "boot_next": req.Target,
		"reboot":  req.Reboot,
		"message": "已设置下次启动进入 " + req.Target + "（一次性，已回读校验）"}
	if req.Reboot {
		if rctx.Err() != nil || !remoteIsEnabled() {
			// BootNext 已设并回读通过，但客户已暂停：不重启，
			// 如实告知手动重启仍会进目标系统。
			auditDanger("system_switch", req.PlanID, "reboot_cancelled_by_pause")
			resp["ok"] = false
			resp["error"] = "BootNext 已设（已回读校验）但远程控制已被暂停，未重启；手动重启仍会进目标系统"
			writeJSON(w, resp)
			return
		}
		if err := rebootNow(rctx); err != nil {
			auditDanger("system_switch", req.PlanID, "reboot_failed")
			resp["ok"] = false
			resp["error"] = "BootNext 已设但重启失败（手动重启仍会进目标系统）: " + err.Error()
		} else {
			auditDanger("system_switch", req.PlanID, "reboot_started:"+req.Target)
			resp["message"] = "已设置下次启动（已回读校验）并开始重启，约 1-2 分钟后在 APK 看当前系统"
		}
	}
	writeJSON(w, resp)
}
