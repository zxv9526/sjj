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
	"sync"
	"time"
)

// ---- danger 与操作绑定底座（两端共用设计）----
// 结构化 plan 是确认的唯一对象：客服提交 plan，服务端模板渲染
// 文案，客户本机确认后得到一次性 nonce；执行端只认 plan_id+nonce
// +设备，参数任何变化都生成新 plan，旧确认自动失效。
// 旧自由文本 danger 接口保留兼容但标记 deprecated。

// DangerPlanStep 单步刷入绑定：解析后的目标分区、待刷镜像名+哈希、
// 对应原厂备份分区+哈希。任一变化都改变 plan_id，旧确认自动失效。
type DangerPlanStep struct {
	Partition       string `json:"partition"` // 解析后分区，如 boot_a
	ImageName       string `json:"image_name"`
	ImageSHA        string `json:"image_sha256"`
	BackupPartition string `json:"backup_partition"`
	BackupSHA       string `json:"backup_sha256"`
}

// DangerPlan 是服务端单一计划对象：flash dry-run 生成并保存它，
// danger 弹窗只能引用已保存的 plan_id（见 flash_plan.go /
// handleInstruct），客服不能另拼一份参数绕过 dry-run 前置校验。
type DangerPlan struct {
	Op         string `json:"op"`         // 操作类型，如 phone_flash
	Device     string `json:"device"`     // 目标设备标识（phone_flash 时=serial）
	Partition  string `json:"partition"`  // 分区（多步时逗号连接解析后分区）
	ImageName  string `json:"image_name"` // 单步时镜像名
	ImageSHA   string `json:"image_sha256"`
	EraseScope string `json:"erase_scope"` // 擦除范围
	Reversible bool   `json:"reversible"`  // 是否可逆
	// 以下为 phone_flash 结构化绑定（serial/机型/版本/槽位/解锁/
	// 备份目录/必需备份清单/每步镜像与备份哈希），全部进 plan_id。
	Serial             string           `json:"serial,omitempty"`
	Codename           string           `json:"codename,omitempty"`
	Model              string           `json:"model,omitempty"`
	Fingerprint        string           `json:"fingerprint,omitempty"`
	Version            string           `json:"version,omitempty"`
	Slot               string           `json:"slot,omitempty"`
	UnlockState        string           `json:"unlock_state,omitempty"`
	BackupDir          string           `json:"backup_dir,omitempty"`
	BackupCopyDir      string           `json:"backup_copy_dir,omitempty"`
	RequiredPartitions []string         `json:"required_partitions,omitempty"`
	Steps              []DangerPlanStep `json:"steps,omitempty"`
}

