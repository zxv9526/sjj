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

type diskInfo struct {
	Number         string `json:"number"`
	PartitionStyle string `json:"partition_style"`
	BusType        string `json:"bus_type"`
	IsBoot         bool   `json:"is_boot"`
	IsSystem       bool   `json:"is_system"`
	Removable      bool   `json:"removable"`
	Size           string `json:"size"`
	Raw            string `json:"raw"`
	// 身份字段：型号/序列号/精确容量。Windows 下由
	// queryWindowsDiskIdentities（Get-Disk + Win32_DiskDrive）
	// 尽量补齐，或 detect 输出带 Model=/Serial=/SizeBytes= 时解析。
	// 任一缺失/占位/冲突都视为身份不明，目标盘校验 fail-closed，
	// 绝不只凭 /dev 名或 Disk Number 认盘。
	Model            string `json:"model,omitempty"`
	SerialNumber     string `json:"serial_number,omitempty"`
	SizeBytes        int64  `json:"size_bytes,omitempty"`
	LinuxDevice      string `json:"linux_device,omitempty"`
	IdentityConflict string `json:"identity_conflict,omitempty"`
}

// diskIdentity 已校验通过的目标盘身份（binding/plan/状态共用）。
type diskIdentity struct {
	Model        string `json:"model"`
	SerialNumber string `json:"serial_number"`
	SizeBytes    int64  `json:"size_bytes"`
	BusType      string `json:"bus_type"`
	LinuxDevice  string `json:"linux_device"`
	WindowsDisk  string `json:"windows_disk_number"`
}

// espBCDStatus ESP/BCD 引导写入的真实状态：未实现、未真机验证。
// staged 只表示安装文件下载校验完成，绝不代表已写引导/已刷机。
const espBCDStatus = "not_implemented_not_verified_on_real_hardware"

const espBCDNote = "ESP/BCD 引导写入尚未实现、未经真机验证：本次仅下载校验安装文件并暂存（staged），不会写 ESP/BCD、不会重启、不会擦除磁盘；真正整盘擦除发生在后续引导写入启用并重启进入 Debian 安装器时"

// ensureBootWriteBlocked 引导写入硬阻断：真机验证前任何调用都拒绝，
// 防止后续代码误以为 staged 即可写 ESP/BCD 或重启。
func ensureBootWriteBlocked() error {
	return errors.New("ESP/BCD boot write is not implemented and not verified on real hardware; staged only, refusing to write boot entries or reboot")
}

type debianPrecheckResult struct {
	Ready           bool            `json:"ready"`
	Checks          map[string]bool `json:"checks"`
	BlockingReasons []string        `json:"blocking_reasons"`
	WiredNICs       []string        `json:"wired_nics,omitempty"`
	Disks           []diskInfo      `json:"disks,omitempty"`
	IdentityNote    string          `json:"identity_note,omitempty"`
	// Ready 只表示可进入 staged 准备；BootReady 恒 false，
	// ESP/BCD 未实现未真机验证前不允许宣称可刷机/可重启。
	ReadyForStaged bool           `json:"ready_for_staged"`
	BootReady      bool           `json:"boot_ready"`
	ESPBCDStatus   string         `json:"esp_bcd_status"`
	FirmwareNote   string         `json:"firmware_note,omitempty"`
	Detected       map[string]any `json:"detected"`
	RawReport      string         `json:"raw_report,omitempty"`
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
	// 目标盘身份随状态持久化（型号/序列号/容量/总线），重启后仍可
	// 核对 staged 对应哪块物理盘；机密（密码/token/auth key）绝不进状态。
	TargetIdentity   *diskIdentity `json:"target_identity,omitempty"`
	PlanID           string        `json:"plan_id,omitempty"`
	BindingSHA256    string        `json:"binding_sha256,omitempty"`
	DryRun           bool          `json:"dry_run,omitempty"`
	ESPBCDStatus     string        `json:"esp_bcd_status,omitempty"`
	BootWriteEnabled bool          `json:"boot_write_enabled"`
	PreseedExpiresAt string        `json:"preseed_expires_at,omitempty"`
	PreseedCleanup   string        `json:"preseed_cleanup,omitempty"`
	Username         string        `json:"username,omitempty"`
	UpdatedAt        string        `json:"updated_at,omitempty"`
	UpdatedAtRFC3339 string        `json:"updated_at_rfc3339,omitempty"`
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
	// 状态持久化：debianStateDirOverride 仅测试注入；生产用 cfgDir
	// （状态目录）。debianStateLoaded 保证重启后只从磁盘恢复一次，
	// 之后以内存为准，避免旧文件覆盖新状态。
	debianStateDirOverride string
	debianStateLoaded      bool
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
	if st.TargetIdentity != nil {
		id := *st.TargetIdentity
		st.TargetIdentity = &id
	}
	return st
}

// debianStateDir 状态目录：测试注入 > cfgDir（loadTailscaleConfig
// 设定的状态目录）> exec 审计目录。都未知时返回空、跳过持久化，
// 绝不退到 exe 目录乱写（测试/只读安装目录都会被污染）。
func debianStateDir() string {
	if debianStateDirOverride != "" {
		return debianStateDirOverride
	}
	if cfgDir != "" {
		return cfgDir
	}
	execAuditMu.Lock()
	defer execAuditMu.Unlock()
	if execAuditPath != "" {
		return filepath.Dir(execAuditPath)
	}
	return ""
}

func debianStatePath() string {
	dir := debianStateDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "debian-install-state.json")
}

var debianStateURLRe = regexp.MustCompile(`https?://\S+`)

// sanitizeDebianStateForDisk 落盘前脱敏：状态结构本身不含密码/token/
// auth key，这里再兜底抹掉 Message 里可能带出的签名下载 URL。
func sanitizeDebianStateForDisk(st debianInstallState) debianInstallState {
	st = copyDebianState(st)
	st.Message = debianStateURLRe.ReplaceAllString(st.Message, "[url]")
	if len(st.Message) > 500 {
		st.Message = st.Message[:500]
	}
	return st
}

// writeFileAtomic0600 原子写 0600 文件：临时文件 O_EXCL+0600、
// fsync、rename、目录 fsync（Windows 跳过目录 fsync，见 syncConfigDir）。
func writeFileAtomic0600(path string, b []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	_ = os.Chmod(dir, 0o700)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	_ = os.Chmod(path, 0o600)
	return syncConfigDir(dir)
}

// persistDebianState 状态落盘到状态目录（0600），重启可读。
// 只落非机密字段（sanitize 兜底）；失败返回 error 供 staged 响应标注，
// 不假装已持久化。
func persistDebianState(st debianInstallState) error {
	path := debianStatePath()
	if path == "" {
		return errors.New("state dir unknown, debian state not persisted")
	}
	b, err := json.MarshalIndent(sanitizeDebianStateForDisk(st), "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic0600(path, append(b, '\n'))
}

var validDebianStates = map[string]bool{
	"idle": true, "checking": true, "dry_run_ok": true, "downloading": true,
	"staged": true, "staged_expired": true, "cancelled": true,
	"blocked": true, "error": true,
}

// loadPersistedDebianState 从状态目录恢复（重启路径）。文件不存在/
// 损坏/状态非法返回 false（保持 idle，不编造状态）；恢复到
// checking/downloading 说明上次 agent 中途退出，改判 error 中断，
// 绝不假装还在下载或已 staged；staged 时校验 preseed 是否过期/丢失。
func loadPersistedDebianState() (debianInstallState, bool) {
	path := debianStatePath()
	if path == "" {
		return debianInstallState{}, false
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return debianInstallState{}, false
	}
	var st debianInstallState
	if json.Unmarshal(b, &st) != nil || !validDebianStates[st.State] {
		return debianInstallState{}, false
	}
	if st.ESPBCDStatus == "" {
		st.ESPBCDStatus = espBCDStatus
	}
	st.BootWriteEnabled = false
	switch st.State {
	case "checking", "downloading":
		st.State = "error"
		st.Message = "agent 重启，上次 Debian 安装准备已中断（未写 ESP/BCD、未擦除磁盘）；请重新执行 dry-run 与 danger 确认"
		st.Percent = 0
	case "staged":
		if st.PreseedPath == "" {
			st.State = "staged_expired"
			st.Message = "staged 记录缺少 preseed 路径，已失效（未写 ESP/BCD）；请重新准备"
		} else if expired, _ := preseedExpired(st.PreseedPath, time.Now()); expired {
			_ = cleanupStagedPreseed(st.WorkDir, "expired-on-restart")
			st.State = "staged_expired"
			st.Message = "staged preseed 已过期并已清理（含机密文件已删除，未写 ESP/BCD）；请重新 dry-run 与 danger 确认"
			st.PreseedPath = ""
		}
	}
	return copyDebianState(st), true
}

// ensureDebianStateLoadedLocked 调用方须持有 debianMu。内存为 idle
// 且尚未恢复过时从磁盘恢复一次；状态目录未知时不标记已恢复，
// 等 cfgDir 就绪后下次再试。
func ensureDebianStateLoadedLocked() {
	if debianStateLoaded || debianSt.State != "idle" {
		return
	}
	if debianStatePath() == "" {
		return
	}
	debianStateLoaded = true
	if st, ok := loadPersistedDebianState(); ok && st.State != "idle" {
		debianSt = st
		// 恢复后把中断/过期改判结果写回，保持磁盘与内存一致。
		_ = persistDebianState(debianSt)
	}
}

func stampDebianState(st *debianInstallState) {
	now := time.Now()
	st.UpdatedAt = now.Format("15:04:05")
	st.UpdatedAtRFC3339 = now.Format(time.RFC3339)
	if st.ESPBCDStatus == "" {
		st.ESPBCDStatus = espBCDStatus
	}
	st.BootWriteEnabled = false
}

func setDebianState(st debianInstallState) {
	stampDebianState(&st)
	debianMu.Lock()
	debianStateLoaded = true
	debianSt = copyDebianState(st)
	snapshot := copyDebianState(debianSt)
	debianMu.Unlock()
	// 落盘在锁外做，避免磁盘 IO 堵住状态读取；失败不回滚内存状态，
	// staged 响应会单独标注 state_persisted。
	_ = persistDebianState(snapshot)
}

// setDebianStateGen 代际校验版：旧安装 goroutine 的进度/结果
// 不得串写到新一次安装的状态上。返回是否写入。
func setDebianStateGen(gen int64, st debianInstallState) bool {
	stampDebianState(&st)
	debianMu.Lock()
	if debianGen != gen {
		debianMu.Unlock()
		return false
	}
	debianStateLoaded = true
	debianSt = copyDebianState(st)
	snapshot := copyDebianState(debianSt)
	debianMu.Unlock()
	_ = persistDebianState(snapshot)
	return true
}

func getDebianState() debianInstallState {
	debianMu.Lock()
	defer debianMu.Unlock()
	ensureDebianStateLoadedLocked()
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
// 兼容扩展身份 token（detect 后续可直接输出）：
// Model=<无空格或 ModelB64=> Serial=/SerialNumber=/SerialB64=
// SizeBytes=<精确字节>。含空格的型号请用 B64 变体，避免解析歧义。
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
			case strings.HasPrefix(low, "system="):
				d.IsSystem = strings.EqualFold(tok[len("System="):], "true")
			case strings.HasPrefix(low, "removable="):
				v := tok[len("Removable="):]
				// 值不是明确的 false 一律按 removable 处理（fail-closed）：
				// 检测输出异常时宁可拒绝选盘，也不能把移动盘当内置盘刷。
				d.Removable = !strings.EqualFold(v, "false")
			case strings.HasPrefix(low, "modelb64="):
				if v, err := base64.StdEncoding.DecodeString(tok[len("ModelB64="):]); err == nil {
					d.Model = strings.TrimSpace(string(v))
				}
			case strings.HasPrefix(low, "model="):
				d.Model = tok[len("Model="):]
			case strings.HasPrefix(low, "serialb64="):
				if v, err := base64.StdEncoding.DecodeString(tok[len("SerialB64="):]); err == nil {
					d.SerialNumber = strings.TrimSpace(string(v))
				}
			case strings.HasPrefix(low, "serialnumber="):
				d.SerialNumber = tok[len("SerialNumber="):]
			case strings.HasPrefix(low, "serial="):
				d.SerialNumber = tok[len("Serial="):]
			case strings.HasPrefix(low, "sizebytes="):
				if n, err := strconv.ParseInt(tok[len("SizeBytes="):], 10, 64); err == nil && n > 0 {
					d.SizeBytes = n
				}
			case strings.HasSuffix(strings.ToUpper(tok), "GB") || strings.HasSuffix(strings.ToUpper(tok), "TB"):
				d.Size = tok
			}
		}
		out = append(out, d)
	}
	if mapped, mapErr := mapDetectedDisks(out); mapErr == "" {
		byNumber := map[string]string{}
		for dev, md := range mapped {
			byNumber[md.Number] = dev
		}
		for i := range out {
			out[i].LinuxDevice = byNumber[out[i].Number]
		}
	}
	return out
}

