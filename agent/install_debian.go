package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type diskInfo struct {
	Number         string `json:"number"`
	PartitionStyle string `json:"partition_style"`
	BusType        string `json:"bus_type"`
	IsBoot         bool   `json:"is_boot"`
	Removable      bool   `json:"removable"`
	Size           string `json:"size"`
	Raw            string `json:"raw"`
}

type debianPrecheckResult struct {
	Ready           bool            `json:"ready"`
	Checks          map[string]bool `json:"checks"`
	BlockingReasons []string        `json:"blocking_reasons"`
	WiredNICs       []string        `json:"wired_nics,omitempty"`
	Disks           []diskInfo      `json:"disks,omitempty"`
	FirmwareNote    string          `json:"firmware_note,omitempty"`
	Detected        map[string]any  `json:"detected"`
	RawReport       string          `json:"raw_report,omitempty"`
}

type debianInstallState struct {
	State           string          `json:"state"` // idle / checking / dry_run_ok / downloading / staged / cancelled / blocked / error
	Message         string          `json:"message,omitempty"`
	File            string          `json:"file,omitempty"`
	Downloaded      int64           `json:"downloaded,omitempty"`
	Total           int64           `json:"total,omitempty"`
	Percent         int             `json:"percent,omitempty"`
	MirrorHost      string          `json:"mirror_host,omitempty"`
	WorkDir         string          `json:"work_dir,omitempty"`
	KernelPath      string          `json:"kernel_path,omitempty"`
	InitrdPath      string          `json:"initrd_path,omitempty"`
	PreseedPath     string          `json:"preseed_path,omitempty"`
	Checks          map[string]bool `json:"checks,omitempty"`
	BlockingReasons []string        `json:"blocking_reasons,omitempty"`
	TargetDisk      string          `json:"target_disk,omitempty"`
	Username        string          `json:"username,omitempty"`
	UpdatedAt       string          `json:"updated_at,omitempty"`
}

var (
	debianMu           sync.Mutex
	debianSt           = debianInstallState{State: "idle"}
	debianCancel       context.CancelFunc
	debianCancelReason string
	debianGen          int64
	// debianInstallMu 安装单飞：整个 handleDebianInstall（含 dry-run）
	// 持锁，第二个并发安装请求立即拒绝，绝不并发写 preseed/下载
	// 同一批文件、互相覆盖状态或重复消费 danger 确认。
	debianInstallMu sync.Mutex
)

func copyDebianState(st debianInstallState) debianInstallState {
	if st.Checks != nil {
		checks := make(map[string]bool, len(st.Checks))
		for k, v := range st.Checks {
			checks[k] = v
		}
		st.Checks = checks
	}
	if st.BlockingReasons != nil {
		st.BlockingReasons = append([]string{}, st.BlockingReasons...)
	}
	return st
}

func setDebianState(st debianInstallState) {
	st.UpdatedAt = time.Now().Format("15:04:05")
	debianMu.Lock()
	debianSt = copyDebianState(st)
	debianMu.Unlock()
}

// setDebianStateGen 代际校验版：旧安装 goroutine 的进度/结果
// 不得串写到新一次安装的状态上。返回是否写入。
func setDebianStateGen(gen int64, st debianInstallState) bool {
	st.UpdatedAt = time.Now().Format("15:04:05")
	debianMu.Lock()
	defer debianMu.Unlock()
	if debianGen != gen {
		return false
	}
	debianSt = copyDebianState(st)
	return true
}

func getDebianState() debianInstallState {
	debianMu.Lock()
	defer debianMu.Unlock()
	return copyDebianState(debianSt)
}

func cancelDebianByPause() {
	debianMu.Lock()
	cancel := debianCancel
	downloading := debianSt.State == "downloading" || debianSt.State == "checking"
	if downloading && debianCancelReason == "" {
		debianCancelReason = "paused"
	}
	debianMu.Unlock()
	if downloading && cancel != nil {
		cancel()
	}
}

func isBitLockerSafe(vals []string) bool {
	if len(vals) == 0 {
		return false
	}
	for _, v := range vals {
		low := strings.ToLower(v)
		if strings.Contains(low, "unknown") ||
			strings.Contains(low, "protection on") ||
			strings.Contains(low, "保护已启用") ||
			strings.Contains(low, "已加密") ||
			strings.Contains(low, "正在加密") ||
			strings.Contains(low, "完全加密") ||
			strings.Contains(low, "fullyencrypted") ||
			strings.Contains(low, "encryptioninprogress") ||
			strings.Contains(low, "usedspaceonlyencrypted") {
			return false
		}
		if strings.Contains(low, " on ") || strings.HasPrefix(low, "on ") || strings.Contains(low, ": on") ||
			strings.HasSuffix(low, " on") {
			return false
		}
		if strings.Contains(low, " off") ||
			strings.Contains(low, "fullydecrypted") ||
			strings.Contains(low, "protection off") ||
			strings.Contains(low, "保护已关闭") {
			continue
		}
		return false
	}
	return true
}

// parseDiskInfos parses detect.go DiskStyle lines, e.g.
// "0 GPT Bus=NVMe Boot=True Removable=False 512GB".
func parseDiskInfos(parsed map[string]any) []diskInfo {
	var out []diskInfo
	vals, _ := parsed["DiskStyle"].([]string)
	for _, raw := range vals {
		f := strings.Fields(raw)
		if len(f) == 0 || strings.EqualFold(f[0], "unknown") {
			continue
		}
		d := diskInfo{Number: f[0], Raw: raw}
		if len(f) > 1 {
			d.PartitionStyle = f[1]
		}
		for _, tok := range f[2:] {
			low := strings.ToLower(tok)
			switch {
			case strings.HasPrefix(low, "bus="):
				d.BusType = tok[len("Bus="):]
			case strings.HasPrefix(low, "boot="):
				d.IsBoot = strings.EqualFold(tok[len("Boot="):], "true")
			case strings.HasPrefix(low, "removable="):
				v := tok[len("Removable="):]
				// 值不是明确的 false 一律按 removable 处理（fail-closed）：
				// 检测输出异常时宁可拒绝选盘，也不能把移动盘当内置盘刷。
				d.Removable = !strings.EqualFold(v, "false")
			case strings.HasSuffix(strings.ToUpper(tok), "GB") || strings.HasSuffix(strings.ToUpper(tok), "TB"):
				d.Size = tok
			}
		}
		out = append(out, d)
	}
	return out
}

