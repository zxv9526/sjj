package main

// 聊天/文件接口的调用者区分与暂停拦截（第二轮修复）。
//
// 两种令牌语义不同，必须分开：
//   - 成员令牌（X-Family-Token）：家庭成员本人，绑定成员身份；
//     客户暂停远程控制后不受影响，家人照常聊天/用文件。
//   - 配对令牌（X-Agent-Token）：客服/机主整机控制凭证；
//     暂停远程控制后，聊天与文件的读写一律拒绝（403），
//     与 /exec 等远程接口的暂停语义一致，不能绕过暂停偷看聊天/文件。
//
// 请求同时带两种令牌时以成员令牌为准（绑定身份、且暂停时仍可用），
// 避免家人设备误带配对令牌被误拦，也避免配对令牌借成员身份冒充。

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"sync"
	"time"
)

// chatCaller 是一次聊天/文件请求的已鉴权身份。
type chatCaller struct {
	Name     string // 成员名；配对令牌为空（发送名由请求决定，沿用旧协议）
	MemberID string // 成员稳定 ID（文件所有权判定用）；配对令牌为空
	Pairing  bool   // true=配对令牌（客服/机主），false=家庭成员
}

// ownerKey 是文件所有权记录里的身份键：成员用稳定 ID（改名/同名重加不串号），
// 配对令牌统一记为 pairing。
func (c chatCaller) ownerKey() string {
	if c.Pairing {
		return "pairing"
	}
	if c.MemberID != "" {
		return "member:" + c.MemberID
	}
	return "member-name:" + c.Name // 旧数据无 ID 时的兜底（迁移后不应出现）
}

func (c chatCaller) ownerName() string {
	if c.Pairing {
		return "机主/客服"
	}
	return c.Name
}

// memberTokenHash 成员令牌只存哈希：chat.json 泄露（备份、Samba 误共享等）
// 不再等于令牌泄露。令牌本身 128 位随机，SHA-256 足够，无需慢哈希。
func memberTokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// authenticateChat 解析调用者身份，不做暂停拦截（暂停由 requireChatCaller 处理）。
// 成员令牌优先于配对令牌。
func authenticateChat(r *http.Request) (chatCaller, bool) {
	if t := r.Header.Get("X-Family-Token"); t != "" {
		hash := memberTokenHash(t)
		chatMu.Lock()
		defer chatMu.Unlock()
		for _, m := range loadChatLocked().Members {
			// 新格式比哈希；旧明文格式在 loadChatLocked 迁移后不应残留，
			// 这里仍兼容比对一次，防迁移落盘失败时成员被锁在门外。
			if (m.TokenHash != "" && constantTimeEqual(hash, m.TokenHash)) ||
				(m.Token != "" && constantTimeEqual(t, m.Token)) {
				return chatCaller{Name: m.Name, MemberID: m.ID}, true
			}
		}
		// 成员令牌无效时：没带配对令牌直接拒绝；带了则按配对令牌身份
		// 继续判定（暂停拦截照常生效），兼容旧客户端双带令牌的用法。
		if r.Header.Get("X-Agent-Token") == "" {
			return chatCaller{}, false
		}
	}
	if tokenOK(r) {
		return chatCaller{Pairing: true}, true
	}
	return chatCaller{}, false
}

var (
	pausedChatLogMu   sync.Mutex
	pausedChatLogLast time.Time
)

// logPausedChatAttempt 暂停期间配对令牌尝试读写聊天/文件时在客户界面留痕，
// 限频每分钟一条，防刷爆操作摘要。
func logPausedChatAttempt() {
	pausedChatLogMu.Lock()
	defer pausedChatLogMu.Unlock()
	if time.Since(pausedChatLogLast) < time.Minute {
		return
	}
	pausedChatLogLast = time.Now()
	addOp("客服尝试访问聊天/文件，已被您暂停")
}

// requireChatCaller 聊天/文件接口统一入口：未授权 401；
// 暂停远程控制时配对令牌 403（成员令牌放行）。返回 false 时已写响应。
func requireChatCaller(w http.ResponseWriter, r *http.Request) (chatCaller, bool) {
	caller, ok := authenticateChat(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return chatCaller{}, false
	}
	if caller.Pairing && !remoteIsEnabled() {
		logPausedChatAttempt()
		http.Error(w, "remote control paused by customer", http.StatusForbidden)
		return chatCaller{}, false
	}
	return caller, true
}

// requirePairingCaller 仅配对令牌可用的聊天管理操作（邀请/撤销成员），
// 暂停时同样拒绝：暂停意味着客服不能再动这台机器的家庭数据。
func requirePairingCaller(w http.ResponseWriter, r *http.Request) bool {
	if !tokenOK(r) {
		http.Error(w, "unauthorized: pairing token required", http.StatusUnauthorized)
		return false
	}
	if !remoteIsEnabled() {
		logPausedChatAttempt()
		http.Error(w, "remote control paused by customer", http.StatusForbidden)
		return false
	}
	return true
}

// validChatName 成员名/发送名校验：限长且拒绝控制字符
// （防日志注入与界面显示错乱）。协议不变，仅收紧非法输入。
func validChatName(name string) bool {
	name = strings.TrimSpace(name)
	if name == "" || len([]rune(name)) > maxChatNameRunes {
		return false
	}
	for _, c := range name {
		if c < 0x20 || c == 0x7f {
			return false
		}
	}
	return true
}
