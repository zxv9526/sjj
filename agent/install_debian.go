package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

type diskInfo struct {
	Number         string `json:"number"`
	PartitionStyle string `json:"partition_style"`
	BusType        string `json:"bus_type"`
	IsBoot         bool   `json:"is_boot"`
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
)

func setDebianState(st debianInstallState) {
	st.UpdatedAt = time.Now().Format("15:04:05")
	debianMu.Lock()
	debianSt = st
	debianMu.Unlock()
}

func getDebianState() debianInstallState {
	debianMu.Lock()
	defer debianMu.Unlock()
	return debianSt
}

func cancelDebianByPause() {
	debianMu.Lock()
	cancel := debianCancel
	downloading := debianSt.State == "downloading"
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

// parseDiskInfos parses detect.go DiskStyle lines, e.g. "0 GPT Bus=NVMe Boot=True 512GB".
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
			if strings.HasPrefix(tok, "Bus=") {
				d.BusType = strings.TrimPrefix(tok, "Bus=")
			} else if strings.HasPrefix(tok, "Boot=") {
				d.IsBoot = strings.EqualFold(strings.TrimPrefix(tok, "Boot="), "true")
			} else if strings.HasSuffix(strings.ToUpper(tok), "GB") || strings.HasSuffix(strings.ToUpper(tok), "TB") {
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
	if r.Header.Get("X-Agent-Token") != token {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !guardRemote(w, "检查 Debian 安装前置条件") {
		return
	}
	defer beginRemoteOp()()
	res := evaluateDebianPrecheck(r.Context())
	writeJSON(w, res)
}

func handleDebianStatus(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Agent-Token") != token {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	writeJSON(w, getDebianState())
}

func isSafeMirrorHost(h string) bool {
	if h == "" || len(h) > 120 {
		return false
	}
	for _, c := range h {
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '-') {
			return false
		}
	}
	return true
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
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	out := make([]byte, 16)
	for i, v := range b {
		out[i] = chars[int(v)%len(chars)]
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

func resolveTargetDisk(requested string, disks []diskInfo) (string, string) {
	targetDisk := strings.TrimSpace(requested)
	if targetDisk == "" {
		if len(disks) == 0 {
			return "", "无法解析磁盘列表，请先检查 /detect 结果并在 target_disk 明确指定目标盘（如 /dev/nvme0n1 或 /dev/sda）"
		}
		if len(disks) > 1 {
			return "", "检测到多块硬盘，请在 target_disk 明确指定目标盘（如 /dev/nvme0n1 或 /dev/sda）"
		}
		d := disks[0]
		bus := strings.ToUpper(d.BusType)
		switch bus {
		case "NVME":
			return "/dev/nvme0n1", ""
		case "SATA", "ATA", "SCSI", "SAS", "RAID", "IDE":
			return "/dev/sda", ""
		case "USB":
			return "", "唯一检测到的磁盘为 USB 设备（Bus=USB），拒绝自动选中；如确认安装请显式传入 target_disk"
		default:
			return "", fmt.Sprintf("未知磁盘总线类型 (%s)，请在 target_disk 明确指定目标盘", d.BusType)
		}
	}
	if !isSafeTargetDisk(targetDisk) {
		return "", "invalid_format"
	}
	if len(disks) > 0 {
		isNVMeReq := strings.HasPrefix(targetDisk, "/dev/nvme")
		isSDReq := strings.HasPrefix(targetDisk, "/dev/sd")
		hasNVMe, hasNonNVMe := false, false
		for _, d := range disks {
			if strings.EqualFold(d.BusType, "NVMe") {
				hasNVMe = true
			} else {
				hasNonNVMe = true
			}
		}
		if isNVMeReq && !hasNVMe {
			return "", "target_disk 指定为 NVMe 设备，但本机未检测到 Bus=NVMe 磁盘"
		}
		if isSDReq && !hasNonNVMe {
			return "", "target_disk 指定为 SATA/sd* 设备，但本机仅检测到 NVMe 磁盘（应为 /dev/nvme0n1 等）"
		}
	}
	return targetDisk, ""
}

func buildDebianPreseed(mirrorHost, username, password, targetDisk string) string {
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
d-i preseed/late_command string in-target systemctl enable ssh; in-target mkdir -p /srv/nas /srv/immich/library /srv/immich/postgres /srv/chat; in-target chown -R 1000:1000 /srv/nas /srv/chat; in-target sh -c 'echo family-nas > /etc/family-nas-marker'
d-i finish-install/reboot_in_progress note
`, mirrorHost, username, password, password, targetDisk, targetDisk)
}

type debianProgressWriter struct {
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
		}
		setDebianState(debianInstallState{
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

func downloadVerifiedFile(ctx context.Context, rawURL, expectSHA, dest string, prog *debianProgressWriter) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("http status %d", resp.StatusCode)
	}
	part := dest + ".part"
	f, err := os.Create(part)
	if err != nil {
		return err
	}
	h := sha256.New()
	var dst io.Writer = io.MultiWriter(f, h)
	if prog != nil {
		prog.total = resp.ContentLength
		prog.w = dst
		dst = prog
	}
	_, copyErr := io.Copy(dst, resp.Body)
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

// POST /install/debian
// 前置硬校验 + danger 确认校验 + 国内源 preseed 生成与镜像 SHA256 下载校验骨架。
// 在测试小主机完成实机验证前，不直接写 ESP/BCD 或执行 shutdown 重启。
func handleDebianInstall(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Agent-Token") != token {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		KernelURL    string `json:"kernel_url"`
		KernelSHA256 string `json:"kernel_sha256"`
		InitrdURL    string `json:"initrd_url"`
		InitrdSHA256 string `json:"initrd_sha256"`
		MirrorHost   string `json:"mirror_host"`
		InstructID   int    `json:"instruct_id"`
		DryRun       bool   `json:"dry_run"`
		TargetDisk   string `json:"target_disk"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request: invalid json", http.StatusBadRequest)
		return
	}
	if req.MirrorHost == "" {
		req.MirrorHost = "mirrors.tuna.tsinghua.edu.cn"
	}
	if !isSafeMirrorHost(req.MirrorHost) {
		http.Error(w, "bad request: invalid mirror_host", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.KernelURL) == "" {
		req.KernelURL = fmt.Sprintf("https://%s/debian/dists/bookworm/main/installer-amd64/current/images/netboot/debian-installer/amd64/linux", req.MirrorHost)
	}
	if strings.TrimSpace(req.InitrdURL) == "" {
		req.InitrdURL = fmt.Sprintf("https://%s/debian/dists/bookworm/main/installer-amd64/current/images/netboot/debian-installer/amd64/initrd.gz", req.MirrorHost)
	}
	if !strings.HasPrefix(req.KernelURL, "https://") && !strings.HasPrefix(req.KernelURL, "http://") {
		http.Error(w, "bad request: valid kernel_url required", http.StatusBadRequest)
		return
	}
	if !strings.HasPrefix(req.InitrdURL, "https://") && !strings.HasPrefix(req.InitrdURL, "http://") {
		http.Error(w, "bad request: valid initrd_url required", http.StatusBadRequest)
		return
	}
	if !isValidSHA256Hex(req.KernelSHA256) || !isValidSHA256Hex(req.InitrdSHA256) {
		http.Error(w, fmt.Sprintf("bad request: valid 64-hex kernel_sha256 and initrd_sha256 required (see https://%s/debian/dists/bookworm/main/installer-amd64/current/images/SHA256SUMS)", req.MirrorHost), http.StatusBadRequest)
		return
	}
	if !guardRemote(w, "准备安装 Debian 系统") {
		return
	}
	defer beginRemoteOp()()

	instructMu.Lock()
	curID, curAck, curDanger := instructID, instructAcked, instructDanger
	instructMu.Unlock()
	if req.InstructID <= 0 || req.InstructID != curID || !curDanger || !curAck {
		writeJSON(w, map[string]any{
			"ok":    false,
			"error": "必须先推送 danger=true 清盘确认弹窗并等待客户点击确认后才能继续",
		})
		return
	}

	setDebianState(debianInstallState{State: "checking", MirrorHost: req.MirrorHost, Message: "正在执行安装前置安全校验"})
	pre := evaluateDebianPrecheck(r.Context())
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
	preseed := buildDebianPreseed(req.MirrorHost, username, password, targetDisk)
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
			"ok":              true,
			"state":           "dry_run_ok",
			"precheck":        pre,
			"preseed_preview": strings.ReplaceAll(preseed, password, "***"),
			"kernel_url":      req.KernelURL,
			"initrd_url":      req.InitrdURL,
			"username":        username,
			"password":        password,
			"target_disk":     targetDisk,
		})
		return
	}

	workDir := "debian-install"
	if exe, err := os.Executable(); err == nil {
		workDir = filepath.Join(filepath.Dir(exe), "debian-install")
	}
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		setDebianState(debianInstallState{State: "error", TargetDisk: targetDisk, Username: username, Message: err.Error()})
		writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	preseedPath := filepath.Join(workDir, "preseed.cfg")
	if err := os.WriteFile(preseedPath, []byte(preseed), 0o600); err != nil {
		setDebianState(debianInstallState{State: "error", TargetDisk: targetDisk, Username: username, Message: err.Error()})
		writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	kernelPath := filepath.Join(workDir, "linux")
	initrdPath := filepath.Join(workDir, "initrd.gz")
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Minute)
	debianMu.Lock()
	debianCancel = cancel
	debianCancelReason = ""
	debianMu.Unlock()
	defer func() {
		cancel()
		debianMu.Lock()
		debianCancel = nil
		debianCancelReason = ""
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
		fileLabel: "linux", mirrorHost: req.MirrorHost, workDir: workDir,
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
		fileLabel: "initrd.gz", mirrorHost: req.MirrorHost, workDir: workDir,
		targetDisk: targetDisk, username: username, checks: pre.Checks, kernelPath: kernelPath, preseed: preseedPath,
	}); err != nil {
		handleDownloadErr("initrd", err)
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
		"ok":          true,
		"state":       "staged",
		"message":     msg,
		"work_dir":    workDir,
		"kernel_url":  req.KernelURL,
		"initrd_url":  req.InitrdURL,
		"username":    username,
		"password":    password,
		"target_disk": targetDisk,
		"precheck":    pre,
	})
}
