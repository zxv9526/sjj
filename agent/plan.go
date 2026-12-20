package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// ---- danger 与操作绑定底座（两端共用设计）----
// 结构化 plan 是确认的唯一对象：客服提交 plan，服务端模板渲染
// 文案，客户本机确认后得到一次性 nonce；执行端只认 plan_id+nonce
// +设备，参数任何变化都生成新 plan，旧确认自动失效。
// 旧自由文本 danger 接口保留兼容但标记 deprecated。

type DangerPlan struct {
	Op         string `json:"op"`         // 操作类型，如 debian_install / phone_flash
	Device     string `json:"device"`     // 目标设备/磁盘标识（serial/磁盘身份）
	Partition  string `json:"partition"`  // 分区
	ImageName  string `json:"image_name"` // 镜像名
	ImageSHA   string `json:"image_sha256"`
	EraseScope string `json:"erase_scope"` // 擦除范围
	Reversible bool   `json:"reversible"`  // 是否可逆
	// 以下为结构化磁盘身份（Debian 整盘安装必填）：文案由服务端
	// 模板从这些字段生成，客服自由文案（note）只能作补充说明，
	// 不能替代或改写型号/序列号/容量/擦除范围。执行端会按实测
	// 身份重算 canonical plan 并比对 plan_id，客服填错/伪造即失效。
	DiskModel     string `json:"disk_model,omitempty"`
	DiskSerial    string `json:"disk_serial,omitempty"`
	DiskSizeBytes int64  `json:"disk_size_bytes,omitempty"`
	BusType       string `json:"bus_type,omitempty"`
	LinuxDevice   string `json:"linux_device,omitempty"`
	// BindingSHA256 绑定全部执行参数（下载 URL/内容哈希/carry_over/
	// 工作目录/preseed 打码哈希等）的哈希，只进哈希不进明文。
	BindingSHA256 string `json:"binding_sha256,omitempty"`
	// BootEntry 双系统切换绑定的实际引导项（Windows 侧 Debian 项
	// GUID / Debian 侧 Windows Boot Manager 编号如 0002）：客户
	// 确认的是这一个引导项，确认后引导项变化 plan_id 即变化、
	// 旧确认失效，执行端不得拿旧确认去切新出现的引导项。
	BootEntry string `json:"boot_entry,omitempty"`
	// StageNote 当前阶段的系统说明（如 ESP/BCD 未实现未真机验证、
	// 本次仅 staged），由系统生成并展示给客户。
	StageNote string `json:"stage_note,omitempty"`
}

var planSHARe = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)

var bootEntryRe = regexp.MustCompile(`^(\{[0-9a-fA-F-]{36}\}|[0-9a-fA-F]{4})$`)