func evaluateDebianPrecheck(ctx context.Context) debianPrecheckResult {
	checks := map[string]bool{
		"windows_host":    runtime.GOOS == "windows",
		"is_admin":        false,
		"uefi":            false,
		"secure_boot_off": false,
		"bitlocker_off":   false,
		"wired_ethernet":  false,
		"free_space_ok":   false,
	}
	var reasons []string
	if runtime.GOOS != "windows" {
		reasons = append(reasons, "当前系统不是 Windows，不支持 Windows -> Debian 引导安装")
		return debianPrecheckResult{Ready: false, Checks: checks, BlockingReasons: reasons, Detected: map[string]any{}}
	}
	report, err := runDetect(ctx)
	parsed := parseDetectReport(report)
	if err != nil && len(parsed) == 0 {
		reasons = append(reasons, "硬件检测执行失败: "+err.Error())
		return debianPrecheckResult{Ready: false, Checks: checks, BlockingReasons: reasons, Detected: parsed, RawReport: report}
	}

	if v, ok := parsed["IsAdmin"].(bool); ok && v {
		checks["is_admin"] = true
	} else {
		reasons = append(reasons, "当前不是管理员权限，请先在客户界面一键以管理员身份重启")
	}

	if strings.EqualFold(fmt.Sprint(parsed["UEFI"]), "UEFI") {
		checks["uefi"] = true
	} else {
		reasons = append(reasons, "未确认 UEFI 启动模式，暂不执行自动刷机（可改用 U 盘安装）")
	}

	if sb, ok := parsed["SecureBoot"].(bool); ok && !sb {
		checks["secure_boot_off"] = true
	} else {
		reasons = append(reasons, "SecureBoot 未关闭或状态未知，请先引导客户在 BIOS 中关闭 Secure Boot")
	}

	bl, _ := parsed["BitLocker"].([]string)
	if isBitLockerSafe(bl) {
		checks["bitlocker_off"] = true
	} else {
		reasons = append(reasons, "系统盘 BitLocker/设备加密未关闭或状态未知，请先关闭设备加密")
	}

	wiredNICs, _ := parsed["WiredNIC"].([]string)
	if len(wiredNICs) == 0 {
		if nics, ok := parsed["NIC"].([]string); ok {
			for _, nic := range nics {
				low := strings.ToLower(nic)
				if strings.Contains(low, " up") &&
					!strings.Contains(low, "wi-fi") &&
					!strings.Contains(low, "wifi") &&
					!strings.Contains(low, "wlan") &&
					!strings.Contains(low, "wireless") &&
					!strings.Contains(low, "802.11") {
					wiredNICs = append(wiredNICs, nic)
				}
			}
		}
	}
	if wired, ok := parsed["HasWiredEthernet"].(bool); ok && wired {
		checks["wired_ethernet"] = true
	} else {
		reasons = append(reasons, "未检测到已连接的有线网卡（纯 Wi-Fi 暂不支持无人值守网络安装）")
	}

	if freeGB, ok := parsed["SystemDriveFreeGB"].(float64); ok && freeGB >= 4.0 {
		checks["free_space_ok"] = true
	} else {
		reasons = append(reasons, "系统盘可用空间不足 4GB")
	}

	fwNote := "preseed 已启用 non-free-firmware 与 hw-detect/load_firmware；若为新型号 2.5G 网卡（如 RTL8125/I226），需确认对应内核驱动与 firmware-realtek/firmware-misc-nonfree 可用"
	return debianPrecheckResult{
		Ready:           len(reasons) == 0,
		Checks:          checks,
		BlockingReasons: reasons,
		WiredNICs:       wiredNICs,
		Disks:           parseDiskInfos(parsed),
		FirmwareNote:    fwNote,
		Detected:        parsed,
		RawReport:       report,
	}
}

func handleDebianCheck(w http.ResponseWriter, r *http.Request) {
	if !tokenOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !guardRemote(w, "检查 Debian 安装前置条件") {
		return
	}
	defer beginRemoteOp()()
	rctx, rcancel := remoteContext(r.Context())
	defer rcancel()
	res := evaluateDebianPrecheck(rctx)
	writeJSON(w, res)
}

func handleDebianStatus(w http.ResponseWriter, r *http.Request) {
	if !tokenOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	writeJSON(w, getDebianState())
}

func isSafeMirrorHost(h string) bool {
	if h == "" || len(h) > 120 || strings.HasPrefix(h, ".") || strings.HasPrefix(h, "-") ||
		strings.HasSuffix(h, ".") || strings.HasSuffix(h, "-") || strings.Contains(h, "..") {
		return false
	}
	for _, c := range h {
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '-') {
			return false
		}
	}
	return true
}

// validateDebianDownloadURL kernel/initrd/agent 下载地址统一校验：
// http/https（镜像可能只有 http，内容由 SHA256 钉死）、无内嵌凭据、
// 无 fragment、主机字面量不得是私网/回环（域名解析面由
// safeDialContext 在拨号时再校验，防 DNS 重绑定打内网）。
func validateDebianDownloadURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("valid http/https url required")
	}
	if u.User != nil {
		return errors.New("url with embedded credentials not allowed")
	}
	if u.Fragment != "" {
		return errors.New("url fragment not allowed")
	}
	return validateDownloadHost(u.Hostname())
}

func isValidSHA256Hex(s string) bool {
	s = strings.ToLower(strings.TrimSpace(s))
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func generatePassword() (string, error) {
	const chars = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnpqrstuvwxyz23456789"
	out := make([]byte, 16)
	for i := range out {
		// rand.Int 拒绝采样，无取模偏差。
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(chars))))
		if err != nil {
			return "", err
		}
		out[i] = chars[n.Int64()]
	}
	return string(out), nil
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// isSafeTargetDisk only allows whole-disk Linux device paths (/dev/sda, /dev/nvme0n1, /dev/vda, /dev/mmcblk0).
func isSafeTargetDisk(d string) bool {
	if !strings.HasPrefix(d, "/dev/") || len(d) > 40 {
		return false
	}
	name := strings.TrimPrefix(d, "/dev/")
	if strings.HasPrefix(name, "sd") || strings.HasPrefix(name, "vd") {
		return len(name) == 3 && name[2] >= 'a' && name[2] <= 'z'
	}
	if strings.HasPrefix(name, "nvme") {
		rest := strings.TrimPrefix(name, "nvme")
		parts := strings.Split(rest, "n")
		return len(parts) == 2 && allDigits(parts[0]) && allDigits(parts[1])
	}
	if strings.HasPrefix(name, "mmcblk") {
		return allDigits(strings.TrimPrefix(name, "mmcblk"))
	}
	return false
}

// isRemovableOrUSB 移动盘判定：detect 标记 Removable 或总线为 USB
// 任一成立即视为移动盘，绝不作为 Debian 安装目标（防刷错 U 盘/
// 移动硬盘）。显式指定 target_disk 也不能绕过。
func isRemovableOrUSB(d diskInfo) bool {
	return d.Removable || strings.EqualFold(strings.TrimSpace(d.BusType), "USB")
}