// ---- 目标盘身份绑定 ----
// 身份 = 型号 + 序列号 + 精确容量 + 总线，缺一/占位/冲突/重复
// 一律 fail-closed。binding 与 danger plan 绑身份哈希而非仅 /dev 名：
// 换一块同名设备（拔插/换盘）后旧确认自动失效。

func normalizeDiskModel(m string) string {
	return strings.ToLower(strings.Join(strings.Fields(m), " "))
}

// normalizeDiskSerial 序列号规范化：去空白/连字符/下划线并大写，
// 消除 Windows 不同来源（Get-Disk 带尾随空格等）的格式差异。
func normalizeDiskSerial(sn string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(sn) {
		if r == ' ' || r == '\t' || r == '-' || r == '_' || r == '.' {
			continue
		}
		b.WriteRune(r)
	}
	return strings.ToUpper(b.String())
}

func isPlaceholderIdentity(v string) bool {
	n := normalizeDiskSerial(v)
	switch n {
	case "", "UNKNOWN", "NONE", "NA", "NOTSPECIFIED", "DEFAULTSTRING",
		"TOBEFILLEDBYOEM", "SERIALNUMBER", "0", "0000", "00000000",
		"000000000000", "FFFFFFFF", "12345678", "123456789":
		return true
	}
	allSame := true
	for i := 1; i < len(n); i++ {
		if n[i] != n[0] {
			allSame = false
			break
		}
	}
	return allSame && len(n) >= 4
}

// parseApproxDiskSize 解析 detect 的约数容量（"512GB"/"1TB"，十进制）。
// 仅作身份容量的兜底与冲突比对，精确容量优先用 SizeBytes。
func parseApproxDiskSize(size string) int64 {
	size = strings.ToUpper(strings.TrimSpace(size))
	for _, suf := range []struct {
		s string
		m float64
	}{{"TB", 1e12}, {"GB", 1e9}, {"MB", 1e6}} {
		if strings.HasSuffix(size, suf.s) {
			if f, err := strconv.ParseFloat(strings.TrimSuffix(size, suf.s), 64); err == nil && f > 0 {
				return int64(f * suf.m)
			}
			return 0
		}
	}
	return 0
}

func (d diskInfo) effectiveSizeBytes() int64 {
	if d.SizeBytes > 0 {
		return d.SizeBytes
	}
	return parseApproxDiskSize(d.Size)
}

// validateDiskIdentity 返回空串表示身份可信，否则为拒绝原因。
func validateDiskIdentity(d diskInfo) string {
	if d.IdentityConflict != "" {
		return fmt.Sprintf("磁盘 %s 身份来源冲突（%s），拒绝安装（fail-closed）", d.Number, d.IdentityConflict)
	}
	if strings.TrimSpace(d.Model) == "" || isPlaceholderIdentity(d.Model) {
		return fmt.Sprintf("磁盘 %s 未取得可信型号（Model=%q），身份不明拒绝安装（fail-closed）", d.Number, d.Model)
	}
	if sn := normalizeDiskSerial(d.SerialNumber); len(sn) < 4 || isPlaceholderIdentity(d.SerialNumber) {
		return fmt.Sprintf("磁盘 %s 未取得可信序列号（SerialNumber=%q），身份不明拒绝安装（fail-closed）", d.Number, d.SerialNumber)
	}
	if d.SizeBytes <= 0 {
		// 只有 detect 约数（如 512GB）不算精确容量：binding/plan
		// 展示的字节数必须可信，缺精确值 fail-closed。
		return fmt.Sprintf("磁盘 %s 未取得精确容量字节数（仅有约数 %q），身份不明拒绝安装（fail-closed）", d.Number, d.Size)
	}
	size := d.SizeBytes
	if size < 8*1000*1000*1000 {
		return fmt.Sprintf("磁盘 %s 容量 %s 过小，不像是内置系统盘，拒绝安装（fail-closed）", d.Number, formatDiskCapacity(size))
	}
	if strings.TrimSpace(d.BusType) == "" || strings.EqualFold(strings.TrimSpace(d.BusType), "Unknown") {
		return fmt.Sprintf("磁盘 %s 总线类型未知，无法确认 Linux 映射，拒绝安装（fail-closed）", d.Number)
	}
	return ""
}

func (d diskInfo) identity(linuxDevice string) diskIdentity {
	return diskIdentity{
		Model:        strings.Join(strings.Fields(d.Model), " "),
		SerialNumber: strings.TrimSpace(d.SerialNumber),
		SizeBytes:    d.effectiveSizeBytes(),
		BusType:      strings.TrimSpace(d.BusType),
		LinuxDevice:  linuxDevice,
		WindowsDisk:  d.Number,
	}
}

// identityKey 稳定身份键（规范化后），plan.Device 与 binding 用它，
// 换盘/换容量/换总线都会改变，旧 danger 确认随之失效。
func (id diskIdentity) identityKey() string {
	return fmt.Sprintf("disk:v1|serial=%s|model=%s|size_bytes=%d|bus=%s",
		normalizeDiskSerial(id.SerialNumber), normalizeDiskModel(id.Model),
		id.SizeBytes, strings.ToUpper(strings.TrimSpace(id.BusType)))
}

func (id diskIdentity) identityHash() string {
	sum := sha256.Sum256([]byte(id.identityKey()))
	return hex.EncodeToString(sum[:])
}

// expectedDiskIdentity 客服可选传入的期望身份（来自 /check 结果），
// 传入任一字段就必须与实测一致，不一致（尤其容量）fail-closed。
type expectedDiskIdentity struct {
	Model     string
	Serial    string
	SizeBytes int64
}

func (e expectedDiskIdentity) check(id diskIdentity) string {
	if strings.TrimSpace(e.Model) != "" && normalizeDiskModel(e.Model) != normalizeDiskModel(id.Model) {
		return fmt.Sprintf("目标盘型号不匹配：期望 %q，实测 %q（%s），拒绝安装（fail-closed）", e.Model, id.Model, id.LinuxDevice)
	}
	if strings.TrimSpace(e.Serial) != "" && normalizeDiskSerial(e.Serial) != normalizeDiskSerial(id.SerialNumber) {
		return fmt.Sprintf("目标盘序列号不匹配：期望 %q，实测 %q（%s），可能已换盘，拒绝安装（fail-closed）", e.Serial, id.SerialNumber, id.LinuxDevice)
	}
	if e.SizeBytes > 0 {
		diff := e.SizeBytes - id.SizeBytes
		if diff < 0 {
			diff = -diff
		}
		// 容忍厂商标注约数（512GB vs 精确字节）约 1% 误差，
		// 超出即视为容量不匹配/认错盘。
		tol := id.SizeBytes / 100
		if tol < 2*1000*1000*1000 {
			tol = 2 * 1000 * 1000 * 1000
		}
		if diff > tol {
			return fmt.Sprintf("目标盘容量不匹配：期望 %d 字节，实测 %d 字节（%s），拒绝安装（fail-closed）", e.SizeBytes, id.SizeBytes, id.LinuxDevice)
		}
	}
	return ""
}