func (p *DangerPlan) validate() error {
	if p == nil {
		return fmt.Errorf("plan required")
	}
	p.Op = strings.TrimSpace(p.Op)
	p.Device = strings.TrimSpace(p.Device)
	p.Partition = strings.TrimSpace(p.Partition)
	p.ImageName = strings.TrimSpace(p.ImageName)
	p.ImageSHA = strings.ToLower(strings.TrimSpace(p.ImageSHA))
	p.EraseScope = strings.TrimSpace(p.EraseScope)
	p.DiskModel = strings.Join(strings.Fields(p.DiskModel), " ")
	p.DiskSerial = strings.TrimSpace(p.DiskSerial)
	p.BusType = strings.TrimSpace(p.BusType)
	p.LinuxDevice = strings.TrimSpace(p.LinuxDevice)
	p.BindingSHA256 = strings.ToLower(strings.TrimSpace(p.BindingSHA256))
	p.BootEntry = strings.TrimSpace(p.BootEntry)
	p.StageNote = strings.TrimSpace(p.StageNote)
	if p.Op == "" || p.Device == "" {
		return fmt.Errorf("plan op/device required")
	}
	if p.ImageSHA != "" && !planSHARe.MatchString(p.ImageSHA) {
		return fmt.Errorf("plan image_sha256 must be 64 hex")
	}
	for _, s := range []string{p.Op, p.Device, p.Partition, p.ImageName, p.EraseScope, p.BootEntry,
		p.DiskModel, p.DiskSerial, p.BusType, p.LinuxDevice, p.StageNote} {
		if len([]rune(s)) > 300 || strings.ContainsAny(s, "\r\n") {
			return fmt.Errorf("plan field too long or newline")
		}
	}
	if p.DiskSizeBytes < 0 {
		return fmt.Errorf("plan disk_size_bytes must be >= 0")
	}
	if p.BindingSHA256 != "" && !planSHARe.MatchString(p.BindingSHA256) {
		return fmt.Errorf("plan binding_sha256 must be 64 hex")
	}
	if p.BootEntry != "" && !bootEntryRe.MatchString(p.BootEntry) {
		return fmt.Errorf("plan boot_entry must be a {GUID} or 4-hex EFI boot number")
	}
	if (p.Op == "windows_optimize" || p.Op == "windows_optimize_rollback") &&
		(p.BindingSHA256 == "" || p.EraseScope == "" || p.StageNote == "" || !p.Reversible) {
		// 精简优化/回滚 plan 必须绑定所选项+快照哈希、明说范围与
		// 还原点/回滚说明且可逆：无绑定的 plan（旧版/伪造）拒绝。
		return fmt.Errorf("windows_optimize plan requires binding_sha256/erase_scope/stage_note and reversible=true")
	}
	if p.Op == "system_switch" && (p.BootEntry == "" || p.BindingSHA256 == "") {
		// 切换 plan 必须绑定实测引导项与参数哈希：无引导项的
		// plan（旧版/伪造）一律拒绝推送与执行，fail-closed。
		return fmt.Errorf("system_switch plan requires boot_entry and binding_sha256")
	}
	if p.LinuxDevice != "" && !strings.HasPrefix(p.LinuxDevice, "/dev/") {
		return fmt.Errorf("plan linux_device must be a /dev path")
	}
	// Debian 整盘安装：身份字段缺一不可，缺失即拒绝推送/执行
	// （fail-closed），不允许只靠 /dev 名或自由文案确认。
	if p.Op == "debian_install" {
		if p.DiskModel == "" || p.DiskSerial == "" || p.DiskSizeBytes <= 0 ||
			p.BusType == "" || p.LinuxDevice == "" || p.EraseScope == "" ||
			p.BindingSHA256 == "" || p.StageNote == "" {
			return fmt.Errorf("debian_install plan requires disk_model/disk_serial/disk_size_bytes/bus_type/linux_device/erase_scope/binding_sha256/stage_note")
		}
		if p.Reversible {
			return fmt.Errorf("debian_install plan must be irreversible")
		}
	}
	return nil
}

// planID 规范化 JSON（字段顺序固定、已 trim/小写）的 SHA256。
func (p *DangerPlan) planID() string {
	b, _ := json.Marshal(p)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// renderPlanText 服务端模板渲染，关键字段只能来自 plan。
func renderPlanText(p *DangerPlan, note string) (title, body, confirm string) {
	rev := "不可逆，操作后无法恢复原状"
	if p.Reversible {
		rev = "可回滚（已备备份）"
	}
	title = "危险操作确认：" + p.Op
	var sb strings.Builder
	fmt.Fprintf(&sb, "客服请求执行以下操作，请逐项核对：\n操作：%s\n", p.Op)
	if p.DiskSerial != "" || p.DiskModel != "" {
		// 磁盘身份由系统模板逐项展示，不展示内部 identity key 原文。
		fmt.Fprintf(&sb, "目标磁盘型号：%s\n目标磁盘序列号：%s\n目标磁盘容量：%s（%d 字节）\n目标磁盘总线：%s\nLinux 设备名：%s\n",
			p.DiskModel, p.DiskSerial, formatDiskCapacity(p.DiskSizeBytes), p.DiskSizeBytes, p.BusType, p.LinuxDevice)
	} else {
		fmt.Fprintf(&sb, "目标设备：%s\n", p.Device)
	}
	if p.Partition != "" {
		fmt.Fprintf(&sb, "分区：%s\n", p.Partition)
	}
	if p.BootEntry != "" {
		fmt.Fprintf(&sb, "目标引导项：%s\n", p.BootEntry)
	}
	if p.ImageName != "" {
		fmt.Fprintf(&sb, "镜像：%s\n镜像 SHA256：%s\n", p.ImageName, p.ImageSHA)
	}
	if p.EraseScope != "" {
		fmt.Fprintf(&sb, "擦除范围：%s\n", p.EraseScope)
	}
	if p.StageNote != "" {
		fmt.Fprintf(&sb, "当前阶段说明：%s\n", p.StageNote)
	}
	fmt.Fprintf(&sb, "可逆性：%s\n计划编号：%s", rev, p.planID()[:16])
	// 客服补充说明压成一行，杜绝用换行伪造“目标磁盘：…”等系统字段行。
	note = strings.Join(strings.Fields(note), " ")
	if note != "" {
		if len([]rune(note)) > 500 {
			note = string([]rune(note)[:500])
		}
		fmt.Fprintf(&sb, "\n客服补充说明（不改变上述操作）：%s", note)
	}
	return title, sb.String(), "我已核对，确认执行"
}

const planAckTTL = 5 * time.Minute

var (
	instructPlan       *DangerPlan
	instructPlanID     string
	instructAckNonce   string
	instructDeprecated bool
)

func newAckNonce() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	return hex.EncodeToString(b)
}