// mapDetectedDisks 把检测到的 Windows 磁盘按 Disk Number 顺序映射为
// Linux 整盘设备名，返回 设备名 -> 磁盘。计数按设备类分别进行
// （NVMe: nvme<N>n1，SATA/SCSI/SAS/RAID/USB 等 sd 类: sd<X>，
// SD/MMC: mmcblk<N>，Virtual: vd<X>）；USB/removable 盘同样占用
// 其设备类的序号，这样显式指定的设备名才能精确对应到检测列表中
// 的某一块盘、并能识别它是不是移动盘。无法确定映射的总线
// （Unknown/Storage Spaces 等）不进映射表，显式指定也无法验证、
// 一律拒绝。Disk Number 非数字或重复时映射不可信，直接报错
// （fail-closed）。
func mapDetectedDisks(disks []diskInfo) (map[string]diskInfo, string) {
	sorted := append([]diskInfo(nil), disks...)
	seen := map[int]bool{}
	for _, d := range sorted {
		n, err := strconv.Atoi(strings.TrimSpace(d.Number))
		if err != nil || n < 0 {
			return nil, fmt.Sprintf("磁盘编号无法解析 (%q)，无法确认目标盘对应关系，拒绝安装（fail-closed）", d.Number)
		}
		if seen[n] {
			return nil, fmt.Sprintf("检测到重复的磁盘编号 %d，无法确认目标盘对应关系，拒绝安装（fail-closed）", n)
		}
		seen[n] = true
	}
	sort.Slice(sorted, func(i, j int) bool {
		ni, _ := strconv.Atoi(strings.TrimSpace(sorted[i].Number))
		nj, _ := strconv.Atoi(strings.TrimSpace(sorted[j].Number))
		return ni < nj
	})
	mapped := map[string]diskInfo{}
	nvmeIdx, sdIdx, mmcIdx, vdIdx := 0, 0, 0, 0
	for _, d := range sorted {
		var dev string
		switch strings.ToUpper(strings.TrimSpace(d.BusType)) {
		case "NVME":
			dev = fmt.Sprintf("/dev/nvme%dn1", nvmeIdx)
			nvmeIdx++
		case "SATA", "ATA", "SCSI", "SAS", "RAID", "ISCSI", "FIBRE", "1394", "SSA", "IDE", "USB":
			if sdIdx < 26 {
				dev = "/dev/sd" + string(rune('a'+sdIdx))
			}
			sdIdx++
		case "SD", "MMC":
			dev = fmt.Sprintf("/dev/mmcblk%d", mmcIdx)
			mmcIdx++
		case "VIRTUAL":
			if vdIdx < 26 {
				dev = "/dev/vd" + string(rune('a'+vdIdx))
			}
			vdIdx++
		default:
			// 未知/不可映射总线：不猜设备名。
			continue
		}
		if dev != "" {
			mapped[dev] = d
		}
	}
	return mapped, ""
}

// resolveTargetDisk 防刷错盘核心校验（fail-closed）：
//   - 磁盘列表为空直接拒绝，显式指定 target_disk 也不能绕过；
//   - 显式指定的 target_disk 必须精确对应检测列表中的一块盘
//     （按 mapDetectedDisks 映射），且该盘非 removable/USB；
//   - 未指定时仅单盘可自动映射，且 Bus=RAID 拒绝自动映射为
//     /dev/sda（RAID 逻辑盘在 Linux 下的设备名不确定，必须由
//     客服显式指定并经上述成员校验），removable/USB 单盘拒绝。
func resolveTargetDisk(requested string, disks []diskInfo) (string, string) {
	targetDisk := strings.TrimSpace(requested)
	if targetDisk != "" && !isSafeTargetDisk(targetDisk) {
		return "", "invalid_format"
	}
	if len(disks) == 0 {
		return "", "未检测到任何磁盘（磁盘列表为空），无法确认目标盘，拒绝安装（fail-closed）；请先检查 /detect 结果"
	}
	mapped, mapErr := mapDetectedDisks(disks)
	if mapErr != "" {
		return "", mapErr
	}
	if targetDisk == "" {
		if len(disks) > 1 {
			return "", "检测到多块硬盘，请在 target_disk 明确指定目标盘（如 /dev/nvme0n1 或 /dev/sda）"
		}
		d := disks[0]
		if isRemovableOrUSB(d) {
			return "", fmt.Sprintf("唯一检测到的磁盘为 removable/USB 设备（Bus=%s Removable=%v），拒绝自动选中，也不能显式指定为目标盘；请拔掉移动设备后重试", d.BusType, d.Removable)
		}
		bus := strings.ToUpper(strings.TrimSpace(d.BusType))
		if bus == "RAID" {
			return "", "唯一检测到的磁盘 Bus=RAID，拒绝自动映射为 /dev/sda（RAID 逻辑盘在 Linux 下设备名不确定）；确认无误后请显式传入 target_disk"
		}
		switch bus {
		case "NVME", "SATA", "ATA", "SCSI", "SAS", "IDE":
			for dev, md := range mapped {
				if md.Number == d.Number {
					return dev, ""
				}
			}
			return "", fmt.Sprintf("无法把检测到的磁盘（Bus=%s）映射为 Linux 设备名，拒绝安装（fail-closed）", d.BusType)
		default:
			return "", fmt.Sprintf("磁盘总线类型 (%s) 不自动映射，请在 target_disk 明确指定目标盘", d.BusType)
		}
	}
	d, ok := mapped[targetDisk]
	if !ok {
		known := make([]string, 0, len(mapped))
		for dev := range mapped {
			known = append(known, dev)
		}
		sort.Strings(known)
		knownStr := strings.Join(known, ", ")
		if knownStr == "" {
			knownStr = "无（检测到的磁盘总线均不可映射）"
		}
		return "", fmt.Sprintf("target_disk %s 不在检测到的磁盘列表中（检测到可映射设备: %s），拒绝安装（fail-closed）", targetDisk, knownStr)
	}
	if isRemovableOrUSB(d) {
		return "", fmt.Sprintf("target_disk %s 对应 removable/USB 磁盘（Disk %s Bus=%s Removable=%v），拒绝安装；请改选内置盘", targetDisk, d.Number, d.BusType, d.Removable)
	}
	return targetDisk, ""
}

