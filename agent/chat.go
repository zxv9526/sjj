package main

// 家庭聊天服务端：agent 自带，不用另装。
// 接口（tailnet :8765 与局域网/本机 :8766，均为令牌鉴权）：
//   POST /api/members   加入家庭（需 X-Agent-Token 配对令牌），返回成员令牌
//   GET  /api/members   成员列表（成员令牌或配对令牌）
//   POST /api/messages  发消息（成员令牌 X-Family-Token 或配对令牌）
//   GET  /api/messages?since=<id>  拉取 since 之后的消息
// 数据存状态目录 chat.json；限长限量防滥用。

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	maxChatTextRunes = 2000
	maxChatMessages  = 5000
	maxChatMembers   = 50
	maxChatNameRunes = 32
)

type chatMessage struct {
	ID     int64  `json:"id"`
	From   string `json:"from"`
	Text   string `json:"text"`
	Time   string `json:"time"` // RFC3339
	UnixMs int64  `json:"unix_ms"`
}

type chatMember struct {
	Name   string `json:"name"`
	Token  string `json:"token,omitempty"`
	Joined string `json:"joined"`
}

type chatStore struct {
	NextID   int64         `json:"next_id"`
	Messages []chatMessage `json:"messages"`
	Members  []chatMember  `json:"members"`
}

var (
	chatMu       sync.Mutex
	chatStateDir string
	chatCache    *chatStore
)

func initChat(stateDir string) { chatStateDir = stateDir }

func chatPath() string { return filepath.Join(chatStateDir, "chat.json") }

func loadChatLocked() *chatStore {
	if chatCache != nil {
		return chatCache
	}
	st := &chatStore{NextID: 1}
	if b, err := os.ReadFile(chatPath()); err == nil {
		_ = json.Unmarshal(b, st)
		if st.NextID <= 0 {
			st.NextID = int64(len(st.Messages)) + 1
		}
	}
	chatCache = st
	return st
}

func saveChatLocked(st *chatStore) {
	if len(st.Messages) > maxChatMessages {
		st.Messages = st.Messages[len(st.Messages)-maxChatMessages:]
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return
	}
	tmp := chatPath() + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, chatPath())
	}
}

func randToken() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// chatAuth 返回发送者名字；ok=false 表示未授权。
// 配对令牌可冒充任意 from（客服/机主），成员令牌绑定成员名。
func chatAuth(r *http.Request) (string, bool) {
	if t := r.Header.Get("X-Agent-Token"); t != "" && subtle.ConstantTimeCompare([]byte(t), []byte(token)) == 1 {
		return "", true // 机主，from 由请求体决定
	}
	if t := r.Header.Get("X-Family-Token"); t != "" {
		chatMu.Lock()
		defer chatMu.Unlock()
		for _, m := range loadChatLocked().Members {
			if subtle.ConstantTimeCompare([]byte(t), []byte(m.Token)) == 1 {
				return m.Name, true
			}
		}
	}
	return "", false
}

func handleChatMembers(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if _, ok := chatAuth(r); !ok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		chatMu.Lock()
		st := loadChatLocked()
		out := make([]chatMember, 0, len(st.Members))
		for _, m := range st.Members {
			out = append(out, chatMember{Name: m.Name, Joined: m.Joined})
		}
		chatMu.Unlock()
		writeJSON(w, map[string]any{"ok": true, "members": out})
	case http.MethodPost:
		// 加入家庭必须用配对令牌（机主邀请），防外人乱加
		if t := r.Header.Get("X-Agent-Token"); subtle.ConstantTimeCompare([]byte(t), []byte(token)) != 1 {
			http.Error(w, "unauthorized: pairing token required", http.StatusUnauthorized)
			return
		}
		var req struct {
			Name string `json:"name"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req) != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		name := strings.TrimSpace(req.Name)
		if name == "" || utf8.RuneCountInString(name) > maxChatNameRunes {
			http.Error(w, "bad request: invalid name", http.StatusBadRequest)
			return
		}
		chatMu.Lock()
		defer chatMu.Unlock()
		st := loadChatLocked()
		for _, m := range st.Members {
			if m.Name == name {
				writeJSON(w, map[string]any{"ok": true, "name": m.Name, "family_token": m.Token, "existing": true})
				return
			}
		}
		if len(st.Members) >= maxChatMembers {
			http.Error(w, "family full", http.StatusTooManyRequests)
			return
		}
		m := chatMember{Name: name, Token: randToken(), Joined: time.Now().Format(time.RFC3339)}
		st.Members = append(st.Members, m)
		saveChatLocked(st)
		addOp("家庭成员加入：" + name)
		writeJSON(w, map[string]any{"ok": true, "name": m.Name, "family_token": m.Token})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func handleChatMessages(w http.ResponseWriter, r *http.Request) {
	sender, ok := chatAuth(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	switch r.Method {
	case http.MethodGet:
		since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
		chatMu.Lock()
		st := loadChatLocked()
		out := []chatMessage{}
		for _, m := range st.Messages {
			if m.ID > since {
				out = append(out, m)
			}
		}
		last := st.NextID - 1
		chatMu.Unlock()
		if len(out) > 500 {
			out = out[len(out)-500:]
		}
		writeJSON(w, map[string]any{"ok": true, "messages": out, "last_id": last})
	case http.MethodPost:
		var req struct {
			From string `json:"from"`
			Text string `json:"text"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 16384)).Decode(&req) != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		text := strings.TrimSpace(req.Text)
		if text == "" || utf8.RuneCountInString(text) > maxChatTextRunes {
			http.Error(w, "bad request: invalid text", http.StatusBadRequest)
			return
		}
		from := sender
		if from == "" { // 机主配对令牌
			from = strings.TrimSpace(req.From)
			if from == "" || utf8.RuneCountInString(from) > maxChatNameRunes {
				from = "机主"
			}
		}
		now := time.Now()
		chatMu.Lock()
		st := loadChatLocked()
		msg := chatMessage{ID: st.NextID, From: from, Text: text,
			Time: now.Format(time.RFC3339), UnixMs: now.UnixMilli()}
		st.NextID++
		st.Messages = append(st.Messages, msg)
		saveChatLocked(st)
		chatMu.Unlock()
		writeJSON(w, map[string]any{"ok": true, "message": msg})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

var chatLANOnce sync.Once

// startChatLAN 在 :8766 提供聊天接口，覆盖本机（127.0.0.1:8766，APK 本机 agent）
// 与局域网（小主机局域网IP:8766，家人手机直连）。只暴露聊天与最小健康检查，
// 不暴露 /exec 等远程控制接口；聊天接口仍需成员/配对令牌鉴权。
func startChatLAN() {
	chatLANOnce.Do(func() {
		mux := http.NewServeMux()
		mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, map[string]any{"ok": true})
		})
		mux.HandleFunc("/api/messages", handleChatMessages)
		mux.HandleFunc("/api/members", handleChatMembers)
		ln, err := net.Listen("tcp", ":8766")
		if err != nil {
			log.Printf("chat LAN listen :8766 failed: %v", err)
			return
		}
		log.Printf("chat LAN listening on :8766")
		go func() {
			if err := http.Serve(ln, mux); err != nil {
				log.Printf("chat LAN serve failed: %v", err)
			}
		}()
	})
}