// auditDanger 审计落盘：plan 哈希/确认时间/结果，不记令牌。
func auditDanger(event, planID, result string) {
	rec := map[string]any{
		"time": time.Now().Format(time.RFC3339), "event": event,
		"plan_id": planID, "result": result,
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return
	}
	execAuditMu.Lock()
	defer execAuditMu.Unlock()
	p := execAuditFileLocked()
	if p == "" {
		return
	}
	p = filepath.Join(filepath.Dir(p), "danger-audit.log")
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_ = os.Chmod(p, 0o600)
	_, _ = f.Write(append(line, '\n'))
}

// consumePlanConfirmation 执行端消费：plan_id+nonce+设备全匹配、
// 未过期（ack 后 5 分钟）、未消费才放行，一次性。
func consumePlanConfirmation(planID, nonce, device string) bool {
	instructMu.Lock()
	defer instructMu.Unlock()
	ok := planConfirmationValidLocked(0, planID, nonce, device, time.Now())
	if !ok {
		auditDangerLocked("consume", planID, "rejected")
		return false
	}
	instructConsumed = true
	auditDangerLocked("consume", planID, "ok")
	return true
}

// formatDiskCapacity 容量人读格式（十进制 GB/TB，与厂商标注一致），
// 精确字节数在文案中同时展示，避免只看约数认错盘。
func formatDiskCapacity(sizeBytes int64) string {
	if sizeBytes <= 0 {
		return "未知"
	}
	const gb = 1000 * 1000 * 1000
	if sizeBytes >= 1000*gb {
		return fmt.Sprintf("%.2f TB", float64(sizeBytes)/float64(1000*gb))
	}
	return fmt.Sprintf("%.1f GB", float64(sizeBytes)/float64(gb))
}

// planConfirmationValidLocked 调用方须持有 instructMu。
func planConfirmationValidLocked(wantInstructID int, planID, nonce, device string, now time.Time) bool {
	if wantInstructID > 0 && wantInstructID != instructIDCurrent() {
		return false
	}
	return instructPlan != nil && instructDanger && !instructRejected && !instructConsumed &&
		planID != "" && planID == instructPlanID &&
		nonce != "" && nonce == instructAckNonce &&
		device != "" && device == instructPlan.Device &&
		instructAcked && now.Before(instructAckedAt.Add(planAckTTL))
}

// peekPlanConfirmation 只校验不消费：dry-run 用它确认客户已对同一
// 结构化 plan 点过确认，但不烧掉正式执行的一次性确认；正式执行
// 仍须在 ack 后 planAckTTL 内用 consumePlanConfirmation 消费。
func peekPlanConfirmation(wantInstructID int, planID, nonce, device string) bool {
	instructMu.Lock()
	defer instructMu.Unlock()
	ok := planConfirmationValidLocked(wantInstructID, planID, nonce, device, time.Now())
	auditDangerLocked("peek", planID, map[bool]string{true: "ok", false: "rejected"}[ok])
	return ok
}

// consumePlanConfirmationForInstruct 与 consumePlanConfirmation 相同，
// 但额外绑定弹窗 instruct_id，防止拿旧弹窗的 nonce 配新弹窗执行。
func consumePlanConfirmationForInstruct(wantInstructID int, planID, nonce, device string) bool {
	instructMu.Lock()
	defer instructMu.Unlock()
	if wantInstructID <= 0 || !planConfirmationValidLocked(wantInstructID, planID, nonce, device, time.Now()) {
		auditDangerLocked("consume", planID, "rejected")
		return false
	}
	instructConsumed = true
	auditDangerLocked("consume", planID, "ok")
	return true
}

// auditDangerLocked 调用方持 instructMu 时用（内部再取审计锁）。
func auditDangerLocked(event, planID, result string) {
	auditDanger(event, planID, result)
}
