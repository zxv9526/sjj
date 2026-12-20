package main

import (
	"encoding/json"
	"net/http"
	"sync"
	"time"
)

// 弹窗指令：与 phone-root 刷机 exe 接口一致。
// Muse 远程推送，客户电脑界面弹出，客户点确认后 Muse 能查到。
var (
	instructMu      sync.Mutex
	instructID      int
	instructTitle   string
	instructBody    string
	instructConfirm string
	instructAcked   bool
	instructDanger  bool
	instructBinding string
	// instructRejected 客户在弹窗点“拒绝”：与 acked 互斥，客服查
	// /phone/instruct/status 能看到 rejected/state=rejected；
	// 被拒后 ack/consume 一律失败，必须重新推送新弹窗。
	instructRejected   bool
	instructRejectedAt time.Time
)

func handleInstruct(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !tokenOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var req struct {
		Title   string      `json:"title"`
		Body    string      `json:"body"`
		Confirm string      `json:"confirm"`
		Danger  bool        `json:"danger"`
		Binding string      `json:"binding"`
		Plan    *DangerPlan `json:"plan"`
		Note    string      `json:"note"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil || (req.Body == "" && req.Plan == nil) {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if req.Title == "" {
		req.Title = "请按下面操作"
	}
	if req.Confirm == "" {
		req.Confirm = "我已完成"
	}
	if !guardRemote(w, "推送弹窗："+req.Title) {
		return
	}
	if req.Plan != nil && !req.Danger {
		// 结构化 plan 只用于 danger 确认；非 danger 推送带 plan 会让
		// 客户以为已确认危险操作、执行端却不认，直接拒绝。
		http.Error(w, "bad request: plan requires danger=true", http.StatusBadRequest)
		return
	}
	deprecated := false
	if req.Danger && req.Plan != nil {
		// 系统模板文案完全覆盖客服传入的 title/body/confirm：
		// 自由文案只能经 note 作一行补充说明，不能替代结构化 plan。
		if err := req.Plan.validate(); err != nil {
			http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
			return
		}
		req.Title, req.Body, req.Confirm = renderPlanText(req.Plan, req.Note)
		req.Binding = req.Plan.planID()
	} else if req.Danger {
		// 旧自由文本 danger：兼容保留，标记 deprecated，新流程必须用 plan。
		deprecated = true
		if req.Binding == "" {
			http.Error(w, "bad request: danger requires binding", http.StatusBadRequest)
			return
		}
	}
	instructMu.Lock()
	instructID++
	instructTitle, instructBody, instructConfirm, instructDanger, instructBinding = req.Title, req.Body, req.Confirm, req.Danger, req.Binding
	instructPlan, instructDeprecated = req.Plan, deprecated
	instructPlanID, instructAckNonce = "", ""
	if req.Plan != nil {
		instructPlanID = req.Plan.planID()
	}
	instructAcked = false
	instructRejected = false
	instructRejectedAt = time.Time{}
	instructConsumed = false
	instructCreatedAt = time.Now()
	instructAckedAt = time.Time{}
	id := instructID
	instructMu.Unlock()
	writeJSON(w, map[string]any{"ok": true, "id": id, "plan_id": instructPlanID, "deprecated": deprecated})
}

func handleInstructStatus(w http.ResponseWriter, r *http.Request) {
	if !tokenOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	writeJSON(w, instructStatusFields())
}

// danger 确认一次一用且会过期：弹窗推送后 30 分钟内须确认，
// 确认后 5 分钟内须被消费（如 Debian 安装/系统切换），消费/过期
// 后必须重新推送确认。确认后窗口与 plan 消费 TTL（planAckTTL）
// 必须一致：status 显示 acked 的有效期与执行端能消费的窗口是
// 同一个 5 分钟，不再出现 status 还说 acked、执行却已过期的
// 10/5 分钟错位。
const (
	dangerAckWindow     = 30 * time.Minute
	dangerConfirmWindow = planAckTTL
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
	return instructAcked && !instructRejected && !instructConsumed && !instructExpiredLocked(now)
}

// rejectInstruct 本地 UI 点击拒绝时调用。已确认但尚未消费时拒绝
// 同样生效（撤销确认）；已消费的不能事后拒绝。重复拒绝幂等。
func rejectInstruct(id int) (string, bool) {
	instructMu.Lock()
	defer instructMu.Unlock()
	if id <= 0 || id != instructID || instructConsumed {
		return instructTitle, false
	}
	if !instructRejected {
		instructRejected = true
		instructRejectedAt = time.Now()
	}
	instructAcked = false
	instructAckedAt = time.Time{}
	return instructTitle, true
}

// ackInstruct 本地 UI 点击确认时调用；danger 过期/已消费则拒绝。
func ackInstruct(id int) (string, bool) {
	instructMu.Lock()
	defer instructMu.Unlock()
	if id <= 0 || id != instructID || instructRejected || instructExpiredLocked(time.Now()) {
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
func consumeDangerConfirmation(id int, binding string) bool {
	instructMu.Lock()
	defer instructMu.Unlock()
	now := time.Now()
	if id <= 0 || id != instructID || !instructDanger || instructRejected || binding == "" || binding != instructBinding || !instructAckedLocked(now) {
		return false
	}
	instructConsumed = true
	return true
}

func instructStatusFields() map[string]any {
	instructMu.Lock()
	defer instructMu.Unlock()
	now := time.Now()
	state := "pending"
	switch {
	case instructID == 0:
		state = "none"
	case instructRejected:
		state = "rejected"
	case instructConsumed:
		state = "consumed"
	case instructExpiredLocked(now):
		state = "expired"
	case instructAckedLocked(now):
		state = "acked"
	}
	rejectedAt := ""
	if instructRejected && !instructRejectedAt.IsZero() {
		rejectedAt = instructRejectedAt.Format(time.RFC3339)
	}
	return map[string]any{
		"id": instructID, "acked": instructAckedLocked(now),
		"title": instructTitle, "body": instructBody, "confirm": instructConfirm,
		"plan":   instructPlan,
		"danger": instructDanger, "consumed": instructConsumed,
		"expired": instructExpiredLocked(now), "binding": instructBinding,
		"rejected": instructRejected, "rejected_at": rejectedAt,
		"state": state, "plan_id": instructPlanID,
		"ack_nonce": instructAckNonce, "deprecated": instructDeprecated,
	}
}

// revokeDangerOnPause 客户暂停远程即撤销全部未消费的 danger，
// 含尚未确认（pending）的弹窗：暂停后客户界面上残留的确认按钮
// 点下去也不能再产生有效确认，恢复后客服必须重新推送、客户
// 重新确认，不能拿暂停前推送/确认的弹窗办事。
func revokeDangerOnPause() {
	instructMu.Lock()
	defer instructMu.Unlock()
	if instructDanger && !instructConsumed && !instructRejected {
		wasAcked := instructAcked
		instructAcked = false
		instructAckNonce = ""
		instructAckedAt = time.Time{}
		instructRejected = true
		instructRejectedAt = time.Now()
		auditDanger("pause_revoke", instructPlanID,
			map[bool]string{true: "acked", false: "pending"}[wasAcked])
	}
}

// instructIDCurrent 调用方须持有 instructMu（plan.go 校验用）。
func instructIDCurrent() int { return instructID }

// peekDangerConfirmation 只校验不消费（旧 binding 路径的 dry-run 用；
// Debian 正式路径已改走结构化 plan，见 install_debian.go）。
func peekDangerConfirmation(id int, binding string) bool {
	instructMu.Lock()
	defer instructMu.Unlock()
	return id > 0 && id == instructID && instructDanger && !instructRejected &&
		binding != "" && binding == instructBinding && instructAckedLocked(time.Now())
}