var planSHARe = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)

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
	p.Serial = strings.TrimSpace(p.Serial)
	p.Codename = strings.TrimSpace(p.Codename)
	p.Model = strings.TrimSpace(p.Model)
	p.Fingerprint = strings.TrimSpace(p.Fingerprint)
	p.Version = strings.TrimSpace(p.Version)
	p.Slot = strings.TrimSpace(p.Slot)
	p.UnlockState = strings.TrimSpace(p.UnlockState)
	p.BackupDir = strings.TrimSpace(p.BackupDir)
	p.BackupCopyDir = strings.TrimSpace(p.BackupCopyDir)
	if p.Op == "" || p.Device == "" {
		return fmt.Errorf("plan op/device required")
	}
	if p.ImageSHA != "" && !planSHARe.MatchString(p.ImageSHA) {
		return fmt.Errorf("plan image_sha256 must be 64 hex")
	}
	for _, s := range []string{p.Op, p.Device, p.Partition, p.ImageName, p.EraseScope,
		p.Serial, p.Codename, p.Model, p.Fingerprint, p.Version, p.Slot,
		p.UnlockState, p.BackupDir, p.BackupCopyDir} {
		if len([]rune(s)) > 500 || strings.ContainsAny(s, "\r\n") {
			return fmt.Errorf("plan field too long or newline")
		}
	}
	for _, part := range p.RequiredPartitions {
		if !knownBackupPartitions[part] {
			return fmt.Errorf("plan required_partitions unknown partition %q", part)
		}
	}
	seenStep := map[string]bool{}
	for i := range p.Steps {
		st := &p.Steps[i]
		st.Partition = strings.TrimSpace(st.Partition)
		st.ImageName = strings.TrimSpace(st.ImageName)
		st.ImageSHA = strings.ToLower(strings.TrimSpace(st.ImageSHA))
		st.BackupPartition = strings.TrimSpace(st.BackupPartition)
		st.BackupSHA = strings.ToLower(strings.TrimSpace(st.BackupSHA))
		base := partitionBase(st.Partition)
		if !knownBackupPartitions[base] ||
			(st.Partition != base && st.Partition != base+"_a" && st.Partition != base+"_b") {
			return fmt.Errorf("plan step unknown partition %q", st.Partition)
		}
		if seenStep[st.Partition] {
			return fmt.Errorf("plan step duplicate partition %q", st.Partition)
		}
		seenStep[st.Partition] = true
		if st.ImageName == "" || st.ImageName != filepath.Base(st.ImageName) ||
			strings.ContainsAny(st.ImageName, "\r\n") || len([]rune(st.ImageName)) > 200 {
			return fmt.Errorf("plan step image_name must be a basename")
		}
		if !planSHARe.MatchString(st.ImageSHA) {
			return fmt.Errorf("plan step image_sha256 must be 64 hex")
		}
		bbase := partitionBase(st.BackupPartition)
		if !knownBackupPartitions[bbase] ||
			(st.BackupPartition != bbase && st.BackupPartition != bbase+"_a" && st.BackupPartition != bbase+"_b") ||
			!planSHARe.MatchString(st.BackupSHA) {
			return fmt.Errorf("plan step backup partition/hash invalid")
		}
	}
	if p.Serial != "" && p.Op == "phone_flash" && p.Serial != p.Device {
		return fmt.Errorf("plan serial must equal device for phone_flash")
	}
	return nil
}

