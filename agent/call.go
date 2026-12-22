package main

// 家庭通话信令服务端：只做 WebRTC 信令中转（offer/answer/ice/bye），
// 媒体流由 APK 之间点对点走，不经 agent。状态全内存，agent 重启即失效，
// 通话本身也随之结束，可接受。
//
// 接口（tailnet :8765 与局域网/本机 :8766，均为令牌鉴权 requireChatCaller；
// 暂停远程控制时配对令牌 403、成员令牌放行，与聊天一致）：
//   POST /api/calls                 发起通话 {video, invitees:[成员名], name?}
//   GET  /api/calls/ice            ICE 配置（STUN + 自建 TURN，未配如实标注）
//   GET  /api/calls/inbox?name=     我被邀请且未接听/未拒绝的新通话（创建<90秒）
//   POST /api/calls/{id}/join       加入 {name?}（仅 caller/invitee，幂等）
//   POST /api/calls/{id}/decline    拒绝 {name?}（caller 拒绝=取消通话）
//   POST /api/calls/{id}/leave      离开 {name?}
//   POST /api/calls/{id}/signal     发信令 {to, type, data, name?}（仅已 join 者）
//   GET  /api/calls/{id}/signals?since=N&name=  拉发给我的信令
//
// 身份：成员令牌以绑定成员名为准（请求里的 name 忽略，防冒充）；
// 配对令牌无绑定身份，用请求自报 name（POST 在 body、GET 在 query），
// 须过 validChatName。创建者创建即自动 join，join 接口对其幂等。
// 通话 2 小时过期清理；每通话信令保留最近 2000 条（超限丢最旧，
// 序号单调递增不回绕）；ended 后 join/signal 回 410，signals 仍可拉
// （回 ended:true），decline/leave 幂等回 200。

import (
	"encoding/json"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxCallInvitees   = 8
	maxCallSignals    = 2000
	maxCallSignalData = 64 << 10 // 单条信令 data 上限 64KB
	maxActiveCalls    = 256      // 内存防滥用上限，家庭规模远达不到
	callTTL           = 2 * time.Hour
	callInboxWindow   = 90 * time.Second
)

type callSignal struct {
	ID   int64  `json:"id"`
	From string `json:"from"`
	To   string `json:"-"` // 只回发给我的，收件人不用回显
	Type string `json:"type"`
	Data string `json:"data"`
}

type callSession struct {
	ID         string
	Video      bool
	Caller     string
	Invitees   []string
	CreatedAt  time.Time
	Joined     []string        // 已 join 名字，按加入顺序
	Declined   map[string]bool // 已拒绝的 invitee
	CallerLeft bool
	Ended      bool
	Signals    []callSignal
	NextSigID  int64
}

var (
	callsMu sync.Mutex
	calls   = map[string]*callSession{}
)

// pruneCallsLocked 清理过期通话。调用方须持 callsMu。
func pruneCallsLocked(now time.Time) {
	for id, c := range calls {
		if now.Sub(c.CreatedAt) >= callTTL {
			delete(calls, id)
		}
	}
}

func (c *callSession) isParty(name string) bool {
	if name == c.Caller {
		return true
	}
	for _, n := range c.Invitees {
		if n == name {
			return true
		}
	}
	return false
}

func (c *callSession) isJoined(name string) bool {
	for _, n := range c.Joined {
		if n == name {
			return true
		}
	}
	return false
}

func (c *callSession) removeJoined(name string) {
	for i, n := range c.Joined {
		if n == name {
			c.Joined = append(c.Joined[:i], c.Joined[i+1:]...)
			return
		}
	}
}

// summary 是创建/inbox 回的通话摘要。
func (c *callSession) summary() map[string]any {
	return map[string]any{
		"id":         c.ID,
		"video":      c.Video,
		"caller":     c.Caller,
		"invitees":   append([]string{}, c.Invitees...),
		"created_at": c.CreatedAt.Format(time.RFC3339),
	}
}

