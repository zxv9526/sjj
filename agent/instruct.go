package main

import (
	"encoding/json"
	"net/http"
	"sync"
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
)

func handleInstruct(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Agent-Token") != token {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var req struct {
		Title   string `json:"title"`
		Body    string `json:"body"`
		Confirm string `json:"confirm"`
		Danger  bool   `json:"danger"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Body == "" {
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
	instructMu.Lock()
	instructID++
	instructTitle, instructBody, instructConfirm, instructDanger = req.Title, req.Body, req.Confirm, req.Danger
	instructAcked = false
	id := instructID
	instructMu.Unlock()
	writeJSON(w, map[string]any{"ok": true, "id": id})
}

func handleInstructStatus(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Agent-Token") != token {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	instructMu.Lock()
	defer instructMu.Unlock()
	writeJSON(w, map[string]any{"id": instructID, "acked": instructAcked})
}