// debianAgentOptions 描述刷好 Debian 后 agent 的自动回连方式。
// CarryOver=true（默认）时把当前 hostname/token/tailscale.json 预置进
// 目标系统状态目录，Debian 开机后 agent 用客户自己的 Tailscale 以同一
// hostname 回连、配对令牌不变；false 时不把任何机密写进 preseed，
// 新系统开机后需重新配置组网并生成新配对码。
type debianAgentOptions struct {
	URL       string // Linux agent 二进制下载地址，空 = 开机后手动安装
	SHA256    string // agent 二进制的 64 位 hex SHA256（URL 非空时必填）
	CarryOver bool
	Hostname  string          // 仅 CarryOver 时使用
	Token     string          // 仅 CarryOver 时使用
	Config    tailscaleConfig // 仅 CarryOver 时使用（auth_key/control_url/remote_assist）
}

func b64(s string) string {
	if s == "" {
		return ""
	}
	return base64.StdEncoding.EncodeToString([]byte(s))
}

// buildFirstbootScript 生成目标系统首次开机执行的脚本。所有可变值
// （含机密）都以 base64 嵌入，避免 shell 转义问题；脚本文件在目标
// 系统上为 0700（root），机密不出现在日志中。脚本幂等：成功后写
// .firstboot-done 标记，之后开机直接退出、不再下载；失败退出非零，
// 由 systemd Restart=on-failure 与下次开机重试。
func buildFirstbootScript(opts debianAgentOptions) string {
	carry := "0"
	hostname, tok, cfgJSON := "", "", ""
	if opts.CarryOver {
		carry = "1"
		hostname, tok = opts.Hostname, opts.Token
		if b, err := json.Marshal(opts.Config); err == nil {
			cfgJSON = string(b)
		}
	}
	script := `#!/bin/sh
# family-nas first boot: install agent binary and restore carried-over
# identity/config so the agent reconnects on the customer's own tailnet
# with the same hostname and pairing token. Idempotent; safe to re-run.
# Embedded values are base64; this file must stay 0700 (root only).
set -eu
STATE_DIR=/var/lib/family-nas-agent
DONE_MARKER="$STATE_DIR/.firstboot-done"
AGENT_BIN=/usr/local/bin/family-nas-agent
AGENT_URL_B64='__AGENT_URL_B64__'
AGENT_SHA256='__AGENT_SHA256__'
CARRY_OVER=__CARRY_OVER__
HOSTNAME_B64='__HOSTNAME_B64__'
TOKEN_B64='__TOKEN_B64__'
TAILSCALE_JSON_B64='__TAILSCALE_JSON_B64__'

log() { echo "family-nas-firstboot: $*"; }
decode() { printf %s "$1" | base64 -d; }
write_secret_file() {
	# $1 = path, $2 = base64 content; empty content leaves file untouched.
	[ -n "$2" ] || return 0
	tmp="$1.tmp.$$"
	umask 077
	decode "$2" > "$tmp"
	chmod 0600 "$tmp"
	mv -f "$tmp" "$1"
}

mkdir -p "$STATE_DIR"
chmod 0700 "$STATE_DIR"
if [ -f "$DONE_MARKER" ]; then
	log "already done, nothing to do"
	exit 0
fi

# Restore identity/config first, so it survives even if the download
# below fails and has to be retried (or the agent is installed manually).
if [ "$CARRY_OVER" = "1" ]; then
	write_secret_file "$STATE_DIR/hostname" "$HOSTNAME_B64"
	write_secret_file "$STATE_DIR/token" "$TOKEN_B64"
	write_secret_file "$STATE_DIR/tailscale.json" "$TAILSCALE_JSON_B64"
	log "restored hostname/token/tailscale.json into $STATE_DIR (0600)"
else
	log "carry-over disabled; agent will generate a new hostname/token and needs Tailscale config on first run"
fi

if [ -z "$AGENT_URL_B64" ] && [ ! -x "$AGENT_BIN" ]; then
	# agent_url 为空且无已装二进制：明确失败可重试，绝不写 done 假完成。
	log "ERROR: no agent_url was provided and $AGENT_BIN is missing; install the agent binary manually (see deploy/family-nas-firstboot.sh) and re-run firstboot; NOT marking done"
	touch "$STATE_DIR/.firstboot-manual-agent"
	chmod 0600 "$STATE_DIR/.firstboot-manual-agent"
	exit 1
fi

AGENT_URL=$(decode "$AGENT_URL_B64")
if [ -z "$AGENT_URL" ]; then
	log "no agent_url; using already-installed $AGENT_BIN"
elif [ -f "$AGENT_BIN" ] && [ "$(sha256sum "$AGENT_BIN" | awk '{print $1}')" = "$AGENT_SHA256" ]; then
	log "agent binary already installed and verified, skipping download"
else
tmp=$(mktemp /usr/local/bin/.family-nas-agent.XXXXXX)
trap 'rm -f "$tmp"' EXIT
log "downloading agent binary"
curl -fL --proto '=http,https' --proto-redir '=http,https' --retry 3 --retry-delay 5 --connect-timeout 15 --max-time 600 -o "$tmp" "$AGENT_URL"
echo "$AGENT_SHA256  $tmp" | sha256sum -c - > /dev/null
chmod 0755 "$tmp"
mv -f "$tmp" "$AGENT_BIN"
trap - EXIT
log "agent binary installed and sha256 verified"
fi

cat > /etc/systemd/system/family-nas-agent.service <<'UNIT_EOF'
[Unit]
Description=Family NAS agent
After=network-online.target
Wants=network-online.target
StartLimitIntervalSec=0
[Service]
StateDirectory=family-nas-agent
StateDirectoryMode=0700
ExecStart=/usr/local/bin/family-nas-agent -state /var/lib/family-nas-agent
UMask=0077
PrivateTmp=true
Restart=always
RestartSec=5
[Install]
WantedBy=multi-user.target
UNIT_EOF
chmod 0644 /etc/systemd/system/family-nas-agent.service
systemctl daemon-reload
systemctl enable family-nas-agent.service
# 健康验证通过才写 done：确认 agent 已入网（/healthz 无机密，只回 ok/connected/尾网IP）
healthy() { curl -fsS --max-time 5 http://127.0.0.1:18080/healthz 2>/dev/null | grep -q '"connected":true'; }
if healthy; then
	log "agent already online, not restarting"
else
	systemctl restart family-nas-agent.service
	waited=0
	while [ "$waited" -lt 180 ] && ! healthy; do sleep 5; waited=$((waited + 5)); done
	if ! healthy; then
		log "health check timeout: agent not confirmed online, will retry on next boot"
		exit 1
	fi
fi
touch "$DONE_MARKER"
chmod 0600 "$DONE_MARKER"
log "done; family-nas-agent enabled, started and confirmed online"
`
	r := strings.NewReplacer(
		"__AGENT_URL_B64__", b64(opts.URL),
		"__AGENT_SHA256__", strings.ToLower(strings.TrimSpace(opts.SHA256)),
		"__CARRY_OVER__", carry,
		"__HOSTNAME_B64__", b64(hostname),
		"__TOKEN_B64__", b64(tok),
		"__TAILSCALE_JSON_B64__", b64(cfgJSON),
	)
	return r.Replace(script)
}

