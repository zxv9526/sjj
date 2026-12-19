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
	if p.Op == "" || p.Device == "" {
		return fmt.Errorf("plan op/device required")
	}
	if p.ImageSHA != "" && !planSHARe.MatchString(p.ImageSHA) {
		return fmt.Errorf("plan image_sha256 must be 64 hex")
	}
	for _, s := range []string{p.Op, p.Device, p.Partition, p.ImageName, p.EraseScope} {
		if len([]rune(s)) > 200 || strings.ContainsAny(s, "\r\n") {
			return fmt.Errorf("plan field too long or newline")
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
	fmt.Fprintf(&sb, "客服请求执行以下操作，请逐项核对：\n操作：%s\n目标设备：%s\n", p.Op, p.Device)
	if p.Partition != "" {
		fmt.Fprintf(&sb, "分区：%s\n", p.Partition)
	}
	if p.ImageName != "" {
		fmt.Fprintf(&sb, "镜像：%s\n镜像 SHA256：%s\n", p.ImageName, p.ImageSHA)
	}
	if p.EraseScope != "" {
		fmt.Fprintf(&sb, "擦除范围：%s\n", p.EraseScope)
	}
	fmt.Fprintf(&sb, "可逆性：%s\n计划编号：%s", rev, p.planID()[:16])
	if note = strings.TrimSpace(note); note != "" {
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
	now := time.Now()
	ok := instructPlan != nil && instructDanger && !instructRejectedLocked() && !instructConsumed &&
		planID != "" && planID == instructPlanID &&
		nonce != "" && nonce == instructAckNonce &&
		device != "" && device == instructPlan.Device &&
		instructAcked && now.Before(instructAckedAt.Add(planAckTTL))
	if !ok {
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