// windowsDiskIdentityScript 在 Windows 上尽量取每块盘的
// FriendlyName/Model/SerialNumber/Size/BusType（Get-Disk 为主，
// Win32_DiskDrive 按 Index 补 Model/SerialNumber）。只读查询。
const windowsDiskIdentityScript = `
$ErrorActionPreference='SilentlyContinue'
$byIndex=@{}
try { Get-CimInstance Win32_DiskDrive | ForEach-Object { $byIndex[[int]$_.Index]=$_ } } catch {}
$out=@()
try {
  Get-Disk | ForEach-Object {
    $dd=$byIndex[[int]$_.Number]
    $model="$($_.FriendlyName)"; if($dd -and "$($dd.Model)".Trim()){ $model="$($dd.Model)" }
    $serial="$($_.SerialNumber)"; if(-not $serial.Trim() -and $dd){ $serial="$($dd.SerialNumber)" }
    $serialWin32=""; if($dd){ $serialWin32="$($dd.SerialNumber)" }
    $out += [pscustomobject]@{
      number="$($_.Number)"; model=$model.Trim(); serial_number=$serial.Trim();
      serial_win32=$serialWin32.Trim(); size_bytes=[int64]$_.Size;
      bus_type="$($_.BusType)"; partition_style="$($_.PartitionStyle)";
      is_boot=[bool]$_.IsBoot; is_system=[bool]$_.IsSystem; media_type=$(if($dd){"$($dd.MediaType)"}else{""})
    }
  }
} catch {}
$out | ConvertTo-Json -Compress
`

type windowsDiskIdentityRow struct {
	Number         string `json:"number"`
	Model          string `json:"model"`
	SerialNumber   string `json:"serial_number"`
	SerialWin32    string `json:"serial_win32"`
	SizeBytes      int64  `json:"size_bytes"`
	BusType        string `json:"bus_type"`
	PartitionStyle string `json:"partition_style"`
	IsBoot         bool   `json:"is_boot"`
	IsSystem       bool   `json:"is_system"`
	MediaType      string `json:"media_type"`
}

// parseWindowsDiskIdentityJSON 解析身份查询输出（数组或单对象）。
func parseWindowsDiskIdentityJSON(b []byte) ([]windowsDiskIdentityRow, error) {
	b = []byte(strings.TrimSpace(string(b)))
	if len(b) == 0 || string(b) == "null" {
		return nil, errors.New("empty disk identity output")
	}
	var rows []windowsDiskIdentityRow
	if err := json.Unmarshal(b, &rows); err == nil {
		return rows, nil
	}
	var one windowsDiskIdentityRow
	if err := json.Unmarshal(b, &one); err != nil {
		return nil, err
	}
	return []windowsDiskIdentityRow{one}, nil
}

// queryWindowsDiskIdentities 可替换变量便于测试注入。
var queryWindowsDiskIdentities = func(ctx context.Context) ([]windowsDiskIdentityRow, error) {
	if runtime.GOOS != "windows" {
		return nil, errors.New("disk identity query only on windows")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-Command",
		"[Console]::OutputEncoding=[Text.Encoding]::UTF8; "+windowsDiskIdentityScript)
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	return parseWindowsDiskIdentityJSON(out)
}

// enrichDiskIdentities 把身份查询结果按 Disk Number 合并进 detect
// 磁盘列表。返回 (合并后列表, 说明, 映射是否不确定)。
// 数量/编号对不上、序列号两来源冲突、容量与 detect 约数差太多
// 都标记冲突/不确定，目标校验 fail-closed，绝不猜。
func enrichDiskIdentities(ctx context.Context, disks []diskInfo) ([]diskInfo, string, bool) {
	rows, err := queryWindowsDiskIdentities(ctx)
	if err != nil || len(rows) == 0 {
		return disks, "未能取得磁盘型号/序列号身份（Get-Disk/Win32_DiskDrive 查询失败），身份不明时拒绝安装（fail-closed）", false
	}
	byNumber := map[string]windowsDiskIdentityRow{}
	for _, r := range rows {
		if _, dup := byNumber[r.Number]; dup {
			return disks, fmt.Sprintf("磁盘身份查询出现重复编号 %s，映射不确定，拒绝安装（fail-closed）", r.Number), true
		}
		byNumber[r.Number] = r
	}
	uncertain := false
	note := ""
	if len(rows) != len(disks) {
		uncertain = true
		note = fmt.Sprintf("detect 磁盘数 %d 与身份查询磁盘数 %d 不一致，Linux 映射不确定，拒绝安装（fail-closed）", len(disks), len(rows))
	}
	out := append([]diskInfo(nil), disks...)
	for i := range out {
		r, ok := byNumber[out[i].Number]
		if !ok {
			uncertain = true
			out[i].IdentityConflict = "身份查询中无此 Disk Number"
			continue
		}
		delete(byNumber, out[i].Number)
		if out[i].Model == "" {
			out[i].Model = strings.TrimSpace(r.Model)
		} else if r.Model != "" {
			a, b := normalizeDiskModel(out[i].Model), normalizeDiskModel(r.Model)
			if a != b && !strings.Contains(a, b) && !strings.Contains(b, a) {
				out[i].IdentityConflict = "detect 与身份查询型号不一致"
			}
		}
		serial := strings.TrimSpace(r.SerialNumber)
		if serial == "" {
			serial = strings.TrimSpace(r.SerialWin32)
		}
		if r.SerialNumber != "" && r.SerialWin32 != "" &&
			normalizeDiskSerial(r.SerialNumber) != normalizeDiskSerial(r.SerialWin32) &&
			!isPlaceholderIdentity(r.SerialNumber) && !isPlaceholderIdentity(r.SerialWin32) {
			out[i].IdentityConflict = "Get-Disk 与 Win32_DiskDrive 序列号不一致"
		}
		if out[i].SerialNumber == "" {
			out[i].SerialNumber = serial
		} else if serial != "" && normalizeDiskSerial(out[i].SerialNumber) != normalizeDiskSerial(serial) {
			out[i].IdentityConflict = "detect 与身份查询序列号不一致"
		}
		if r.SizeBytes > 0 {
			if approx := parseApproxDiskSize(out[i].Size); approx > 0 {
				diff := r.SizeBytes - approx
				if diff < 0 {
					diff = -diff
				}
				if diff > approx/20+2*1000*1000*1000 {
					out[i].IdentityConflict = "detect 约数容量与身份查询精确容量差异过大"
				}
			}
			out[i].SizeBytes = r.SizeBytes
		}
		if r.BusType != "" && out[i].BusType != "" &&
			!strings.EqualFold(r.BusType, out[i].BusType) {
			out[i].IdentityConflict = fmt.Sprintf("总线类型不一致 detect=%s identity=%s", out[i].BusType, r.BusType)
		}
		if out[i].BusType == "" {
			out[i].BusType = r.BusType
		}
		// 启动/系统盘标记两来源任一为真即按真处理（fail-closed）：
		// detect 没输出 System= 时以身份查询为准，绝不因缺字段放行。
		out[i].IsBoot = out[i].IsBoot || r.IsBoot
		out[i].IsSystem = out[i].IsSystem || r.IsSystem
	}
	if len(byNumber) > 0 {
		uncertain = true
		if note == "" {
			note = "身份查询存在 detect 未列出的磁盘，Linux 映射不确定，拒绝安装（fail-closed）"
		}
	}
	// 合并后刷新 Linux 设备名展示。
	if mapped, mapErr := mapDetectedDisks(out); mapErr == "" {
		byNum := map[string]string{}
		for dev, md := range mapped {
			byNum[md.Number] = dev
		}
		for i := range out {
			out[i].LinuxDevice = byNum[out[i].Number]
		}
	}
	return out, note, uncertain
}