const firstbootUnit = `[Unit]
Description=Family NAS first-boot agent install
After=network-online.target
Wants=network-online.target
ConditionPathExists=!/var/lib/family-nas-agent/.firstboot-done
StartLimitIntervalSec=0
[Service]
Type=oneshot
ExecStart=/usr/local/sbin/family-nas-firstboot.sh
TimeoutStartSec=900
Restart=on-failure
RestartSec=30
[Install]
WantedBy=multi-user.target
`

var longBase64Re = regexp.MustCompile(`[A-Za-z0-9+/=]{80,}`)

// maskPreseedPreview 生成可回显的 preseed 预览：密码、token、auth key
// 明文一律打码，late_command 里的长 base64 块（firstboot 脚本/单元，
// 内含机密的 base64 编码）整段打码，防止解码还原。
func maskPreseedPreview(preseed string, secrets ...string) string {
	out := preseed
	for _, s := range secrets {
		if s != "" {
			out = strings.ReplaceAll(out, s, "***")
		}
	}
	return longBase64Re.ReplaceAllString(out, "***")
}

func buildDebianPreseed(mirrorHost, username, password, targetDisk string, agentOpts debianAgentOptions) string {
	// firstboot 脚本与 systemd 单元以 base64 嵌入 late_command，在目标
	// 系统内解码落盘（目标系统 coreutils 必有 base64），避免 preseed
	// 里的 shell 转义；整行长度为数 KB，d-i sh 可承受。脚本含机密
	// （carry-over 时），落盘 umask 077 + chmod 0700，仅 root 可读。
	scriptB64 := b64(buildFirstbootScript(agentOpts))
	unitB64 := b64(firstbootUnit)
	lateCommand := "in-target systemctl enable ssh" +
		"; in-target mkdir -p /srv/nas /srv/immich/library /srv/immich/postgres /srv/chat /usr/local/sbin /etc/systemd/system /var/lib/family-nas-agent" +
		"; in-target chmod 0700 /var/lib/family-nas-agent" +
		"; in-target chown -R 1000:1000 /srv/nas /srv/chat" +
		"; in-target sh -c 'echo family-nas > /etc/family-nas-marker'" +
		"; in-target sh -c 'umask 077; printf %s " + scriptB64 + " | base64 -d > /usr/local/sbin/family-nas-firstboot.sh'" +
		"; in-target chmod 0700 /usr/local/sbin/family-nas-firstboot.sh" +
		"; in-target sh -c 'printf %s " + unitB64 + " | base64 -d > /etc/systemd/system/family-nas-firstboot.service'" +
		"; in-target chmod 0644 /etc/systemd/system/family-nas-firstboot.service" +
		"; in-target systemctl enable family-nas-firstboot.service"
	return fmt.Sprintf(`#_preseed_V1
d-i debian-installer/language string en
d-i debian-installer/country string CN
d-i debian-installer/locale string en_US.UTF-8
d-i keyboard-configuration/xkb-keymap select us
d-i hw-detect/load_firmware boolean true
d-i netcfg/choose_interface select auto
d-i netcfg/get_hostname string family-nas
d-i netcfg/get_domain string local
d-i mirror/country string manual
d-i mirror/http/hostname string %s
d-i mirror/http/directory string /debian
d-i mirror/http/proxy string
d-i apt-setup/non-free-firmware boolean true
d-i apt-setup/non-free boolean true
d-i apt-setup/contrib boolean true
d-i clock-setup/utc boolean true
d-i time/zone string Asia/Shanghai
d-i passwd/root-login boolean false
d-i passwd/make-user boolean true
d-i passwd/user-fullname string NAS User
d-i passwd/username string %s
d-i passwd/user-password password %s
d-i passwd/user-password-again password %s
d-i user-setup/allow-password-weak boolean true
d-i partman-auto/disk string %s
d-i partman-auto/method string regular
d-i partman-lvm/device_remove_lvm boolean true
d-i partman-md/device_remove_md boolean true
d-i partman-lvm/confirm boolean true
d-i partman-lvm/confirm_nooverwrite boolean true
d-i partman-auto/choose_recipe select atomic
d-i partman-partitioning/confirm_write_new_label boolean true
d-i partman/choose_partition select finish
d-i partman/confirm boolean true
d-i partman/confirm_nooverwrite boolean true
tasksel tasksel/first multiselect standard, ssh-server
d-i pkgsel/include string openssh-server sudo curl ca-certificates
d-i grub-installer/only_debian boolean true
d-i grub-installer/bootdev string %s
d-i preseed/late_command string %s
d-i finish-install/reboot_in_progress note
`, mirrorHost, username, password, password, targetDisk, targetDisk, lateCommand)
}

type debianProgressWriter struct {
	gen        int64
	w          io.Writer
	total      int64
	done       int64
	last       time.Time
	fileLabel  string
	mirrorHost string
	workDir    string
	targetDisk string
	username   string
	checks     map[string]bool
	kernelPath string
	preseed    string
}

func (p *debianProgressWriter) Write(b []byte) (int, error) {
	if !remoteIsEnabled() {
		cancelDebianByPause()
		return 0, errors.New("remote control paused by customer")
	}
	n, err := p.w.Write(b)
	p.done += int64(n)
	if time.Since(p.last) > 400*time.Millisecond {
		p.last = time.Now()
		pct := 0
		if p.total > 0 {
			pct = int(p.done * 100 / p.total)
			if pct > 100 {
				pct = 100
			}
		}
		setDebianStateGen(p.gen, debianInstallState{
			State:       "downloading",
			File:        p.fileLabel,
			Downloaded:  p.done,
			Total:       p.total,
			Percent:     pct,
			MirrorHost:  p.mirrorHost,
			WorkDir:     p.workDir,
			KernelPath:  p.kernelPath,
			PreseedPath: p.preseed,
			Checks:      p.checks,
			TargetDisk:  p.targetDisk,
			Username:    p.username,
			Message:     fmt.Sprintf("正在下载并校验 Debian %s", p.fileLabel),
		})
	}
	return n, err
}

// maxDebianFileBytes kernel/initrd 单文件上限（initrd 含固件也远
// 小于此），防异常/恶意响应把磁盘写满。
const maxDebianFileBytes = 1 << 30