// validateFlashPlan 已保存/待保存的 phone_flash 计划完整性：
// serial/机型/版本/槽位/解锁/备份/每步镜像哈希缺一不可（fail closed）。
func (p *DangerPlan) validateFlashPlan() error {
	if err := p.validate(); err != nil {
		return err
	}
	if p.Op != "phone_flash" || p.Serial == "" || p.Codename == "" ||
		p.Model == "" || p.Fingerprint == "" || p.Slot == "" ||
		p.BackupDir == "" || len(p.Steps) == 0 || len(p.RequiredPartitions) == 0 {
		return fmt.Errorf("phone_flash plan requires serial/codename/model/fingerprint/slot/backup_dir/required_partitions/steps")
	}
	if p.UnlockState != "unlocked" {
		return fmt.Errorf("phone_flash plan requires unlocked bootloader, got %q", p.UnlockState)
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
	fmt.Fprintf(&sb, "客服请求执行以下操作，请逐项核对：\n操作：%s\n目标设备：%s\n", p.Op, p.Device)
	if p.Partition != "" {
		fmt.Fprintf(&sb, "分区：%s\n", p.Partition)
	}
	if p.ImageName != "" {
		fmt.Fprintf(&sb, "镜像：%s\n镜像 SHA256：%s\n", p.ImageName, p.ImageSHA)
	}
	if p.Serial != "" {
		fmt.Fprintf(&sb, "手机序列号：%s\n机型：%s（%s）\n固件指纹：%s\n当前槽位：%s\nBootloader：%s\n原厂备份目录：%s\n",
			p.Serial, p.Model, p.Codename, p.Fingerprint, p.Slot, p.UnlockState, p.BackupDir)
	}
	for i, st := range p.Steps {
		fmt.Fprintf(&sb, "第 %d 步：刷入 %s ← %s（SHA256 %s）；原厂备份 %s（SHA256 %s）\n",
			i+1, st.Partition, st.ImageName, st.ImageSHA, st.BackupPartition, st.BackupSHA)
	}
	if p.EraseScope != "" {
		fmt.Fprintf(&sb, "擦除范围：%s\n", p.EraseScope)
	}
	fmt.Fprintf(&sb, "可逆性：%s\n计划编号：%s", rev, p.planID()[:16])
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

// ---- 已保存的 flash 计划（单一服务端计划对象）----
// dry-run 生成计划后保存在服务端（单份，新计划顶替旧计划），
// plan_id+过期时刻一并保存；danger 弹窗只能引用这份 plan_id，
// 客户确认后 ack 生成一次性 nonce。生成/重生成 dry-run、peek
// 校验都不消费确认；只有将来真刷执行端 consume 才一次性消费
// （真刷未开放，executable=false，无执行端调用 consume）。
var (
	storedPlanMu       sync.Mutex
	storedFlashPlan    *DangerPlan
	storedFlashPlanID  string
	storedFlashPlanExp time.Time
)

func storeFlashPlan(p *DangerPlan, ttl time.Duration) (string, time.Time, error) {
	if err := p.validateFlashPlan(); err != nil {
		return "", time.Time{}, err
	}
	cp := *p
	cp.Steps = append([]DangerPlanStep{}, p.Steps...)
	cp.RequiredPartitions = append([]string{}, p.RequiredPartitions...)
	id := cp.planID()
	exp := time.Now().Add(ttl)
	storedPlanMu.Lock()
	storedFlashPlan, storedFlashPlanID, storedFlashPlanExp = &cp, id, exp
	storedPlanMu.Unlock()
	auditDanger("store_flash_plan", id, "ok")
	return id, exp, nil
}

// getStoredFlashPlan 按 plan_id 取已保存计划（副本）；不存在、
// 已被新计划顶替或已过期都返回 ok=false（fail closed）。
func getStoredFlashPlan(planID string) (*DangerPlan, time.Time, bool) {
	storedPlanMu.Lock()
	defer storedPlanMu.Unlock()
	if storedFlashPlan == nil || planID == "" || planID != storedFlashPlanID ||
		!time.Now().Before(storedFlashPlanExp) {
		return nil, time.Time{}, false
	}
	cp := *storedFlashPlan
	cp.Steps = append([]DangerPlanStep{}, storedFlashPlan.Steps...)
	cp.RequiredPartitions = append([]string{}, storedFlashPlan.RequiredPartitions...)
	return &cp, storedFlashPlanExp, true
}

func clearStoredFlashPlan() {
	storedPlanMu.Lock()
	storedFlashPlan, storedFlashPlanID, storedFlashPlanExp = nil, "", time.Time{}
	storedPlanMu.Unlock()
}

// planConfirmationValidLocked 调用方须持有 instructMu。
// phone_flash 额外要求计划仍是服务端保存的那份且未过期：
// dry-run 重新生成不同计划或计划过期，旧确认自动失效。
func planConfirmationValidLocked(planID, nonce, device string, now time.Time) bool {
	if instructPlan == nil || !instructDanger || instructRejectedLocked() ||
		instructConsumed || planID == "" || planID != instructPlanID ||
		nonce == "" || nonce != instructAckNonce ||
		device == "" || device != instructPlan.Device ||
		!instructAcked || !now.Before(instructAckedAt.Add(planAckTTL)) {
		return false
	}
	if instructPlan.Op == "phone_flash" {
		if _, _, ok := getStoredFlashPlan(planID); !ok {
			return false
		}
	}
	return true
}

// peekPlanConfirmation 只校验不消费：dry-run/状态核对用它确认
// 客户已对同一已保存计划点过确认，不烧掉一次性确认。
func peekPlanConfirmation(planID, nonce, device string) bool {
	instructMu.Lock()
	defer instructMu.Unlock()
	ok := planConfirmationValidLocked(planID, nonce, device, time.Now())
	auditDangerLocked("peek", planID, map[bool]string{true: "ok", false: "rejected"}[ok])
	return ok
}

// consumePlanConfirmation 执行端消费：plan_id+nonce+设备全匹配、
// 未过期（ack 后 5 分钟且已保存计划未过期）、未消费才放行，一次性。
func consumePlanConfirmation(planID, nonce, device string) bool {
	instructMu.Lock()
	defer instructMu.Unlock()
	if !planConfirmationValidLocked(planID, nonce, device, time.Now()) {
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