func evaluateDebianPrecheck(ctx context.Context) debianPrecheckResult {
	checks := map[string]bool{
		"windows_host":        runtime.GOOS == "windows",
		"is_admin":            false,
		"uefi":                false,
		"secure_boot_off":     false,
		"bitlocker_off":       false,
		"wired_ethernet":      false,
		"free_space_ok":       false,
		"disk_identity_known": false,
	}
	var reasons []string
	if runtime.GOOS != "windows" {
		reasons = append(reasons, "当前系统不是 Windows，不支持 Windows -> Debian 引导安装")
		return debianPrecheckResult{Ready: false, Checks: checks, BlockingReasons: reasons, Detected: map[string]any{},
			ESPBCDStatus: espBCDStatus, BootReady: false}
	}
	report, err := runDetect(ctx)
	parsed := parseDetectReport(report)
	if err != nil && len(parsed) == 0 {
		reasons = append(reasons, "硬件检测执行失败: "+err.Error())
		return debianPrecheckResult{Ready: false, Checks: checks, BlockingReasons: reasons, Detected: parsed, RawReport: report,
			ESPBCDStatus: espBCDStatus, BootReady: false}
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

	// 磁盘身份：detect 只有 DiskStyle 时再查 Get-Disk/Win32_DiskDrive
	// 补型号/序列号/精确容量；查不到或映射不确定则身份不明，
	// 安装阶段 fail-closed（check 阶段先明确标注）。
	disks := parseDiskInfos(parsed)
	identityNote := ""
	needEnrich := len(disks) == 0
	for _, d := range disks {
		if validateDiskIdentity(d) != "" {
			needEnrich = true
			break
		}
	}
	if needEnrich {
		var uncertain bool
		disks, identityNote, uncertain = enrichDiskIdentities(ctx, disks)
		if uncertain && identityNote != "" {
			reasons = append(reasons, identityNote)
		}
	}
	knownIdentity := 0
	for _, d := range disks {
		if validateDiskIdentity(d) == "" && !isRemovableOrUSB(d) && !isBootOrSystemDisk(d) {
			knownIdentity++
		}
	}
	if knownIdentity > 0 {
		checks["disk_identity_known"] = true
	} else {
		reasons = append(reasons, "未取得任何内置磁盘的可信身份（型号/序列号/容量），身份不明拒绝安装（fail-closed）；请查看 disks 列表与 identity_note")
		if identityNote == "" {
			identityNote = "无内置盘身份可信；多盘时须显式 target_disk 并核对型号/序列号/容量"
		}
	}

	fwNote := "preseed 已启用 non-free-firmware 与 hw-detect/load_firmware；若为新型号 2.5G 网卡（如 RTL8125/I226），需确认对应内核驱动与 firmware-realtek/firmware-misc-nonfree 可用"
	ready := len(reasons) == 0
	return debianPrecheckResult{
		Ready:           ready,
		ReadyForStaged:  ready,
		BootReady:       false,
		ESPBCDStatus:    espBCDStatus,
		Checks:          checks,
		BlockingReasons: reasons,
		WiredNICs:       wiredNICs,
		Disks:           disks,
		IdentityNote:    identityNote,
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
	st := getDebianState()
	// staged preseed 过期即清理机密文件并改判 staged_expired，
	// 不让含密码/token 的 preseed 无限期留在磁盘上。
	if st.State == "staged" && st.WorkDir != "" {
		if expired, _ := preseedExpired(preseedPathIn(st.WorkDir), time.Now()); expired {
			_ = cleanupStagedPreseed(st.WorkDir, "expired-or-missing")
			st.State = "staged_expired"
			st.Message = "staged preseed 已过期并已清理（含机密文件已删除，未写 ESP/BCD）；请重新 dry-run 与 danger 确认"
			st.PreseedPath = ""
			setDebianState(st)
			st = getDebianState()
		}
	}
	writeJSON(w, st)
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
// isBootOrSystemDisk 启动盘（ESP/BCD 所在）或系统盘（Windows 所在）
// 一律拒绝作为整盘擦除目标：引导写入/双系统 BootNext 未真机验证前，
// 擦掉它等于客户进不去系统。显式 target_disk 也不能绕过，无 override。
func isBootOrSystemDisk(d diskInfo) bool { return d.IsBoot || d.IsSystem }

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

// resolveTargetDisk 防刷错盘核心校验（fail-closed），见
// resolveTargetDiskWithIdentity。保留旧签名供既有调用/测试，
// 但同样严格校验身份：身份不明不再放行。
func resolveTargetDisk(requested string, disks []diskInfo) (string, string) {
	dev, _, errStr := resolveTargetDiskWithIdentity(requested, disks, expectedDiskIdentity{})
	return dev, errStr
}

// resolveTargetDiskWithIdentity 目标盘解析 + 身份绑定校验：
//   - 磁盘列表为空直接拒绝，显式指定 target_disk 也不能绕过；
//   - 显式指定的 target_disk 必须精确对应检测列表中的一块盘
//     （按 mapDetectedDisks 映射），且该盘非 removable/USB；
//   - 未指定时仅单盘可自动映射，多盘必须显式指定；Bus=RAID 拒绝
//     自动映射为 /dev/sda，removable/USB 单盘拒绝；
//   - 任一磁盘总线不可映射（Unknown/Storage Spaces 等）时 Linux
//     设备名顺序不确定，整体拒绝（它可能占用 sd/nvme 序号）；
//   - 目标盘身份（型号/序列号/容量/总线）缺失/占位/冲突拒绝；
//     与另一块盘序列号重复（身份不唯一）拒绝；
//   - 客服传入期望型号/序列号/容量时必须与实测一致，容量不匹配拒绝。
func resolveTargetDiskWithIdentity(requested string, disks []diskInfo, expected expectedDiskIdentity) (string, diskIdentity, string) {
	targetDisk := strings.TrimSpace(requested)
	if targetDisk != "" && !isSafeTargetDisk(targetDisk) {
		return "", diskIdentity{}, "invalid_format"
	}
	if len(disks) == 0 {
		return "", diskIdentity{}, "未检测到任何磁盘（磁盘列表为空），无法确认目标盘，拒绝安装（fail-closed）；请先检查 /detect 结果"
	}
	mapped, mapErr := mapDetectedDisks(disks)
	if mapErr != "" {
		return "", diskIdentity{}, mapErr
	}
	// Linux 映射校验：有不可映射总线的盘时，sd/nvme 序号可能被它
	// 占用而整体错位，不能只看目标盘本身。
	mappedNumbers := map[string]bool{}
	for _, md := range mapped {
		mappedNumbers[md.Number] = true
	}
	for _, d := range disks {
		if !mappedNumbers[d.Number] {
			return "", diskIdentity{}, fmt.Sprintf("磁盘 %s 总线类型 (%s) 无法映射为 Linux 设备名，整机设备名顺序不确定，拒绝安装（fail-closed）；请拔掉/移除该设备或改用 U 盘安装", d.Number, d.BusType)
		}
	}
	var selected diskInfo
	var dev string
	if targetDisk == "" {
		if len(disks) > 1 {
			return "", diskIdentity{}, "检测到多块硬盘，请在 target_disk 明确指定目标盘（如 /dev/nvme0n1 或 /dev/sda），并核对型号/序列号/容量"
		}
		d := disks[0]
		if isBootOrSystemDisk(d) {
			return "", diskIdentity{}, fmt.Sprintf("唯一检测到的磁盘为启动/系统盘（Disk %s IsBoot=%v IsSystem=%v），拒绝整盘擦除（fail-closed）；双系统/BootNext 未真机验证前不对系统盘启用 Debian 引导写入", d.Number, d.IsBoot, d.IsSystem)
		}
		if isRemovableOrUSB(d) {
			return "", diskIdentity{}, fmt.Sprintf("唯一检测到的磁盘为 removable/USB 设备（Bus=%s Removable=%v），拒绝自动选中，也不能显式指定为目标盘；请拔掉移动设备后重试", d.BusType, d.Removable)
		}
		bus := strings.ToUpper(strings.TrimSpace(d.BusType))
		if bus == "RAID" {
			return "", diskIdentity{}, "唯一检测到的磁盘 Bus=RAID，拒绝自动映射为 /dev/sda（RAID 逻辑盘在 Linux 下设备名不确定）；确认无误后请显式传入 target_disk"
		}
		switch bus {
		case "NVME", "SATA", "ATA", "SCSI", "SAS", "IDE":
			for mdev, md := range mapped {
				if md.Number == d.Number {
					dev, selected = mdev, md
				}
			}
			if dev == "" {
				return "", diskIdentity{}, fmt.Sprintf("无法把检测到的磁盘（Bus=%s）映射为 Linux 设备名，拒绝安装（fail-closed）", d.BusType)
			}
		default:
			return "", diskIdentity{}, fmt.Sprintf("磁盘总线类型 (%s) 不自动映射，请在 target_disk 明确指定目标盘", d.BusType)
		}
	} else {
		d, ok := mapped[targetDisk]
		if !ok {
			known := make([]string, 0, len(mapped))
			for mdev := range mapped {
				known = append(known, mdev)
			}
			sort.Strings(known)
			knownStr := strings.Join(known, ", ")
			if knownStr == "" {
				knownStr = "无（检测到的磁盘总线均不可映射）"
			}
			return "", diskIdentity{}, fmt.Sprintf("target_disk %s 不在检测到的磁盘列表中（检测到可映射设备: %s），拒绝安装（fail-closed）", targetDisk, knownStr)
		}
		if isBootOrSystemDisk(d) {
			return "", diskIdentity{}, fmt.Sprintf("target_disk %s 对应启动/系统盘（Disk %s IsBoot=%v IsSystem=%v），拒绝整盘擦除（fail-closed）；请改选非系统数据盘，双系统方案真机验证前不擦系统盘", targetDisk, d.Number, d.IsBoot, d.IsSystem)
		}
		if isRemovableOrUSB(d) {
			return "", diskIdentity{}, fmt.Sprintf("target_disk %s 对应 removable/USB 磁盘（Disk %s Bus=%s Removable=%v），拒绝安装；请改选内置盘", targetDisk, d.Number, d.BusType, d.Removable)
		}
		dev, selected = targetDisk, d
	}
	// 身份校验：型号/序列号/容量/总线缺一不可。
	if reason := validateDiskIdentity(selected); reason != "" {
		return "", diskIdentity{}, reason
	}
	// 身份唯一性：序列号与另一块盘重复则无法区分物理盘，拒绝。
	selSerial := normalizeDiskSerial(selected.SerialNumber)
	for _, d := range disks {
		if d.Number == selected.Number {
			continue
		}
		if normalizeDiskSerial(d.SerialNumber) == selSerial && selSerial != "" {
			return "", diskIdentity{}, fmt.Sprintf("目标盘序列号与磁盘 %s 重复，身份不唯一，拒绝安装（fail-closed）", d.Number)
		}
	}
	id := selected.identity(dev)
	if reason := expected.check(id); reason != "" {
		return "", diskIdentity{}, reason
	}
	return dev, id, ""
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
	// 以下状态文件内容（原文，firstboot 以 0600 落盘）：双系统
	// 两边共用同一身份/成员/聊天，切换后 APK 认同一台、家人令牌
	// 与聊天记录不丢。ChatJSON 必须已经过 sanitizeChatForCarry
	// （成员明文令牌已转哈希清除）；IdentityKey 为 identity.key
	// 原文（私钥，只进 preseed 0600 与目标状态目录 0600，预览
	// 打码、成功后 firstboot 自删）。媒体文件体积大不进 preseed，
	// 不携带（聊天记录里的媒体引用在新系统可能打不开，如实说明）。
	IdentityKey string
	ChatJSON    string
	SetupCode   string
}

// maxCarryChatBytes chat.json 进 preseed 的上限：preseed 的
// late_command 经 debconf 整行执行且对 script 做双重 base64，
// 聊天记录过大时会超过 Linux MAX_ARG_STRLEN（128 KB）报 E2BIG；
// 40 KB JSON 双重 base64 后约 71 KB，为整个 late_command 留足余量。
const maxCarryChatBytes = 40 << 10

// sanitizeChatForCarry 把 chat.json 清洗成可携带版本：成员明文
// 令牌转 SHA-256 哈希并清除明文（只带哈希，不带明文令牌外泄），
// 消息按上限从旧到新截断。损坏 JSON 返回错误，调用方 fail-closed
// 拒绝携带（不静默丢成员/聊天，也不带损坏文件过去）。
func sanitizeChatForCarry(b []byte) (string, error) {
	var st chatStore
	if err := json.Unmarshal(b, &st); err != nil {
		return "", fmt.Errorf("chat.json 损坏，拒绝携带（成员/聊天不会静默丢失，请先修复或关闭 carry_over_config）")
	}
	for i := range st.Members {
		if st.Members[i].Token != "" {
			if st.Members[i].TokenHash == "" {
				st.Members[i].TokenHash = memberTokenHash(st.Members[i].Token)
			}
			st.Members[i].Token = ""
		}
	}
	out, err := json.Marshal(st)
	if err != nil {
		return "", err
	}
	for len(out) > maxCarryChatBytes && len(st.Messages) > 0 {
		drop := len(st.Messages) / 4
		if drop < 1 {
			drop = 1
		}
		st.Messages = st.Messages[drop:]
		if out, err = json.Marshal(st); err != nil {
			return "", err
		}
	}
	return string(out), nil
}

// collectCarryOverState 从状态目录收集可安全携带的状态文件：
// identity.key（校验可解析才带，损坏 fail-closed 不带坏钥匙、
// 也不静默换钥）、chat.json（清洗后）、setup-code.txt（8 位
// 配置码，带过去后客户本地界面配置码不变）。文件不存在则对应
// 项为空（新系统自行生成）；存在但损坏/不可读返回错误。
func collectCarryOverState(dir string) (identity, chat, setup string, err error) {
	if dir == "" {
		return "", "", "", nil
	}
	if b, rerr := os.ReadFile(filepath.Join(dir, "identity.key")); rerr == nil {
		if _, perr := parseIdentityKey(b); perr != nil {
			return "", "", "", fmt.Errorf("identity.key 损坏，拒绝携带且不静默换钥：%v（请人工检查，或关闭 carry_over_config 后新系统生成新身份）", perr)
		}
		identity = strings.TrimSpace(string(b))
	} else if !os.IsNotExist(rerr) {
		return "", "", "", fmt.Errorf("identity.key 不可读，拒绝携带")
	}
	if b, rerr := os.ReadFile(filepath.Join(dir, "chat.json")); rerr == nil {
		clean, cerr := sanitizeChatForCarry(b)
		if cerr != nil {
			return "", "", "", cerr
		}
		chat = clean
	} else if !os.IsNotExist(rerr) {
		return "", "", "", fmt.Errorf("chat.json 不可读，拒绝携带")
	}
	if b, rerr := os.ReadFile(filepath.Join(dir, "setup-code.txt")); rerr == nil {
		if code := strings.TrimSpace(string(b)); len(code) == 8 && allDigits(code) {
			setup = code
		}
	}
	return identity, chat, setup, nil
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
	identityKey, chatJSON, setupCode := "", "", ""
	if opts.CarryOver {
		carry = "1"
		hostname, tok = opts.Hostname, opts.Token
		identityKey, chatJSON, setupCode = opts.IdentityKey, opts.ChatJSON, opts.SetupCode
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
IDENTITY_KEY_B64='__IDENTITY_KEY_B64__'
CHAT_JSON_B64='__CHAT_JSON_B64__'
SETUP_CODE_B64='__SETUP_CODE_B64__'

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
	write_secret_file "$STATE_DIR/identity.key" "$IDENTITY_KEY_B64"
	write_secret_file "$STATE_DIR/chat.json" "$CHAT_JSON_B64"
	write_secret_file "$STATE_DIR/setup-code.txt" "$SETUP_CODE_B64"
	log "restored hostname/token/tailscale.json/identity.key/chat.json/setup-code.txt into $STATE_DIR (0600)"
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
case "$AGENT_URL" in
	https://*) PROTO_REDIR='=https' ;;
	*) log "ERROR: agent_url must be https (script carries secrets); refusing plaintext download"; exit 1 ;;
esac
curl -fL --proto '=https' --proto-redir "$PROTO_REDIR" --retry 3 --retry-delay 5 --connect-timeout 15 --max-time 600 -o "$tmp" "$AGENT_URL"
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
# 机密清理：本脚本内含 carry-over 机密的 base64 编码，成功后自删，
# 不在目标系统长期留存；done 标记保证不会再被单元拉起。
# 失败路径不删（需重试恢复身份），但文件始终 0700 仅 root 可读。
log "done; family-nas-agent enabled, started and confirmed online; removing firstboot script (contained carried-over secrets)"
: > /usr/local/sbin/family-nas-firstboot.sh 2>/dev/null || true
rm -f /usr/local/sbin/family-nas-firstboot.sh
`
	r := strings.NewReplacer(
		"__AGENT_URL_B64__", b64(opts.URL),
		"__AGENT_SHA256__", strings.ToLower(strings.TrimSpace(opts.SHA256)),
		"__CARRY_OVER__", carry,
		"__HOSTNAME_B64__", b64(hostname),
		"__TOKEN_B64__", b64(tok),
		"__TAILSCALE_JSON_B64__", b64(cfgJSON),
		"__IDENTITY_KEY_B64__", b64(identityKey),
		"__CHAT_JSON_B64__", b64(chatJSON),
		"__SETUP_CODE_B64__", b64(setupCode),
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

// preseedSerialGate 安装器内序列号复核（early_command，partman 之前）：
// Linux 设备名只是按 Windows Disk Number 推测的，枚举顺序不同就会擦错盘。
// 门禁要求 /dev/disk/by-id 下存在含目标序列号的链接且 readlink -f 指向
// targetDisk，否则无限等待（停在安装器、不进 partman、不擦任何盘，
// Windows 仍可重启回去）。无序列号/序列号含非法字符同样停住（fail-closed）。
// 注意：by-id 命名含型号_序列号，序列号中的空格在 udev 里变下划线，
// 这里同时试原样与空格转下划线两种形态。
func preseedSerialGate(targetDisk, serial string) string {
	serial = strings.TrimSpace(serial)
	safe := serial != ""
	for _, r := range serial {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-' || r == ' ') {
			safe = false
		}
	}
	if !safe || !isSafeTargetDisk(targetDisk) {
		return "echo 'family-nas: target disk serial unknown, halting before partitioning (fail-closed)'; while true; do sleep 3600; done"
	}
	alt := strings.ReplaceAll(serial, " ", "_")
	return fmt.Sprintf("ok=0; for l in /dev/disk/by-id/*; do b=${l##*/}; case \"$b\" in *-part[0-9]*) continue;; esac; case \"$b\" in *_%s|*-%s|*_%s-*|*-%s-*|*_%s|*-%s|*_%s-*|*-%s-*) [ \"$(readlink -f \"$l\")\" = %s ] && ok=1;; esac; done; if [ \"$ok\" != 1 ]; then echo 'family-nas: by-id serial %s does not resolve to %s, halting before partitioning (fail-closed)'; while true; do sleep 3600; done; fi",
		serial, serial, serial, serial, alt, alt, alt, alt, targetDisk, serial, targetDisk)
}

func buildDebianPreseed(mirrorHost, username, password, targetDisk string, agentOpts debianAgentOptions) string {
	return buildDebianPreseedWithIdentity(mirrorHost, username, password, targetDisk, diskIdentity{LinuxDevice: targetDisk}, agentOpts)
}

func buildDebianPreseedWithIdentity(mirrorHost, username, password, targetDisk string, id diskIdentity, agentOpts debianAgentOptions) string {
	// firstboot 脚本与 systemd 单元以 base64 嵌入 late_command，在目标
	// 系统内解码落盘（目标系统 coreutils 必有 base64），避免 preseed
	// 里的 shell 转义；脚本按 16 KB 分块追加进 0700 目录下的临时文件，
	// 避免单个 in-target sh -c 参数超过 Linux MAX_ARG_STRLEN（128 KB）。
	scriptB64 := b64(buildFirstbootScript(agentOpts))
	unitB64 := b64(firstbootUnit)
	const maxLateCmdChunk = 16384
	lateParts := []string{
		"in-target systemctl enable ssh",
		"in-target mkdir -p /srv/nas /srv/immich/library /srv/immich/postgres /srv/chat /usr/local/sbin /etc/systemd/system /var/lib/family-nas-agent",
		"in-target chmod 0700 /var/lib/family-nas-agent",
		"in-target chown -R 1000:1000 /srv/nas /srv/chat",
		"in-target sh -c 'echo family-nas > /etc/family-nas-marker'",
		"in-target sh -c 'umask 077; : > /var/lib/family-nas-agent/.firstboot.b64'",
	}
	for i := 0; i < len(scriptB64); i += maxLateCmdChunk {
		end := i + maxLateCmdChunk
		if end > len(scriptB64) {
			end = len(scriptB64)
		}
		lateParts = append(lateParts, "in-target sh -c 'umask 077; printf %s "+scriptB64[i:end]+" >> /var/lib/family-nas-agent/.firstboot.b64'")
	}
	lateParts = append(lateParts,
		"in-target sh -c 'umask 077; rc=0; base64 -d /var/lib/family-nas-agent/.firstboot.b64 > /usr/local/sbin/family-nas-firstboot.sh || rc=$?; rm -f /var/lib/family-nas-agent/.firstboot.b64; exit $rc'",
		"in-target chmod 0700 /usr/local/sbin/family-nas-firstboot.sh",
		"in-target sh -c 'printf %s "+unitB64+" | base64 -d > /etc/systemd/system/family-nas-firstboot.service'",
		"in-target chmod 0644 /etc/systemd/system/family-nas-firstboot.service",
		"in-target systemctl enable family-nas-firstboot.service",
	)
	lateCommand := strings.Join(lateParts, "; ")
	return fmt.Sprintf(`#_preseed_V1
# WARNING: this preseed contains secrets (user password and, when
# carry-over is enabled, pairing token / Tailscale auth key in the
# base64 firstboot script). Keep 0600 in a 0700 dir, never share or
# log it, delete it after install or on expiry (see cleanup script).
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
# target disk identity: model=%s serial=%s size_bytes=%d (by-id serial gate below must pass before partman)
d-i preseed/early_command string %s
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
`, mirrorHost, username, password, password, id.Model, id.SerialNumber, id.SizeBytes, preseedSerialGate(targetDisk, id.SerialNumber), targetDisk, targetDisk, lateCommand)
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
	identity   *diskIdentity
	planID     string
	expiresAt  string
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
			State:            "downloading",
			File:             p.fileLabel,
			Downloaded:       p.done,
			Total:            p.total,
			Percent:          pct,
			MirrorHost:       p.mirrorHost,
			WorkDir:          p.workDir,
			KernelPath:       p.kernelPath,
			PreseedPath:      p.preseed,
			Checks:           p.checks,
			TargetDisk:       p.targetDisk,
			TargetIdentity:   p.identity,
			PlanID:           p.planID,
			PreseedExpiresAt: p.expiresAt,
			Username:         p.username,
			Message:          fmt.Sprintf("正在下载并校验 Debian %s", p.fileLabel),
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

// debianBindingWithIdentity binding 绑目标盘身份哈希而非仅 /dev 名：
// 同名设备换盘（序列号/型号/容量变化）后 binding 变化，旧确认失效。
func debianBindingWithIdentity(id diskIdentity, mirrorHost, kernelURL, kernelSHA, initrdURL, initrdSHA, agentURL, agentSHA string, carryOver bool, workDir, maskedPreseed, carryIDHash string) string {
	// dry_run 不进 binding：dry-run 与正式共用同一结构化 plan，
	// dry-run 只 peek 不消费，正式才消费（见 handleDebianInstall）。
	base := debianBinding(id.LinuxDevice, mirrorHost, kernelURL, kernelSHA,
		initrdURL, initrdSHA, agentURL, agentSHA, carryOver, false,
		workDir, maskedPreseed, carryIDHash)
	return base + "|disk_identity_sha256=" + id.identityHash()
}

// buildDebianDangerPlan 系统生成 canonical 结构化 plan：文案字段
// 全部来自实测身份与本次参数，客服只能原样推送此 plan（note 作
// 补充说明）；执行端重算 plan_id 比对，自由文案/改字段一律失效。
func buildDebianDangerPlan(id diskIdentity, binding, kernelSHA string) *DangerPlan {
	bindingSum := sha256.Sum256([]byte(binding))
	return &DangerPlan{
		Op:            "debian_install",
		Device:        id.identityKey(),
		Partition:     "整盘（全部现有分区）",
		ImageName:     "Debian bookworm netboot（kernel+initrd，staged 下载校验）",
		ImageSHA:      strings.ToLower(strings.TrimSpace(kernelSHA)),
		EraseScope:    fmt.Sprintf("整盘擦除 %s（%s，序列号 %s，容量 %s）：全部现有分区、Windows 与个人文件将被删除且无法恢复", id.LinuxDevice, id.Model, id.SerialNumber, formatDiskCapacity(id.SizeBytes)),
		Reversible:    false,
		DiskModel:     id.Model,
		DiskSerial:    id.SerialNumber,
		DiskSizeBytes: id.SizeBytes,
		BusType:       id.BusType,
		LinuxDevice:   id.LinuxDevice,
		BindingSHA256: hex.EncodeToString(bindingSum[:]),
		StageNote:     espBCDNote,
	}
}

// ---- preseed 机密生命周期 ----
// staged preseed 含系统密码与（carry-over 时）token/auth key 的
// base64：0700 目录 + 0600 文件、预览打码、过期自动清理、下载
// 失败/取消立即清理、staged 时生成清理脚本供完成后手动执行。

const preseedTTL = 2 * time.Hour

func preseedPathIn(workDir string) string {
	if workDir == "" {
		return ""
	}
	return filepath.Join(workDir, "preseed.cfg")
}

// preseedExpired 按文件 mtime 判断过期；文件不存在视为已过期/失效。
func preseedExpired(path string, now time.Time) (bool, time.Time) {
	if path == "" {
		return true, time.Time{}
	}
	st, err := os.Stat(path)
	if err != nil {
		return true, time.Time{}
	}
	expires := st.ModTime().Add(preseedTTL)
	return now.After(expires), expires
}

// scrubAndRemoveFile 尽力覆写后删除（SSD 上不保证物理擦除，
// 主要防误删后随手恢复；权限与过期清理才是主防线）。
func scrubAndRemoveFile(path string) error {
	if path == "" {
		return nil
	}
	if st, err := os.Lstat(path); err == nil && st.Mode().IsRegular() && st.Size() > 0 {
		if f, err := os.OpenFile(path, os.O_WRONLY, 0o600); err == nil {
			zeros := make([]byte, 8192)
			for written := int64(0); written < st.Size(); {
				n, werr := f.Write(zeros)
				if werr != nil || n == 0 {
					break
				}
				written += int64(n)
			}
			_ = f.Sync()
			_ = f.Close()
		}
	}
	err := os.Remove(path)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// cleanupStagedPreseed 清理接口：删除 workDir 内 preseed 及其临时
// 文件（不删 kernel/initrd）。reason 仅用于调用方记录，不落机密。
// 路径必须落在 workDir 内，防止误删其他文件。
func cleanupStagedPreseed(workDir, reason string) error {
	if workDir == "" {
		return nil
	}
	_ = reason
	var firstErr error
	for _, name := range []string{"preseed.cfg", "preseed.cfg.part"} {
		path := filepath.Join(workDir, name)
		if filepath.Dir(path) != filepath.Clean(workDir) {
			continue
		}
		if err := scrubAndRemoveFile(path); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	// 清理 writePreseedFile 的临时残留。
	if tmps, err := filepath.Glob(filepath.Join(workDir, ".preseed-*")); err == nil {
		for _, tmp := range tmps {
			_ = scrubAndRemoveFile(tmp)
		}
	}
	return firstErr
}

// cleanupExpiredPreseed 过期才清理，返回是否已清理。
func cleanupExpiredPreseed(workDir string, now time.Time) bool {
	path := preseedPathIn(workDir)
	if expired, _ := preseedExpired(path, now); expired {
		if _, err := os.Stat(path); err == nil {
			_ = cleanupStagedPreseed(workDir, "expired")
			return true
		}
	}
	return false
}

// debianInstallWorkDir 安装工作目录（exe 同目录 debian-install，
// 与 handleDebianInstall 的落盘位置一致）。
func debianInstallWorkDir() string {
	if exe, err := os.Executable(); err == nil {
		return filepath.Join(filepath.Dir(exe), "debian-install")
	}
	return "debian-install"
}

// sweepExpiredPreseed 后台扫一遍过期 preseed：默认工作目录与
// 状态记录的工作目录都查。安装进行中（checking/downloading/
// staging/installing）不扫，避免误删正在用的 preseed（其 mtime
// 本应新鲜，这里再加一道状态门）。staged 已过期时同步把状态
// 改判 staged_expired，不等有人查 status 才清理/改判。
func sweepExpiredPreseed(now time.Time) {
	st := getDebianState()
	switch st.State {
	case "checking", "downloading", "staging", "installing":
		return
	}
	dirs := map[string]bool{debianInstallWorkDir(): true}
	if st.WorkDir != "" {
		dirs[st.WorkDir] = true
	}
	for dir := range dirs {
		cleanupExpiredPreseed(dir, now)
	}
	if st.State == "staged" && st.WorkDir != "" {
		if expired, _ := preseedExpired(preseedPathIn(st.WorkDir), now); expired {
			_ = cleanupStagedPreseed(st.WorkDir, "expired-sweep")
			st.State = "staged_expired"
			st.Message = "staged preseed 已过期并已清理（含机密文件已删除，未写 ESP/BCD）；请重新 dry-run 与 danger 确认"
			st.PreseedPath = ""
			setDebianState(st)
		}
	}
}

var preseedSweepOnce sync.Once

// startPreseedCleanupLoop 后台定时清理过期 preseed：启动先扫
// 一次（重启后残留的过期机密文件不等查询即清），之后每 10
// 分钟扫一次。preseed TTL 2 小时，过期机密最多多留 10 分钟。
func startPreseedCleanupLoop() {
	preseedSweepOnce.Do(func() {
		go func() {
			sweepExpiredPreseed(time.Now())
			ticker := time.NewTicker(10 * time.Minute)
			defer ticker.Stop()
			for now := range ticker.C {
				sweepExpiredPreseed(now)
			}
		}()
	})
}

// writePreseedFile 原子写 preseed：0700 目录、临时文件 0600、
// rename 后再 Chmod 0600 兜底；目标是符号链接时先移除不跟随，
// 防止机密被写到链接指向的其他位置。
func writePreseedFile(workDir, content string) (string, error) {
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		return "", err
	}
	_ = os.Chmod(workDir, 0o700)
	path := preseedPathIn(workDir)
	if st, err := os.Lstat(path); err == nil && st.Mode()&os.ModeSymlink != 0 {
		if err := os.Remove(path); err != nil {
			return "", err
		}
	}
	tmp, err := os.CreateTemp(workDir, ".preseed-*")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return "", err
	}
	if _, err := tmp.WriteString(content); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return "", err
	}
	_ = os.Chmod(path, 0o600)
	return path, nil
}

// writePreseedCleanupScript 生成完成后手动清理脚本（PowerShell，
// Windows 目标机用；不含任何机密，只删同目录 preseed.cfg）。
func writePreseedCleanupScript(workDir string) (string, error) {
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		return "", err
	}
	script := "# Delete the staged preseed (contains secrets) after install completes or expires.\r\n" +
		"$p = Join-Path $PSScriptRoot 'preseed.cfg'\r\n" +
		"if (Test-Path $p) { Remove-Item -Force $p; Write-Host 'preseed.cfg deleted' } else { Write-Host 'preseed.cfg already gone' }\r\n"
	path := filepath.Join(workDir, "cleanup-preseed.ps1")
	if err := writeFileAtomic0600(path, []byte(script)); err != nil {
		return "", err
	}
	_ = os.Chmod(path, 0o700)
	return path, nil
}

func fileSHA256(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", n, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// validateStagedArtifacts staged 校验（可测试）：kernel/initrd 存在
// 非空且 SHA256 与确认参数一致、preseed 存在未过期且 partman/grub
// 目标盘与身份设备一致、非 Windows 下 preseed 权限 0600/目录 0700
// （Windows ACL 无法用 chmod 验证，靠状态目录与管理员账户，明确标注）。
// 校验通过也只代表 staged，ESP/BCD 仍未实现未真机验证。
func validateStagedArtifacts(workDir, kernelSHA, initrdSHA string, id diskIdentity, now time.Time) error {
	if err := ensureBootWriteBlocked(); err == nil {
		return errors.New("boot write unexpectedly enabled")
	}
	for _, f := range []struct{ name, sha string }{
		{"linux", kernelSHA}, {"initrd.gz", initrdSHA},
	} {
		sum, n, err := fileSHA256(filepath.Join(workDir, f.name))
		if err != nil {
			return fmt.Errorf("staged %s unreadable: %w", f.name, err)
		}
		if n == 0 || sum != strings.ToLower(strings.TrimSpace(f.sha)) {
			return fmt.Errorf("staged %s sha256 mismatch", f.name)
		}
	}
	preseedPath := preseedPathIn(workDir)
	b, err := os.ReadFile(preseedPath)
	if err != nil {
		return fmt.Errorf("staged preseed unreadable: %w", err)
	}
	content := string(b)
	for _, want := range []string{
		"d-i partman-auto/disk string " + id.LinuxDevice,
		"d-i grub-installer/bootdev string " + id.LinuxDevice,
		"WARNING: this preseed contains secrets",
		"d-i preseed/early_command string ",
		"serial=" + id.SerialNumber,
		"halting before partitioning (fail-closed)",
	} {
		if !strings.Contains(content, want) {
			return fmt.Errorf("staged preseed missing %q", want)
		}
	}
	if expired, _ := preseedExpired(preseedPath, now); expired {
		return errors.New("staged preseed already expired")
	}
	if runtime.GOOS != "windows" {
		if st, err := os.Stat(preseedPath); err != nil || st.Mode().Perm() != 0o600 {
			return errors.New("staged preseed permission must be 0600")
		}
		if st, err := os.Stat(workDir); err != nil || st.Mode().Perm() != 0o700 {
			return errors.New("staged work dir permission must be 0700")
		}
	}
	return nil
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
		// 结构化 danger plan 确认：客服原样推送服务端返回的
		// required_plan，客户确认后从 instruct status 取 ack_nonce，
		// 连同 instruct_id/plan_id 一起回传。自由文案 danger 不再接受。
		PlanID   string `json:"plan_id"`
		AckNonce string `json:"ack_nonce"`
		// 期望目标盘身份（可选，来自 /check 的 disks）：传入即必须
		// 与实测一致，型号/序列号/容量任一不匹配 fail-closed。
		ExpectedDiskModel     string `json:"expected_disk_model"`
		ExpectedDiskSerial    string `json:"expected_disk_serial"`
		ExpectedDiskSizeBytes int64  `json:"expected_disk_size_bytes"`
		// 明确拒绝任何引导写入请求：ESP/BCD 未实现未真机验证。
		EnableBootWrite bool `json:"enable_boot_write"`
		WriteESPBCD     bool `json:"write_esp_bcd"`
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
	if req.EnableBootWrite || req.WriteESPBCD {
		// 不伪装：引导写入未实现未真机验证，请求即明确阻断。
		writeJSON(w, map[string]any{"ok": false, "state": "blocked",
			"error": ensureBootWriteBlocked().Error(), "esp_bcd_status": espBCDStatus, "boot_write_enabled": false})
		return
	}
	if req.ExpectedDiskSizeBytes < 0 {
		http.Error(w, "bad request: expected_disk_size_bytes must be >= 0", http.StatusBadRequest)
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

	workDir := debianInstallWorkDir()
	// 新一次准备前先清理过期 staged preseed 机密文件。
	_ = cleanupExpiredPreseed(workDir, time.Now())
	setDebianState(debianInstallState{State: "checking", MirrorHost: req.MirrorHost, WorkDir: workDir, DryRun: req.DryRun, Message: "正在执行安装前置安全校验"})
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

	targetDisk, targetIdentity, diskErr := resolveTargetDiskWithIdentity(req.TargetDisk, pre.Disks, expectedDiskIdentity{
		Model: req.ExpectedDiskModel, Serial: req.ExpectedDiskSerial, SizeBytes: req.ExpectedDiskSizeBytes,
	})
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
		writeJSON(w, map[string]any{"ok": false, "state": "blocked", "error": diskErr, "disks": pre.Disks, "esp_bcd_status": espBCDStatus, "boot_write_enabled": false})
		return
	}

	// staged 复用防线：已有 staged 且目标身份/plan 与本次不同，旧
	// preseed 立即清理，绝不让旧确认/旧 preseed 被新请求复用；
	// 本次仍须走完新 plan 确认（上方已消费）+ 下载后身份复查。
	if prior := getDebianState(); prior.State == "staged" && prior.WorkDir != "" &&
		(prior.TargetIdentity == nil || prior.TargetIdentity.identityKey() != targetIdentity.identityKey()) {
		_ = cleanupStagedPreseed(prior.WorkDir, "superseded-by-new-identity")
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
	// 令牌按用户决定保留构建注入写死且优先于保存配置（与启动/
	// 重连行为一致）：carry-over 必须带实际生效机密，否则仅内置
	// 机密时 Debian firstboot 拿不到 auth key 无法回连。只在内存
	// 覆盖，不写回 tailscale.json。
	if buildAuthKey != "" {
		cfg.AuthKey = buildAuthKey
	}
	// 暂停状态必须携带：内存已暂停但配置文件 RemoteAssist 为空
	// （损坏 fail-closed 等）时，携带过去的配置也要显式暂停，
	// 不能让新系统开机默认开启远程、洗掉客户的暂停。
	if !remoteIsEnabled() {
		paused := false
		cfg.RemoteAssist = &paused
	}
	agentOpts := debianAgentOptions{
		URL:       req.AgentURL,
		SHA256:    req.AgentSHA256,
		CarryOver: carryOver,
		Hostname:  snapshotUI().Hostname,
		Token:     token,
		Config:    cfg,
	}
	if carryOver {
		// 身份/成员/聊天/配置码一并携带（清洗与校验见
		// collectCarryOverState）：损坏即 fail-closed 阻断，
		// 不静默丢成员、不带坏钥匙、不带明文成员令牌。
		_ = identityPrivateKey() // 确保身份已持久化再收集
		if !identityOK() {
			setDebianState(debianInstallState{State: "blocked", MirrorHost: req.MirrorHost, Checks: pre.Checks, Message: "身份密钥损坏（fail-closed），拒绝携带；请人工检查 identity.key 或关闭 carry_over_config"})
			writeJSON(w, map[string]any{"ok": false, "state": "blocked", "error": "identity.key 损坏或不可用，拒绝携带且不静默换钥；请人工检查状态目录 identity.key，或关闭 carry_over_config（新系统将生成新身份，APK 需重新认机）"})
			return
		}
		identityKey, chatJSON, setupCode, cerr := collectCarryOverState(cfgDir)
		if cerr != nil {
			setDebianState(debianInstallState{State: "blocked", MirrorHost: req.MirrorHost, Checks: pre.Checks, Message: cerr.Error()})
			writeJSON(w, map[string]any{"ok": false, "state": "blocked", "error": cerr.Error()})
			return
		}
		agentOpts.IdentityKey, agentOpts.ChatJSON, agentOpts.SetupCode = identityKey, chatJSON, setupCode
	}
	preseed := buildDebianPreseedWithIdentity(req.MirrorHost, username, password, targetDisk, targetIdentity, agentOpts)
	maskedPreseed := maskPreseedPreview(preseed, password, token, cfg.AuthKey)
	// danger 绑定全部落盘面：目标盘/镜像/kernel+initrd+agent 下载
	// URL 与内容哈希/carry_over/dry_run/工作目录/preseed 内容哈希。
	// 确认后换盘、换下载地址、改 carry_over、换落盘目录都必须
	// 重新确认。binding 含打码 preseed 哈希，同一参数重试稳定。
	// carry 身份面哈希：hostname/token/authkey/control_url 任一在
	// 确认后变化，binding 即变化（只进哈希，不进明文）。
	carryIDHash := ""
	if carryOver {
		// 携带面全部进哈希：身份/聊天/配置码/暂停状态任一在确认
		// 后变化 binding 即变化，须重新确认（只进哈希不进明文）。
		remoteAssist := "nil"
		if cfg.RemoteAssist != nil {
			remoteAssist = fmt.Sprintf("%v", *cfg.RemoteAssist)
		}
		h := sha256.New()
		for _, part := range []string{agentOpts.Hostname, token, cfg.AuthKey, cfg.ControlURL,
			remoteAssist, agentOpts.IdentityKey, agentOpts.ChatJSON, agentOpts.SetupCode} {
			h.Write([]byte(part))
			h.Write([]byte{0})
		}
		carryIDHash = hex.EncodeToString(h.Sum(nil))
	}
	binding := debianBindingWithIdentity(targetIdentity, req.MirrorHost,
		req.KernelURL, req.KernelSHA256, req.InitrdURL, req.InitrdSHA256,
		req.AgentURL, req.AgentSHA256, carryOver, workDir, maskedPreseed, carryIDHash)
	// 系统生成 canonical 结构化 plan：客户看到的型号/序列号/容量/
	// 擦除范围/阶段说明全部来自实测身份与本次参数。客服自由文案
	// danger（旧 binding 路径）不能替代，改 plan 任一字段 plan_id
	// 即变化、确认失效。
	plan := buildDebianDangerPlan(targetIdentity, binding, req.KernelSHA256)
	if err := plan.validate(); err != nil {
		setDebianState(debianInstallState{State: "blocked", MirrorHost: req.MirrorHost, Checks: pre.Checks, TargetDisk: targetDisk, TargetIdentity: &targetIdentity, Message: "结构化 danger plan 生成失败: " + err.Error()})
		writeJSON(w, map[string]any{"ok": false, "state": "blocked", "error": err.Error()})
		return
	}
	planID := plan.planID()
	planTitle, planBody, planConfirm := renderPlanText(plan, "")
	if !remoteIsEnabled() {
		setDebianState(debianInstallState{State: "cancelled", MirrorHost: req.MirrorHost, Message: "已由您暂停并取消 Debian 安装准备"})
		writeJSON(w, map[string]any{"ok": false, "state": "cancelled", "error": "remote control paused by customer"})
		return
	}
	// dry-run 只 peek 不消费：同一确认可随后用于正式 staged，
	// 不烧正式确认；正式才 consume（一次性，ack 后 5 分钟内）。
	confirmed := false
	if req.PlanID == "" || req.PlanID == planID {
		if req.DryRun {
			confirmed = peekPlanConfirmation(req.InstructID, planID, req.AckNonce, plan.Device)
		} else {
			confirmed = consumePlanConfirmationForInstruct(req.InstructID, planID, req.AckNonce, plan.Device)
		}
	}
	if !confirmed {
		setDebianState(debianInstallState{State: "blocked", MirrorHost: req.MirrorHost, Checks: pre.Checks, TargetDisk: targetDisk, TargetIdentity: &targetIdentity, PlanID: planID, DryRun: req.DryRun, Message: "等待客户在界面确认结构化危险操作 plan（未推送/未确认/已过期/参数已变化）"})
		writeJSON(w, map[string]any{
			"ok": false, "state": "blocked",
			"error":   "danger 结构化 plan 确认未匹配或已过期/已使用：请把 required_plan 原样以 {danger:true, plan:required_plan} 推送 /phone/instruct（note 只能作补充说明），客户确认后从 instruct status 取 ack_nonce，再带 instruct_id/plan_id/ack_nonce 重试；dry-run 与正式共用同一 plan，dry-run 不消费确认",
			"binding": binding, "plan_id": planID, "required_plan": plan,
			"plan_title": planTitle, "plan_body": planBody, "plan_confirm": planConfirm,
			"target_disk": targetDisk, "target_disk_identity": targetIdentity,
			"esp_bcd_status": espBCDStatus, "boot_write_enabled": false,
			"dry_run_consumes_confirmation": false,
		})
		return
	}

	if req.DryRun {
		// dry-run 不写 preseed 文件、不下载、不消费确认。
		setDebianState(debianInstallState{
			State:          "dry_run_ok",
			MirrorHost:     req.MirrorHost,
			WorkDir:        workDir,
			Message:        "Dry-run 校验通过，未修改磁盘或引导项，未消费 danger 确认；" + espBCDNote,
			Checks:         pre.Checks,
			TargetDisk:     targetDisk,
			TargetIdentity: &targetIdentity,
			PlanID:         planID,
			DryRun:         true,
			Username:       username,
		})
		writeJSON(w, map[string]any{
			"ok":                            true,
			"state":                         "dry_run_ok",
			"precheck":                      pre,
			"preseed_preview":               maskedPreseed,
			"binding":                       binding,
			"plan_id":                       planID,
			"required_plan":                 plan,
			"target_disk_identity":          targetIdentity,
			"esp_bcd_status":                espBCDStatus,
			"boot_write_enabled":            false,
			"dry_run_consumes_confirmation": false,
			"kernel_url":                    req.KernelURL,
			"initrd_url":                    req.InitrdURL,
			"agent_url":                     req.AgentURL,
			"carry_over":                    carryOver,
			"carry_over_config":             carryOver,
			// 只回显是否带了组网机密，不回显 auth key/token 明文。
			"carry_over_has_auth_key": carryOver && cfg.AuthKey != "",
			"username":                username,
			// dry-run 不回明文密码（本次生成的密码不会落盘、
			// 正式 staged 会重新生成）：只回掩码，正式 staged
			// 成功响应才回明文密码供客户保存。
			"password":      "********",
			"password_note": "dry-run 不回明文密码；正式 staged 成功后才回密码，请妥善保存",
			"target_disk":   targetDisk,
		})
		return
	}

	if !remoteIsEnabled() {
		setDebianState(debianInstallState{State: "cancelled", MirrorHost: req.MirrorHost, Message: "已由您暂停并取消 Debian 安装准备"})
		writeJSON(w, map[string]any{"ok": false, "state": "cancelled", "error": "remote control paused by customer"})
		return
	}
	// 工作目录含 preseed（机密+系统密码）：0700 目录 + 0600 文件，
	// 原子写、不跟随符号链接（writePreseedFile）。
	preseedPath, err := writePreseedFile(workDir, preseed)
	if err != nil {
		setDebianState(debianInstallState{State: "error", TargetDisk: targetDisk, TargetIdentity: &targetIdentity, PlanID: planID, Username: username, Message: err.Error()})
		writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	_, preseedExpiresAt := preseedExpired(preseedPath, time.Now())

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
		// 下载失败/取消立即清理 preseed 机密文件，不留 staged 残留。
		_ = cleanupStagedPreseed(workDir, "download-failed")
		debianMu.Lock()
		reason := debianCancelReason
		debianMu.Unlock()
		if reason == "paused" || !remoteIsEnabled() {
			setDebianState(debianInstallState{
				State:          "cancelled",
				MirrorHost:     req.MirrorHost,
				WorkDir:        workDir,
				TargetDisk:     targetDisk,
				TargetIdentity: &targetIdentity,
				PlanID:         planID,
				Username:       username,
				Message:        "已由您暂停并取消安装文件下载，preseed 机密文件已清理",
			})
			addOp("已暂停取消 Debian " + label + " 下载")
		} else {
			setDebianState(debianInstallState{
				State:          "error",
				MirrorHost:     req.MirrorHost,
				WorkDir:        workDir,
				TargetDisk:     targetDisk,
				TargetIdentity: &targetIdentity,
				PlanID:         planID,
				Username:       username,
				Message:        label + " 下载校验失败，preseed 机密文件已清理: " + dlErr.Error(),
			})
		}
		writeJSON(w, map[string]any{"ok": false, "error": dlErr.Error()})
	}

	setDebianState(debianInstallState{
		State:            "downloading",
		File:             "linux",
		MirrorHost:       req.MirrorHost,
		WorkDir:          workDir,
		PreseedPath:      preseedPath,
		Checks:           pre.Checks,
		TargetDisk:       targetDisk,
		TargetIdentity:   &targetIdentity,
		PlanID:           planID,
		PreseedExpiresAt: preseedExpiresAt.Format(time.RFC3339),
		Username:         username,
		Message:          "正在下载并校验 Debian 安装内核",
	})
	if err := downloadVerifiedFile(ctx, req.KernelURL, req.KernelSHA256, kernelPath, &debianProgressWriter{
		gen: gen, fileLabel: "linux", mirrorHost: req.MirrorHost, workDir: workDir,
		targetDisk: targetDisk, username: username, checks: pre.Checks, preseed: preseedPath,
		identity: &targetIdentity, planID: planID, expiresAt: preseedExpiresAt.Format(time.RFC3339),
	}); err != nil {
		handleDownloadErr("kernel", err)
		return
	}

	setDebianState(debianInstallState{
		State:            "downloading",
		File:             "initrd.gz",
		MirrorHost:       req.MirrorHost,
		WorkDir:          workDir,
		KernelPath:       kernelPath,
		PreseedPath:      preseedPath,
		Checks:           pre.Checks,
		TargetDisk:       targetDisk,
		TargetIdentity:   &targetIdentity,
		PlanID:           planID,
		PreseedExpiresAt: preseedExpiresAt.Format(time.RFC3339),
		Username:         username,
		Message:          "正在下载并校验 Debian initrd",
	})
	if err := downloadVerifiedFile(ctx, req.InitrdURL, req.InitrdSHA256, initrdPath, &debianProgressWriter{
		gen: gen, fileLabel: "initrd.gz", mirrorHost: req.MirrorHost, workDir: workDir,
		targetDisk: targetDisk, username: username, checks: pre.Checks, kernelPath: kernelPath, preseed: preseedPath,
		identity: &targetIdentity, planID: planID, expiresAt: preseedExpiresAt.Format(time.RFC3339),
	}); err != nil {
		handleDownloadErr("initrd", err)
		return
	}

	if !remoteIsEnabled() {
		_ = cleanupStagedPreseed(workDir, "paused-after-download")
		setDebianState(debianInstallState{State: "cancelled", MirrorHost: req.MirrorHost, WorkDir: workDir, TargetDisk: targetDisk, TargetIdentity: &targetIdentity, PlanID: planID, Username: username, Message: "已由您暂停，安装文件已下载但未进入 staged，preseed 机密文件已清理"})
		writeJSON(w, map[string]any{"ok": false, "state": "cancelled", "error": "remote control paused by customer"})
		return
	}
	// staged 前身份复查（TOCTOU）：下载耗时期间可能拔插/换盘，
	// 重新检测并按期望序列号解析，身份变了立即清理 preseed 拒绝
	// staged，绝不沿用下载前的确认结论。复查本身失败也 fail-closed。
	{
		fresh := evaluateDebianPrecheck(rctx)
		_, freshID, freshErr := resolveTargetDiskWithIdentity(targetDisk, fresh.Disks, expectedDiskIdentity{
			Model: targetIdentity.Model, Serial: targetIdentity.SerialNumber, SizeBytes: targetIdentity.SizeBytes,
		})
		if freshErr != "" || freshID.identityKey() != targetIdentity.identityKey() {
			_ = cleanupStagedPreseed(workDir, "identity-recheck-failed")
			msg := "staged 前目标盘身份复查失败（可能已换盘/拔插），preseed 机密文件已清理，拒绝 staged（fail-closed）: " + freshErr
			setDebianState(debianInstallState{State: "blocked", MirrorHost: req.MirrorHost, WorkDir: workDir, TargetDisk: targetDisk, TargetIdentity: &targetIdentity, PlanID: planID, Username: username, Message: msg})
			writeJSON(w, map[string]any{"ok": false, "state": "blocked", "error": msg, "esp_bcd_status": espBCDStatus, "boot_write_enabled": false})
			return
		}
	}
	// staged 校验：文件哈希/preseed 目标盘/权限/未过期全过才算 staged。
	if err := validateStagedArtifacts(workDir, req.KernelSHA256, req.InitrdSHA256, targetIdentity, time.Now()); err != nil {
		_ = cleanupStagedPreseed(workDir, "staged-validation-failed")
		setDebianState(debianInstallState{State: "error", MirrorHost: req.MirrorHost, WorkDir: workDir, TargetDisk: targetDisk, TargetIdentity: &targetIdentity, PlanID: planID, Username: username, Message: "staged 校验失败，preseed 机密文件已清理: " + err.Error()})
		writeJSON(w, map[string]any{"ok": false, "state": "error", "error": err.Error(), "esp_bcd_status": espBCDStatus, "boot_write_enabled": false})
		return
	}
	cleanupScript, _ := writePreseedCleanupScript(workDir)
	msg := "前置校验、结构化 danger 确认与内核/initrd SHA256 校验已完成，安装文件已暂存（staged）；" + espBCDNote
	stagedState := debianInstallState{
		State:            "staged",
		MirrorHost:       req.MirrorHost,
		WorkDir:          workDir,
		KernelPath:       kernelPath,
		InitrdPath:       initrdPath,
		PreseedPath:      preseedPath,
		Checks:           pre.Checks,
		TargetDisk:       targetDisk,
		TargetIdentity:   &targetIdentity,
		PlanID:           planID,
		BindingSHA256:    plan.BindingSHA256,
		PreseedExpiresAt: preseedExpiresAt.Format(time.RFC3339),
		PreseedCleanup:   fmt.Sprintf("preseed 含机密，%s 过期自动清理；完成后运行 %s 或调用 cleanupStagedPreseed", preseedExpiresAt.Format(time.RFC3339), cleanupScript),
		Username:         username,
		Percent:          100,
		Message:          msg,
	}
	setDebianState(stagedState)
	statePersisted := persistDebianState(getDebianState()) == nil
	addOp("已完成 Debian 安装文件校验（staged，ESP/BCD 未实现未真机验证）")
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
		"target_disk_identity":    targetIdentity,
		"plan_id":                 planID,
		"esp_bcd_status":          espBCDStatus,
		"boot_write_enabled":      false,
		"preseed_path":            preseedPath,
		"preseed_expires_at":      preseedExpiresAt.Format(time.RFC3339),
		"preseed_cleanup_script":  cleanupScript,
		"state_persisted":         statePersisted,
		"precheck":                pre,
	})
}