func downloadVerifiedFile(ctx context.Context, rawURL, expectSHA, dest string, prog *debianProgressWriter) error {
	if err := validateDebianDownloadURL(rawURL); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	// 安全客户端：防 SSRF 拨号（域名解析到私网也拒绝）、重定向逐跳
	// 校验、https 不降级。http 镜像仍允许（SHA256 钉死内容）。
	resp, err := safeHTTPClient(true, req.URL.Scheme).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("http status %d", resp.StatusCode)
	}
	if resp.ContentLength > maxDebianFileBytes {
		return errors.New("download too large")
	}
	part := dest + ".part"
	f, err := createPartFile(part)
	if err != nil {
		return err
	}
	h := sha256.New()
	var dst io.Writer = io.MultiWriter(f, h)
	if prog != nil {
		prog.total = resp.ContentLength
		if prog.total < 0 {
			prog.total = 0
		}
		prog.w = dst
		dst = prog
	}
	written, copyErr := io.Copy(dst, io.LimitReader(resp.Body, maxDebianFileBytes+1))
	if copyErr == nil && written > maxDebianFileBytes {
		copyErr = errors.New("download too large")
	}
	closeErr := f.Close()
	if copyErr != nil {
		os.Remove(part)
		return copyErr
	}
	if closeErr != nil {
		os.Remove(part)
		return closeErr
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if sum != strings.ToLower(strings.TrimSpace(expectSHA)) {
		os.Remove(part)
		return fmt.Errorf("sha256 mismatch: got %s want %s", sum, expectSHA)
	}
	return os.Rename(part, dest)
}

// debianBinding danger 确认绑定的全部落盘面：目标盘、镜像、
// kernel/initrd/agent 的下载 URL（以 SHA256 形式绑定，避免签名
// URL 原文进确认串）与内容哈希、carry_over（是否把机密带进新
// 系统）、dry_run、工作目录与 preseed 内容哈希。任一变化都必须
// 重新推送 danger 确认。preseed 哈希取打码版（随机密码与机密
// base64 块已打码），同一参数重试时 binding 稳定不变，客服可
// 按上次返回的 binding 原样推送确认弹窗。
func debianBinding(targetDisk, mirrorHost, kernelURL, kernelSHA, initrdURL, initrdSHA, agentURL, agentSHA string, carryOver, dryRun bool, workDir, maskedPreseed, carryIDHash string) string {
	urlHash := func(u string) string {
		if u == "" {
			return "-"
		}
		sum := sha256.Sum256([]byte(u))
		return hex.EncodeToString(sum[:])
	}
	preseedSum := sha256.Sum256([]byte(maskedPreseed))
	if carryIDHash == "" {
		carryIDHash = "-"
	}
	return fmt.Sprintf("debian|target=%s|mirror=%s|kernel_url_sha256=%s|kernel_sha=%s|initrd_url_sha256=%s|initrd_sha=%s|agent_url_sha256=%s|agent_sha=%s|carry_over=%v|carry_id_sha256=%s|dry_run=%v|work_dir=%s|preseed_sha256=%s",
		targetDisk, mirrorHost,
		urlHash(kernelURL), strings.ToLower(kernelSHA),
		urlHash(initrdURL), strings.ToLower(initrdSHA),
		urlHash(agentURL), strings.ToLower(agentSHA),
		carryOver, carryIDHash, dryRun, workDir, hex.EncodeToString(preseedSum[:]))
}