// state 是 join/decline/leave 回的通话状态。
func (c *callSession) state() map[string]any {
	participants := append([]string{}, c.Joined...)
	return map[string]any{
		"ok":           true,
		"id":           c.ID,
		"video":        c.Video,
		"caller":       c.Caller,
		"participants": participants,
		"invitees":     append([]string{}, c.Invitees...),
		"ended":        c.Ended,
	}
}

// resolveCallName 定本次请求的通话身份名：成员令牌用绑定名（忽略自报名），
// 配对令牌用自报名并校验。失败时已写 400 响应。
func resolveCallName(w http.ResponseWriter, caller chatCaller, supplied string) (string, bool) {
	if !caller.Pairing {
		return caller.Name, true
	}
	name := strings.TrimSpace(supplied)
	if !validChatName(name) {
		http.Error(w, "bad request: invalid name", http.StatusBadRequest)
		return "", false
	}
	return name, true
}

// decodeCallBody 解通话接口的 JSON body（限长防滥用）；空 body 视为 {}。
func decodeCallBody(w http.ResponseWriter, r *http.Request, limit int64, v any) bool {
	if r.Body == nil || r.ContentLength == 0 {
		return true
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit)).Decode(v); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return false
	}
	return true
}

// handleCalls 处理 POST /api/calls（发起通话）。
func handleCalls(w http.ResponseWriter, r *http.Request) {
	caller, ok := requireChatCaller(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Video    bool     `json:"video"`
		Invitees []string `json:"invitees"`
		Name     string   `json:"name"`
	}
	if !decodeCallBody(w, r, 16384, &req) {
		return
	}
	me, ok := resolveCallName(w, caller, req.Name)
	if !ok {
		return
	}
	if len(req.Invitees) == 0 || len(req.Invitees) > 64 {
		http.Error(w, "bad request: invitees must be 1-8 members", http.StatusBadRequest)
		return
	}
	// 去重（保序）后校验人数、不能含自己、必须是已加入成员。
	invitees := make([]string, 0, len(req.Invitees))
	seen := map[string]bool{}
	for _, raw := range req.Invitees {
		name := strings.TrimSpace(raw)
		if seen[name] {
			continue
		}
		seen[name] = true
		invitees = append(invitees, name)
	}
	if len(invitees) < 1 || len(invitees) > maxCallInvitees {
		http.Error(w, "bad request: invitees must be 1-8 members", http.StatusBadRequest)
		return
	}
	chatMu.Lock()
	members := map[string]bool{}
	for _, m := range loadChatLocked().Members {
		members[m.Name] = true
	}
	chatMu.Unlock()
	for _, name := range invitees {
		if name == me {
			http.Error(w, "bad request: cannot invite yourself", http.StatusBadRequest)
			return
		}
		if !members[name] {
			http.Error(w, "bad request: invitee is not a family member: "+name, http.StatusBadRequest)
			return
		}
	}

	now := time.Now()
	callsMu.Lock()
	defer callsMu.Unlock()
	pruneCallsLocked(now)
	if len(calls) >= maxActiveCalls {
		http.Error(w, "too many active calls", http.StatusTooManyRequests)
		return
	}
	c := &callSession{
		ID:        randToken(),
		Video:     req.Video,
		Caller:    me,
		Invitees:  invitees,
		CreatedAt: now,
		Joined:    []string{me}, // 创建者自动 join
		Declined:  map[string]bool{},
		NextSigID: 1,
	}
	calls[c.ID] = c
	out := c.summary()
	out["ok"] = true
	writeJSON(w, out)
}

