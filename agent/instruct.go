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
)

func handleInstruct(w http.ResponseWriter, r *http.Request) {
	if !tokenOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var req struct {
		Title   string `json:"title"`
		Body    string `json:"body"`
		Confirm string `json:"confirm"`
		Danger  bool   `json:"danger"`
		Binding string `json:"binding"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil || req.Body == "" {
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
	if req.Danger && req.Binding == "" {
		http.Error(w, "bad request: danger requires binding", http.StatusBadRequest)
		return
	}
	instructMu.Lock()
	instructID++
	instructTitle, instructBody, instructConfirm, instructDanger, instructBinding = req.Title, req.Body, req.Confirm, req.Danger, req.Binding
	instructAcked = false
	instructConsumed = false
	instructCreatedAt = time.Now()
	instructAckedAt = time.Time{}
	id := instructID
	instructMu.Unlock()
	writeJSON(w, map[string]any{"ok": true, "id": id})
}

func handleInstructStatus(w http.ResponseWriter, r *http.Request) {
	if !tokenOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	writeJSON(w, instructStatusFields())
}

// danger 确认一次一用且会过期：弹窗推送后 30 分钟内须确认，
// 确认后 10 分钟内须被消费（如 Debian 安装），消费/过期后必须重新推送确认。
const (
	dangerAckWindow     = 30 * time.Minute
	dangerConfirmWindow = 10 * time.Minute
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

// ackInstruct 本地 UI 点击确认时调用；danger 过期/已消费则拒绝。
func ackInstruct(id int) (string, bool) {
	instructMu.Lock()
	defer instructMu.Unlock()
	if id <= 0 || id != instructID || instructExpiredLocked(time.Now()) {
		return instructTitle, false
	}
	if !instructAcked {
		instructAcked = true
		instructAckedAt = time.Now()
	}
	return instructTitle, true
}

// consumeDangerConfirmation 原子校验并消费一次 danger 确认，成功后不可复用。
func consumeDangerConfirmation(id int, binding string) bool {
	instructMu.Lock()
	defer instructMu.Unlock()
	now := time.Now()
	if id <= 0 || id != instructID || !instructDanger || binding == "" || binding != instructBinding || !instructAckedLocked(now) {
		return false
	}
	instructConsumed = true
	return true
}

func instructStatusFields() map[string]any {
	instructMu.Lock()
	defer instructMu.Unlock()
	now := time.Now()
	return map[string]any{
		"id": instructID, "acked": instructAckedLocked(now),
		"danger": instructDanger, "consumed": instructConsumed,
		"expired": instructExpiredLocked(now), "binding": instructBinding,
	}
}