// POST /install/debian
// 前置硬校验 + danger 确认校验 + 国内源 preseed 生成与镜像 SHA256 下载校验骨架。
// 在测试小主机完成实机验证前，不直接写 ESP/BCD 或执行 shutdown 重启。
func handleDebianInstall(w http.ResponseWriter, r *http.Request) {
	if !tokenOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// 单飞：已有安装（含 dry-run）在进行时立即拒绝，不解析参数、
	// 不改状态、不消费 danger 确认。并发安装会互相覆盖 preseed/
	// kernel/initrd 落盘文件与状态，绝不允许。
	if !debianInstallMu.TryLock() {
		addOp("客服尝试重复准备安装 Debian，已拒绝（已有安装进行中）")
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusConflict)
		json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "another debian install is in progress", "debian": getDebianState()})
		return
	}
	defer debianInstallMu.Unlock()
	var req struct {
		KernelURL    string `json:"kernel_url"`
		KernelSHA256 string `json:"kernel_sha256"`
		InitrdURL    string `json:"initrd_url"`
		InitrdSHA256 string `json:"initrd_sha256"`
		MirrorHost   string `json:"mirror_host"`
		InstructID   int    `json:"instruct_id"`
		DryRun       bool   `json:"dry_run"`
		TargetDisk   string `json:"target_disk"`
		// AgentURL 为刷好 Debian 后首次开机下载的 Linux agent 二进制地址；
		// 空表示开机后手动安装（firstboot 只预置配置并写 marker）。
		AgentURL    string `json:"agent_url"`
		AgentSHA256 string `json:"agent_sha256"`
		// CarryOverConfig 默认 true：把当前 hostname/token/tailscale.json
		// 带到新系统，agent 以同一 hostname、同一配对令牌回连。
		CarryOverConfig *bool `json:"carry_over_config"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		http.Error(w, "bad request: invalid json", http.StatusBadRequest)
		return
	}
	req.MirrorHost = strings.TrimSpace(req.MirrorHost)
	req.KernelURL = strings.TrimSpace(req.KernelURL)
	req.InitrdURL = strings.TrimSpace(req.InitrdURL)
	req.KernelSHA256 = strings.ToLower(strings.TrimSpace(req.KernelSHA256))
	req.InitrdSHA256 = strings.ToLower(strings.TrimSpace(req.InitrdSHA256))
	if req.MirrorHost == "" {
		req.MirrorHost = "mirrors.tuna.tsinghua.edu.cn"
	}
	if !isSafeMirrorHost(req.MirrorHost) {
		http.Error(w, "bad request: invalid mirror_host", http.StatusBadRequest)
		return
	}
	if req.KernelURL == "" {
		req.KernelURL = fmt.Sprintf("https://%s/debian/dists/bookworm/main/installer-amd64/current/images/netboot/debian-installer/amd64/linux", req.MirrorHost)
	}
	if req.InitrdURL == "" {
		req.InitrdURL = fmt.Sprintf("https://%s/debian/dists/bookworm/main/installer-amd64/current/images/netboot/debian-installer/amd64/initrd.gz", req.MirrorHost)
	}
	if err := validateDebianDownloadURL(req.KernelURL); err != nil {
		http.Error(w, "bad request: kernel_url: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := validateDebianDownloadURL(req.InitrdURL); err != nil {
		http.Error(w, "bad request: initrd_url: "+err.Error(), http.StatusBadRequest)
		return
	}
	if !isValidSHA256Hex(req.KernelSHA256) || !isValidSHA256Hex(req.InitrdSHA256) {
		http.Error(w, fmt.Sprintf("bad request: valid 64-hex kernel_sha256 and initrd_sha256 required (see https://%s/debian/dists/bookworm/main/installer-amd64/current/images/SHA256SUMS)", req.MirrorHost), http.StatusBadRequest)
		return
	}
	req.AgentURL = strings.TrimSpace(req.AgentURL)
	req.AgentSHA256 = strings.ToLower(strings.TrimSpace(req.AgentSHA256))
	if req.AgentURL != "" {
		if err := validateDebianDownloadURL(req.AgentURL); err != nil {
			http.Error(w, "bad request: agent_url: "+err.Error(), http.StatusBadRequest)
			return
		}
		if !isValidSHA256Hex(req.AgentSHA256) {
			http.Error(w, "bad request: valid 64-hex agent_sha256 required when agent_url is set", http.StatusBadRequest)
			return
		}
	} else if req.AgentSHA256 != "" {
		http.Error(w, "bad request: agent_sha256 requires agent_url", http.StatusBadRequest)
		return
	}
	carryOver := req.CarryOverConfig == nil || *req.CarryOverConfig
	if !guardRemote(w, "准备安装 Debian 系统") {
		return
	}
	defer beginRemoteOp()()
	// 前置检测与后续下载都挂 remoteContext：客户暂停即取消，
	// 不再出现暂停后检测/下载照常跑完的情况。
	rctx, rcancel := remoteContext(r.Context())
	defer rcancel()
	if rctx.Err() != nil || !remoteIsEnabled() {
		writeJSON(w, map[string]any{"ok": false, "error": "remote control paused by customer"})
		return
	}

	setDebianState(debianInstallState{State: "checking", MirrorHost: req.MirrorHost, Message: "正在执行安装前置安全校验"})
	pre := evaluateDebianPrecheck(rctx)
	if !remoteIsEnabled() {
		setDebianState(debianInstallState{State: "cancelled", MirrorHost: req.MirrorHost, Message: "已由您暂停并取消 Debian 安装准备"})
		writeJSON(w, map[string]any{"ok": false, "state": "cancelled", "error": "remote control paused by customer"})
		return
	}
	if !pre.Ready {
		setDebianState(debianInstallState{
			State:           "blocked",
			MirrorHost:      req.MirrorHost,
			Message:         "前置校验未通过，拒绝安装",
			Checks:          pre.Checks,
			BlockingReasons: pre.BlockingReasons,
		})
		writeJSON(w, map[string]any{"ok": false, "state": "blocked", "precheck": pre})
		return
	}

	targetDisk, diskErr := resolveTargetDisk(req.TargetDisk, pre.Disks)
	if diskErr == "invalid_format" {
		setDebianState(debianInstallState{State: "blocked", MirrorHost: req.MirrorHost, Checks: pre.Checks, Message: "目标磁盘格式无效"})
		http.Error(w, "bad request: invalid target_disk (expect whole disk like /dev/nvme0n1 or /dev/sda)", http.StatusBadRequest)
		return
	}
	if diskErr != "" {
		setDebianState(debianInstallState{
			State:           "blocked",
			MirrorHost:      req.MirrorHost,
			Checks:          pre.Checks,
			BlockingReasons: []string{diskErr},
			Message:         diskErr,
		})
		writeJSON(w, map[string]any{"ok": false, "state": "blocked", "error": diskErr, "disks": pre.Disks})
		return
	}

	username := "nas"
	password, err := generatePassword()
	if err != nil {
		setDebianState(debianInstallState{State: "error", MirrorHost: req.MirrorHost, Message: "生成随机密码失败"})
		writeJSON(w, map[string]any{"ok": false, "error": "生成密码失败"})
		return
	}
	// 机密（auth key/token）只进 preseed 文件（0600）与目标系统状态
	// 目录（0600），不进日志、不进响应明文；预览经 maskPreseedPreview
	// 打码（含 base64 块整段打码）。
	cfg := currentConfig()
	agentOpts := debianAgentOptions{
		URL:       req.AgentURL,
		SHA256:    req.AgentSHA256,
		CarryOver: carryOver,
		Hostname:  snapshotUI().Hostname,
		Token:     token,
		Config:    cfg,
	}
	preseed := buildDebianPreseed(req.MirrorHost, username, password, targetDisk, agentOpts)
	maskedPreseed := maskPreseedPreview(preseed, password, token, cfg.AuthKey)
	workDir := "debian-install"
	if exe, err := os.Executable(); err == nil {
		workDir = filepath.Join(filepath.Dir(exe), "debian-install")
	}
	// danger 绑定全部落盘面：目标盘/镜像/kernel+initrd+agent 下载
	// URL 与内容哈希/carry_over/dry_run/工作目录/preseed 内容哈希。
	// 确认后换盘、换下载地址、改 carry_over、换落盘目录都必须
	// 重新确认。binding 含打码 preseed 哈希，同一参数重试稳定。
	// carry 身份面哈希：hostname/token/authkey/control_url 任一在
	// 确认后变化，binding 即变化（只进哈希，不进明文）。
	carryIDHash := ""
	if carryOver {
		sum := sha256.Sum256([]byte(agentOpts.Hostname + "\x00" + token + "\x00" + cfg.AuthKey + "\x00" + cfg.ControlURL))
		carryIDHash = hex.EncodeToString(sum[:])
	}
	binding := debianBinding(targetDisk, req.MirrorHost,
		req.KernelURL, req.KernelSHA256, req.InitrdURL, req.InitrdSHA256,
		req.AgentURL, req.AgentSHA256, carryOver, req.DryRun, workDir, maskedPreseed, carryIDHash)
	if !remoteIsEnabled() {
		setDebianState(debianInstallState{State: "cancelled", MirrorHost: req.MirrorHost, Message: "已由您暂停并取消 Debian 安装准备"})
		writeJSON(w, map[string]any{"ok": false, "state": "cancelled", "error": "remote control paused by customer"})
		return
	}
	if !consumeDangerConfirmation(req.InstructID, binding) {
		setDebianState(debianInstallState{State: "blocked", MirrorHost: req.MirrorHost, Checks: pre.Checks, TargetDisk: targetDisk, Message: "等待客户在界面确认危险操作（danger 确认未匹配/已过期）"})
		writeJSON(w, map[string]any{"ok": false, "error": "danger确认与本次安装参数不匹配或已过期/已使用，请按 binding 重新推送确认弹窗", "binding": binding})
		return
	}

	if req.DryRun {
		setDebianState(debianInstallState{
			State:      "dry_run_ok",
			MirrorHost: req.MirrorHost,
			Message:    "Dry-run 校验通过，未修改磁盘或引导项",
			Checks:     pre.Checks,
			TargetDisk: targetDisk,
			Username:   username,
		})
		writeJSON(w, map[string]any{
			"ok":                true,
			"state":             "dry_run_ok",
			"precheck":          pre,
			"preseed_preview":   maskedPreseed,
			"binding":           binding,
			"kernel_url":        req.KernelURL,
			"initrd_url":        req.InitrdURL,
			"agent_url":         req.AgentURL,
			"carry_over":        carryOver,
			"carry_over_config": carryOver,
			// 只回显是否带了组网机密，不回显 auth key/token 明文。
			"carry_over_has_auth_key": carryOver && cfg.AuthKey != "",
			"username":                username,
			"password":                password,
			"target_disk":             targetDisk,
		})
		return
	}

	if !remoteIsEnabled() {
		setDebianState(debianInstallState{State: "cancelled", MirrorHost: req.MirrorHost, Message: "已由您暂停并取消 Debian 安装准备"})
		writeJSON(w, map[string]any{"ok": false, "state": "cancelled", "error": "remote control paused by customer"})
		return
	}
	// 工作目录含 preseed（机密+系统密码）：0700，且已存在目录也收紧。
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		setDebianState(debianInstallState{State: "error", TargetDisk: targetDisk, Username: username, Message: err.Error()})
		writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	_ = os.Chmod(workDir, 0o700)
	preseedPath := filepath.Join(workDir, "preseed.cfg")
	// WriteFile 对已存在文件不改权限，写后显式 Chmod 0600 兜底。
	if err := os.WriteFile(preseedPath, []byte(preseed), 0o600); err != nil {
		setDebianState(debianInstallState{State: "error", TargetDisk: targetDisk, Username: username, Message: err.Error()})
		writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	_ = os.Chmod(preseedPath, 0o600)

	kernelPath := filepath.Join(workDir, "linux")
	initrdPath := filepath.Join(workDir, "initrd.gz")
	ctx, cancel := context.WithTimeout(rctx, 30*time.Minute)
	debianMu.Lock()
	debianGen++
	gen := debianGen
	debianCancel = cancel
	debianCancelReason = ""
	paused := !remoteIsEnabled()
	if paused {
		// 暂停发生在注册之前：自取消，绝不在暂停状态下下载。
		debianCancelReason = "paused"
	}
	debianMu.Unlock()
	if paused {
		cancel()
	}
	defer func() {
		cancel()
		debianMu.Lock()
		if debianGen == gen {
			debianCancel = nil
			debianCancelReason = ""
		}
		debianMu.Unlock()
	}()

	handleDownloadErr := func(label string, dlErr error) {
		debianMu.Lock()
		reason := debianCancelReason
		debianMu.Unlock()
		if reason == "paused" || !remoteIsEnabled() {
			setDebianState(debianInstallState{
				State:      "cancelled",
				MirrorHost: req.MirrorHost,
				WorkDir:    workDir,
				TargetDisk: targetDisk,
				Username:   username,
				Message:    "已由您暂停并取消安装文件下载",
			})
			addOp("已暂停取消 Debian " + label + " 下载")
		} else {
			setDebianState(debianInstallState{
				State:      "error",
				MirrorHost: req.MirrorHost,
				WorkDir:    workDir,
				TargetDisk: targetDisk,
				Username:   username,
				Message:    label + " 下载校验失败: " + dlErr.Error(),
			})
		}
		writeJSON(w, map[string]any{"ok": false, "error": dlErr.Error()})
	}

	setDebianState(debianInstallState{
		State:       "downloading",
		File:        "linux",
		MirrorHost:  req.MirrorHost,
		WorkDir:     workDir,
		PreseedPath: preseedPath,
		Checks:      pre.Checks,
		TargetDisk:  targetDisk,
		Username:    username,
		Message:     "正在下载并校验 Debian 安装内核",
	})
	if err := downloadVerifiedFile(ctx, req.KernelURL, req.KernelSHA256, kernelPath, &debianProgressWriter{
		gen: gen, fileLabel: "linux", mirrorHost: req.MirrorHost, workDir: workDir,
		targetDisk: targetDisk, username: username, checks: pre.Checks, preseed: preseedPath,
	}); err != nil {
		handleDownloadErr("kernel", err)
		return
	}

	setDebianState(debianInstallState{
		State:       "downloading",
		File:        "initrd.gz",
		MirrorHost:  req.MirrorHost,
		WorkDir:     workDir,
		KernelPath:  kernelPath,
		PreseedPath: preseedPath,
		Checks:      pre.Checks,
		TargetDisk:  targetDisk,
		Username:    username,
		Message:     "正在下载并校验 Debian initrd",
	})
	if err := downloadVerifiedFile(ctx, req.InitrdURL, req.InitrdSHA256, initrdPath, &debianProgressWriter{
		gen: gen, fileLabel: "initrd.gz", mirrorHost: req.MirrorHost, workDir: workDir,
		targetDisk: targetDisk, username: username, checks: pre.Checks, kernelPath: kernelPath, preseed: preseedPath,
	}); err != nil {
		handleDownloadErr("initrd", err)
		return
	}

	if !remoteIsEnabled() {
		setDebianState(debianInstallState{State: "cancelled", MirrorHost: req.MirrorHost, WorkDir: workDir, TargetDisk: targetDisk, Username: username, Message: "已由您暂停，安装文件已下载但未进入 staged"})
		writeJSON(w, map[string]any{"ok": false, "state": "cancelled", "error": "remote control paused by customer"})
		return
	}
	msg := "前置校验、危险确认与内核/initrd SHA256 校验已完成；ESP/BCD 引导写入与重启需在 Windows 测试机实测后启用"
	setDebianState(debianInstallState{
		State:       "staged",
		MirrorHost:  req.MirrorHost,
		WorkDir:     workDir,
		KernelPath:  kernelPath,
		InitrdPath:  initrdPath,
		PreseedPath: preseedPath,
		Checks:      pre.Checks,
		TargetDisk:  targetDisk,
		Username:    username,
		Percent:     100,
		Message:     msg,
	})
	addOp("已完成 Debian 安装文件校验（待实机启用引导写入）")
	writeJSON(w, map[string]any{
		"ok":                      true,
		"state":                   "staged",
		"message":                 msg,
		"work_dir":                workDir,
		"kernel_url":              req.KernelURL,
		"initrd_url":              req.InitrdURL,
		"agent_url":               req.AgentURL,
		"carry_over":              carryOver,
		"carry_over_config":       carryOver,
		"carry_over_has_auth_key": carryOver && cfg.AuthKey != "",
		"username":                username,
		"password":                password,
		"target_disk":             targetDisk,
		"precheck":                pre,
	})
}