// handleCallSub 处理 /api/calls/ 前缀：inbox 与 {id}/join|decline|leave|signal|signals。
func handleCallSub(w http.ResponseWriter, r *http.Request) {
	caller, ok := requireChatCaller(w, r)
	if !ok {
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/calls/")
	if rest == "ice" {
		handleCallICE(w, r)
		return
	}
	if rest == "inbox" {
		handleCallInbox(w, r, caller)
		return
	}
	id, action, found := strings.Cut(rest, "/")
	if !found || id == "" || strings.Contains(action, "/") {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	switch action {
	case "join", "decline", "leave", "signal":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
	case "signals":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
	default:
		http.Error(w, "not found", http.StatusNotFound)
		return
	}

	// 先解 body 拿到自报名（配对令牌用），再进锁查通话。
	var req struct {
		Name string `json:"name"`
		To   string `json:"to"`
		Type string `json:"type"`
		Data string `json:"data"`
	}
	if action != "signals" {
		limit := int64(16384)
		if action == "signal" {
			limit = maxCallSignalData + 16384
		}
		if !decodeCallBody(w, r, limit, &req) {
			return
		}
	}
	supplied := req.Name
	if action == "signals" {
		supplied = r.URL.Query().Get("name")
	}
	me, ok := resolveCallName(w, caller, supplied)
	if !ok {
		return
	}

	now := time.Now()
	callsMu.Lock()
	defer callsMu.Unlock()
	pruneCallsLocked(now)
	c := calls[id]
	if c == nil {
		http.Error(w, "not found: no such call", http.StatusNotFound)
		return
	}
	if !c.isParty(me) {
		http.Error(w, "forbidden: not a call participant", http.StatusForbidden)
		return
	}

	switch action {
	case "join":
		if c.Ended {
			http.Error(w, "gone: call ended", http.StatusGone)
			return
		}
		if !c.isJoined(me) {
			c.Joined = append(c.Joined, me)
		}
		delete(c.Declined, me) // 拒绝后改主意加入，清掉拒绝记录
		if me == c.Caller {
			c.CallerLeft = false
		}
		writeJSON(w, c.state())
	case "decline":
		if me == c.Caller {
			// caller 拒绝自己的通话 = 取消。
			c.removeJoined(me)
			c.CallerLeft = true
			c.Ended = true
		} else {
			c.Declined[me] = true
			c.removeJoined(me)
		}
		writeJSON(w, c.state())
	case "leave":
		c.removeJoined(me)
		if me == c.Caller {
			c.CallerLeft = true
		}
		if len(c.Joined) == 0 && c.CallerLeft {
			c.Ended = true
		}
		writeJSON(w, c.state())
	case "signal":
		if c.Ended {
			http.Error(w, "gone: call ended", http.StatusGone)
			return
		}
		to := strings.TrimSpace(req.To)
		switch req.Type {
		case "offer", "answer", "ice", "bye":
		default:
			http.Error(w, "bad request: invalid signal type", http.StatusBadRequest)
			return
		}
		if len(req.Data) > maxCallSignalData {
			http.Error(w, "bad request: signal data too large", http.StatusBadRequest)
			return
		}
		if !c.isJoined(me) {
			http.Error(w, "forbidden: join the call before signaling", http.StatusForbidden)
			return
		}
		if to == me || !c.isJoined(to) {
			http.Error(w, "bad request: recipient is not a joined participant", http.StatusBadRequest)
			return
		}
		sig := callSignal{ID: c.NextSigID, From: me, To: to, Type: req.Type, Data: req.Data}
		c.NextSigID++
		c.Signals = append(c.Signals, sig)
		if len(c.Signals) > maxCallSignals {
			// 超限丢最旧，序号继续单调递增，客户端 since 拉取不受影响。
			c.Signals = append([]callSignal{}, c.Signals[len(c.Signals)-maxCallSignals:]...)
		}
		writeJSON(w, map[string]any{"ok": true, "id": sig.ID})
	case "signals":
		since, err := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
		if r.URL.Query().Get("since") != "" && err != nil {
			http.Error(w, "bad request: invalid since", http.StatusBadRequest)
			return
		}
		if since < 0 {
			since = 0
		}
		out := []callSignal{}
		for _, s := range c.Signals {
			if s.ID > since && s.To == me {
				out = append(out, s)
			}
		}
		writeJSON(w, map[string]any{
			"ok":           true,
			"signals":      out,
			"participants": append([]string{}, c.Joined...),
			"ended":        c.Ended,
		})
	}
}

// handleCallInbox 返回邀请我、我未 join/未 decline、创建<90 秒、未结束的通话。
func handleCallInbox(w http.ResponseWriter, r *http.Request, caller chatCaller) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	me, ok := resolveCallName(w, caller, r.URL.Query().Get("name"))
	if !ok {
		return
	}
	now := time.Now()
	callsMu.Lock()
	defer callsMu.Unlock()
	pruneCallsLocked(now)
	matched := []*callSession{}
	for _, c := range calls {
		if c.Ended || now.Sub(c.CreatedAt) >= callInboxWindow {
			continue
		}
		invited := false
		for _, n := range c.Invitees {
			if n == me {
				invited = true
				break
			}
		}
		if !invited || c.isJoined(me) || c.Declined[me] {
			continue
		}
		matched = append(matched, c)
	}
	// 按创建时间排序（map 遍历无序）。
	sort.Slice(matched, func(i, j int) bool {
		return matched[i].CreatedAt.Before(matched[j].CreatedAt)
	})
	out := make([]map[string]any, 0, len(matched))
	for _, c := range matched {
		out = append(out, c.summary())
	}
	writeJSON(w, map[string]any{"ok": true, "calls": out})
}

// iceServers 组 ICE 配置：默认 Google STUN；配了自建 TURN（环境变量优先，
// 其次 tailscale.json 的 turn_* 字段）才加 TURN。地址只接受
// stun:/stuns:/turn:/turns: 前缀，乱填的丢弃，不把坏配置下发给 APK。
// turn_configured=false 时 APK 必须如实提示异地可能连不上，不假装可用。
func iceServers() ([]map[string]any, bool) {
	urls := strings.TrimSpace(os.Getenv("SJJ_TURN_URLS"))
	user := strings.TrimSpace(os.Getenv("SJJ_TURN_USERNAME"))
	cred := os.Getenv("SJJ_TURN_CREDENTIAL")
	if urls == "" {
		c := currentConfig()
		urls, user, cred = c.TurnURLs, c.TurnUsername, c.TurnCredential
	}
	stunURLs := []string{}
	for _, u := range strings.Split(strings.TrimSpace(os.Getenv("SJJ_STUN_URLS")), ",") {
		u = strings.TrimSpace(u)
		low := strings.ToLower(u)
		if strings.HasPrefix(low, "stun:") || strings.HasPrefix(low, "stuns:") {
			stunURLs = append(stunURLs, u)
		}
	}
	var stunEntry map[string]any
	if len(stunURLs) > 0 {
		stunEntry = map[string]any{"urls": stunURLs}
	} else {
		stunEntry = map[string]any{"urls": "stun:stun.l.google.com:19302"}
	}
	servers := []map[string]any{stunEntry}
	turn := []string{}
	for _, u := range strings.Split(urls, ",") {
		u = strings.TrimSpace(u)
		low := strings.ToLower(u)
		if strings.HasPrefix(low, "turn:") || strings.HasPrefix(low, "turns:") {
			turn = append(turn, u)
		}
	}
	if len(turn) == 0 {
		return servers, false
	}
	entry := map[string]any{"urls": turn}
	if user != "" {
		entry["username"] = user
		entry["credential"] = cred
	}
	return append(servers, entry), true
}

// handleCallICE 下发 ICE 配置（调用方已过 requireChatCaller 鉴权）。
func handleCallICE(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	servers, turnOK := iceServers()
	hint := ""
	if !turnOK {
		hint = "未配置 TURN 中继：同一 WiFi 可通话，异地/严格网络可能连不上"
	}
	writeJSON(w, map[string]any{
		"ok":              true,
		"ice_servers":     servers,
		"turn_configured": turnOK,
		"hint":            hint,
	})
}
