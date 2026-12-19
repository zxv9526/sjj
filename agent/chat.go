package main

// 家庭聊天服务端：agent 自带，不用另装。
// 接口（tailnet :8765 与局域网/本机 :8766，均为令牌鉴权）：
//   POST /api/members   加入家庭（需 X-Agent-Token 配对令牌），返回成员令牌
//   GET  /api/members   成员列表（成员令牌或配对令牌）
//   POST /api/messages  发消息（成员令牌 X-Family-Token 或配对令牌）
//   GET  /api/messages?since=<id>  拉取 since 之后的消息
//   POST /api/media?kind=image|voice|video|file&duration_sec=N  上传媒体（成员/配对令牌，multipart file 或原始 body+X-File-Name），自动生成一条媒体消息
//   GET  /api/media/{id}  下载媒体（成员/配对令牌，支持 Range）
// 数据存状态目录 chat.json；限长限量防滥用。
//
// 局域网 :8766 额外暴露发现与管理员下发（tailnet :8765 不暴露）：
//   GET  /api/discover      无鉴权识别信息（同 UDP 发现回复，无机密），供子网扫描兜底
//   GET  /api/admin/config  管理员下发状态（需 X-Agent-Token），不回显机密明文
//   POST /api/admin/config  管理员下发组网机密 {auth_key, control_url}；
//                           带正确令牌任意时可改，无令牌仅限未配置机器
//                           启动 2 小时内由私有 IP 首次配置一次（见 discovery.go）

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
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
	maxMediaBytes    = 100 << 20 // 单文件上限 100MB（视频）；图片/语音更严，见 mediaLimit
)

type chatMessage struct {
	ID          int64  `json:"id"`
	From        string `json:"from"`
	Text        string `json:"text"`
	Time        string `json:"time"` // RFC3339
	UnixMs      int64  `json:"unix_ms"`
	Kind        string `json:"kind,omitempty"` // text(空)/image/voice/video/file
	MediaID     string `json:"media_id,omitempty"`
	MediaName   string `json:"media_name,omitempty"`
	MediaType   string `json:"media_type,omitempty"`
	MediaSize   int64  `json:"media_size,omitempty"`
	DurationSec int    `json:"duration_sec,omitempty"`
}

type mediaMeta struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	ContentType string `json:"content_type"`
	Kind        string `json:"kind"`
	Size        int64  `json:"size"`
	From        string `json:"from"`
	DurationSec int    `json:"duration_sec,omitempty"`
	Created     string `json:"created"`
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
	b, err := os.ReadFile(chatPath())
	if err == nil {
		if uerr := json.Unmarshal(b, st); uerr != nil {
			// 损坏文件隔离保留，优先恢复上一份好备份，绝不静默空库覆盖。
			quarantine := chatPath() + ".corrupt-" + time.Now().Format("20060102150405")
			_ = os.Rename(chatPath(), quarantine)
			st = &chatStore{NextID: 1}
			if bb, berr := os.ReadFile(chatPath() + ".bak"); berr == nil {
				_ = json.Unmarshal(bb, st)
			}
		}
		var maxID int64
		for _, m := range st.Messages {
			if m.ID > maxID {
				maxID = m.ID
			}
		}
		if st.NextID <= maxID {
			st.NextID = maxID + 1
		}
	}
	chatCache = st
	return st
}

func saveChatLocked(st *chatStore) error {
	if len(st.Messages) > maxChatMessages {
		st.Messages = st.Messages[len(st.Messages)-maxChatMessages:]
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp := chatPath() + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if old, err := os.ReadFile(chatPath()); err == nil {
		_ = os.WriteFile(chatPath()+".bak", old, 0o600)
	}
	return os.Rename(tmp, chatPath())
}

func randToken() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic("secure random unavailable: " + err.Error())
	}
	return hex.EncodeToString(b)
}

// chatAuth 返回发送者名字；ok=false 表示未授权。
// 配对令牌可冒充任意 from（客服/机主），成员令牌绑定成员名。
func chatAuth(r *http.Request) (string, bool) {
	if tokenOK(r) {
		return "", true // 机主，from 由请求体决定
	}
	if t := r.Header.Get("X-Family-Token"); t != "" {
		chatMu.Lock()
		defer chatMu.Unlock()
		for _, m := range loadChatLocked().Members {
			if constantTimeEqual(t, m.Token) {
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
		if !tokenOK(r) {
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
		for i, m := range st.Members {
			if m.Name == name {
				// 凭配对令牌重新加入：轮换新令牌，旧令牌立即失效，
				// 不再回吐原令牌（旧设备/泄露的令牌随之作废）。
				st.Members[i].Token = randToken()
				saveChatLocked(st)
				addOp("家庭成员重新加入（令牌已轮换）：" + name)
				writeJSON(w, map[string]any{"ok": true, "name": m.Name, "family_token": st.Members[i].Token, "existing": true})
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
		// 只回最前 500 条：客户端按最后一条 id 继续 since 分页，
		// 回最后 500 条会跳过中间消息造成丢失。
		out := []chatMessage{}
		hasMore := false
		for _, m := range st.Messages {
			if m.ID > since {
				if len(out) >= 500 {
					hasMore = true
					break
				}
				out = append(out, m)
			}
		}
		last := st.NextID - 1
		chatMu.Unlock()
		writeJSON(w, map[string]any{"ok": true, "messages": out, "last_id": last, "has_more": hasMore})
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

// ---------- 媒体上传/下载 ----------

func mediaDir() string { return filepath.Join(chatStateDir, "media") }

// 媒体总量配额：单文件上限之外再限总量，防家人误传/恶意填满小主机磁盘。
// 环境变量 FAMILY_NAS_MEDIA_QUOTA_MB 可调（MB），默认 20GB；设 0 表示不限。
func mediaQuotaBytes() int64 {
	if v := strings.TrimSpace(os.Getenv("FAMILY_NAS_MEDIA_QUOTA_MB")); v != "" {
		if mb, err := strconv.ParseInt(v, 10, 64); err == nil && mb >= 0 {
			return mb << 20
		}
	}
	return 20 << 30
}

// mediaDirUsage 统计已存媒体总大小（不计 .tmp 临时文件与 .json 元数据）。
func mediaDirUsage() int64 {
	entries, err := os.ReadDir(mediaDir())
	if err != nil {
		return 0
	}
	var total int64
	for _, e := range entries {
		if e.IsDir() || strings.HasSuffix(e.Name(), ".tmp") || strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		if info, err := e.Info(); err == nil {
			total += info.Size()
		}
	}
	return total
}

// mediaUploadMu 串行化媒体上传，避免并发上传各自算配额后一起超限。
var mediaUploadMu sync.Mutex

// 允许的扩展名 -> 类别。拒绝可执行文件；图片/语音/视频/常见文档压缩包。
var mediaExtKind = map[string]string{
	".jpg": "image", ".jpeg": "image", ".png": "image", ".gif": "image",
	".webp": "image", ".heic": "image", ".bmp": "image",
	".m4a": "voice", ".aac": "voice", ".mp3": "voice", ".wav": "voice",
	".ogg": "voice", ".opus": "voice", ".amr": "voice", ".flac": "voice",
	".mp4": "video", ".mov": "video", ".webm": "video", ".mkv": "video", ".3gp": "video",
	".pdf": "file", ".txt": "file", ".md": "file", ".doc": "file", ".docx": "file",
	".xls": "file", ".xlsx": "file", ".ppt": "file", ".pptx": "file",
	".zip": "file", ".rar": "file", ".7z": "file", ".csv": "file", ".json": "file",
}

// Android / 精简 Linux 往往没有 /etc/mime.types，内置常见媒体/文档 MIME 兜底。
var mediaMimeByExt = map[string]string{
	".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".png": "image/png",
	".gif": "image/gif", ".webp": "image/webp", ".heic": "image/heic", ".bmp": "image/bmp",
	".m4a": "audio/mp4", ".aac": "audio/aac", ".mp3": "audio/mpeg", ".wav": "audio/wav",
	".ogg": "audio/ogg", ".opus": "audio/opus", ".amr": "audio/amr", ".flac": "audio/flac",
	".mp4": "video/mp4", ".mov": "video/quicktime", ".webm": "video/webm",
	".mkv": "video/x-matroska", ".3gp": "video/3gpp",
	".pdf": "application/pdf", ".txt": "text/plain; charset=utf-8",
	".md": "text/plain; charset=utf-8", ".csv": "text/csv; charset=utf-8",
	".json": "application/json", ".zip": "application/zip",
}

func mediaLimit(kind string) int64 {
	switch kind {
	case "image":
		return 20 << 20
	case "voice":
		return 10 << 20
	case "video":
		return 100 << 20
	default:
		return 50 << 20
	}
}

func sanitizeMediaName(name string) string {
	name = filepath.Base(strings.TrimSpace(name))
	name = strings.ReplaceAll(name, "\x00", "")
	if name == "" || name == "." || name == "/" {
		return "file"
	}
	if r := []rune(name); len(r) > 120 {
		ext := []rune(filepath.Ext(name))
		if len(ext) > 20 {
			ext = ext[:20]
		}
		name = string(r[:120-len(ext)]) + string(ext)
	}
	return name
}

func handleChatMedia(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	sender, ok := chatAuth(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	mediaUploadMu.Lock()
	defer mediaUploadMu.Unlock()
	r.Body = http.MaxBytesReader(w, r.Body, maxMediaBytes+(1<<20))
	var src io.Reader
	var name, declaredType string
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		f, hdr, err := r.FormFile("file")
		if r.MultipartForm != nil {
			defer r.MultipartForm.RemoveAll()
		}
		if err != nil {
			http.Error(w, "bad request: multipart file required", http.StatusBadRequest)
			return
		}
		defer f.Close()
		src, name, declaredType = f, hdr.Filename, hdr.Header.Get("Content-Type")
	} else {
		src = r.Body
		name = r.Header.Get("X-File-Name")
		if dec, err := url.PathUnescape(name); err == nil {
			name = dec // APK 对中文文件名做 URL 编码后放请求头
		}
		if name == "" {
			name = r.URL.Query().Get("name")
		}
		declaredType = r.Header.Get("Content-Type")
	}
	name = sanitizeMediaName(name)
	ext := strings.ToLower(filepath.Ext(name))
	kindByExt, allowed := mediaExtKind[ext]
	if !allowed {
		http.Error(w, "bad request: file type not allowed", http.StatusBadRequest)
		return
	}
	kind := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("kind")))
	if kind == "" {
		kind = kindByExt
	}
	// kind 必须与扩展名类别一致（file 可承载音视频当普通文件发）
	if kind != kindByExt && kind != "file" {
		http.Error(w, "bad request: kind does not match file type", http.StatusBadRequest)
		return
	}
	duration, _ := strconv.Atoi(r.URL.Query().Get("duration_sec"))
	if duration < 0 || duration > 3600 {
		duration = 0
	}
	if err := os.MkdirAll(mediaDir(), 0o700); err != nil {
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}
	id := randToken() // 32 hex
	tmpPath := filepath.Join(mediaDir(), id+".tmp")
	out, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}
	limit := mediaLimit(kind)
	if quota := mediaQuotaBytes(); quota > 0 {
		remaining := quota - mediaDirUsage()
		if remaining <= 0 {
			_ = out.Close()
			_ = os.Remove(tmpPath)
			http.Error(w, "media storage quota exceeded: 小主机媒体空间已满，请清理旧文件或调大 FAMILY_NAS_MEDIA_QUOTA_MB", http.StatusInsufficientStorage)
			return
		}
		if remaining < limit {
			limit = remaining // 本次最多写到配额为止，超限在下面按配额报错
		}
	}
	size, copyErr := io.Copy(out, io.LimitReader(src, limit+1))
	closeErr := out.Close()
	if copyErr != nil || closeErr != nil || size == 0 || size > limit {
		_ = os.Remove(tmpPath)
		if size > limit && limit < mediaLimit(kind) {
			http.Error(w, "media storage quota exceeded: 小主机媒体空间不足，请清理旧文件或调大 FAMILY_NAS_MEDIA_QUOTA_MB", http.StatusInsufficientStorage)
		} else if size > limit {
			http.Error(w, fmt.Sprintf("file too large: max %d MB for %s", limit>>20, kind),
				http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, "bad request: empty or unreadable file", http.StatusBadRequest)
		}
		return
	}
	// 内容嗅探：图片/音视频声明与实际明显不符时拒绝（m4a 等常嗅探为 octet-stream，放行）
	if hf, err := os.Open(tmpPath); err == nil {
		head := make([]byte, 512)
		n, _ := io.ReadFull(hf, head)
		_ = hf.Close()
		sniffed := http.DetectContentType(head[:n])
		if (kind == "image" && !strings.HasPrefix(sniffed, "image/")) ||
			(kind == "video" && !strings.HasPrefix(sniffed, "video/") &&
				sniffed != "application/octet-stream") {
			_ = os.Remove(tmpPath)
			http.Error(w, "bad request: content does not match file type", http.StatusBadRequest)
			return
		}
	}
	ctype := mediaMimeByExt[ext]
	if ctype == "" {
		ctype = mime.TypeByExtension(ext)
	}
	if ctype == "" {
		// 不信任可能触发浏览器脚本执行的类型（如 text/html、image/svg+xml）
		dt := strings.ToLower(strings.TrimSpace(strings.Split(declaredType, ";")[0]))
		if dt != "" && dt != "text/html" && dt != "application/xhtml+xml" && dt != "image/svg+xml" {
			ctype = dt
		}
	}
	if ctype == "" {
		ctype = "application/octet-stream"
	}
	finalPath := filepath.Join(mediaDir(), id+ext)
	if err := os.Rename(tmpPath, finalPath); err != nil {
		_ = os.Remove(tmpPath)
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}
	from := sender
	if from == "" {
		from = strings.TrimSpace(r.URL.Query().Get("from"))
		if from == "" || utf8.RuneCountInString(from) > maxChatNameRunes {
			from = "机主"
		}
	}
	meta := mediaMeta{ID: id, Name: name, ContentType: ctype, Kind: kind, Size: size,
		From: from, DurationSec: duration, Created: time.Now().Format(time.RFC3339)}
	if b, err := json.Marshal(meta); err == nil {
		_ = os.WriteFile(filepath.Join(mediaDir(), id+".json"), b, 0o600)
	}
	label := map[string]string{"image": "🖼 图片", "voice": "🎤 语音消息",
		"video": "🎬 视频", "file": "📎 文件"}[kind]
	if kind == "voice" && duration > 0 {
		label = fmt.Sprintf("🎤 语音消息 %d″", duration)
	} else if kind != "voice" {
		label += " " + name
	}
	now := time.Now()
	chatMu.Lock()
	st := loadChatLocked()
	msg := chatMessage{ID: st.NextID, From: from, Text: label,
		Time: now.Format(time.RFC3339), UnixMs: now.UnixMilli(), Kind: kind,
		MediaID: id, MediaName: name, MediaType: ctype, MediaSize: size,
		DurationSec: duration}
	st.NextID++
	st.Messages = append(st.Messages, msg)
	saveChatLocked(st)
	chatMu.Unlock()
	addOp("家庭媒体上传：" + kind + " " + name)
	writeJSON(w, map[string]any{"ok": true, "media": meta, "message": msg,
		"url": "/api/media/" + id})
}

func handleChatMediaGet(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if _, ok := chatAuth(r); !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/api/media/")
	if len(id) != 32 {
		http.NotFound(w, r)
		return
	}
	for _, c := range id {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			http.NotFound(w, r)
			return
		}
	}
	var meta mediaMeta
	if b, err := os.ReadFile(filepath.Join(mediaDir(), id+".json")); err != nil ||
		json.Unmarshal(b, &meta) != nil {
		http.NotFound(w, r)
		return
	}
	ext := strings.ToLower(filepath.Ext(meta.Name))
	f, err := os.Open(filepath.Join(mediaDir(), id+ext))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", meta.ContentType)
	dispName := strings.ReplaceAll(url.PathEscape(meta.Name), "'", "%27")
	w.Header().Set("Content-Disposition", "inline; filename*=UTF-8''"+dispName)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, meta.Name, fi.ModTime(), f) // 支持 Range，视频/语音可拖动
}

// ---------- 局域网发现 + 管理员下发（仅 :8766） ----------

// handleDiscover 返回与 UDP 广播发现相同的识别 JSON（无 token/authkey），
// 供路由器隔离、广播不通时管理员手机逐 IP 子网扫描探测。
func handleDiscover(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, buildDiscoveryInfo(""))
}

// adminConfigMu 串行化下发配置：无令牌首次配置的“查窗口+保存”必须原子，
// 否则两个并发请求可能都通过检查、后者覆盖前者。
var adminConfigMu sync.Mutex

var (
	lanAdminRejectMu   sync.Mutex
	lanAdminRejectLast time.Time
)

// logLANAdminReject 拒绝日志限频（每分钟至多一条），防局域网刷爆日志文件。
func logLANAdminReject(srcIP net.IP) {
	lanAdminRejectMu.Lock()
	defer lanAdminRejectMu.Unlock()
	if time.Since(lanAdminRejectLast) < time.Minute {
		return
	}
	lanAdminRejectLast = time.Now()
	log.Printf("lan admin config rejected: first-config window closed (from %s)", srcIP)
}

// handleLANAdminConfig 管理员经局域网下发客户自己的组网机密。
// 鉴权：正确 X-Agent-Token 任意时可改；无令牌仅限首次配置窗口
// （未配置 + 启动 2 小时内 + 私有 IP 来源，成功一次后关闭）。
// 带了错误令牌直接拒绝，不降级到无令牌通道。来源 IP 只认 RemoteAddr，
// 不看 X-Forwarded-For 等转发头，防伪造私有来源。
func handleLANAdminConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if !tokenOK(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		out := adminStatus() // 只有打码机密，不回显明文
		out["ok"] = true
		out["hostname"] = discoveryHostname()
		out["service"] = discoveryServiceName
		out["version"] = displayVersion()
		writeJSON(w, out)
	case http.MethodPost:
		adminConfigMu.Lock()
		defer adminConfigMu.Unlock()

		srcIP := remoteAddrIP(r.RemoteAddr)
		viaToken := tokenOK(r)
		if !viaToken {
			if r.Header.Get("X-Agent-Token") != "" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			if !firstConfigAllowed(time.Now(), agentStartTime,
				agentConfigured(), firstConfigUsed(), srcIP) {
				logLANAdminReject(srcIP)
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		var req struct {
			AuthKey    string `json:"auth_key"`
			ControlURL string `json:"control_url"`
			SetupCode  string `json:"setup_code"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req) != nil {
			writeJSON(w, map[string]any{"ok": false, "error": "参数不正确"})
			return
		}
		if !viaToken && !verifySetupCode(req.SetupCode, srcIP.String()) {
			writeJSON(w, map[string]any{"ok": false, "error": "首次配置码不正确或尝试次数过多，请看小主机界面上的8位配置码"})
			return
		}
		req.AuthKey = strings.TrimSpace(req.AuthKey)
		req.ControlURL = strings.TrimSpace(req.ControlURL)
		// saveAdminConfig 对 tskey- 前缀不验长度，下发入口先显式校验；
		// 无令牌首次配置必须带机密，令牌通道允许留空只改控制面（保留已存机密）。
		if req.AuthKey == "" && !viaToken {
			writeJSON(w, map[string]any{"ok": false, "error": "首次配置必须提供 auth_key"})
			return
		}
		// tskey- 先验长度再走 validateAuthKey，避免短串落到 HC2 解析刷日志。
		validKey := req.AuthKey == "" ||
			(strings.HasPrefix(req.AuthKey, "tskey-") && len(req.AuthKey) >= 20) ||
			(!strings.HasPrefix(req.AuthKey, "tskey-") && validateAuthKey(req.AuthKey))
		if !validKey {
			writeJSON(w, map[string]any{"ok": false, "error": "机密不正确，请粘贴你自己 Tailscale 后台生成的 auth key（tskey-auth- 开头）或 HC2: 授权码（确认整串复制完整、未过期）"})
			return
		}
		if !validateControlURL(req.ControlURL) {
			writeJSON(w, map[string]any{"ok": false, "error": "控制面地址不正确，应为 https:// 开头或留空"})
			return
		}
		needRestart := false // saveAdminConfig 会自动重连重读
		if errMsg := saveAdminConfig(req.AuthKey, req.ControlURL); errMsg != "" {
			writeJSON(w, map[string]any{"ok": false, "error": errMsg})
			return
		}
		// 任一通道配置成功都永久关闭无令牌窗口（本进程内）。
		markFirstConfigUsed()
		mode := "令牌"
		if !viaToken {
			mode = "无令牌首次配置"
		}
		log.Printf("lan admin config saved via %s (from %s)", mode, srcIP)
		addOp("管理员通过局域网下发了组网配置（" + mode + "，来源 " + srcIP.String() + "）")
		writeJSON(w, map[string]any{
			"ok": true, "hostname": discoveryHostname(),
			"configured": true, "need_activation": false,
			"first_config": !viaToken, "restart_required": needRestart,
			"admin": adminStatus(),
		})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

var chatLANOnce sync.Once

// startChatLAN 在 :8766 提供聊天接口，覆盖本机（127.0.0.1:8766，APK 本机 agent）
// 与局域网（小主机局域网IP:8766，家人手机直连）。只暴露聊天、发现/健康检查
// 与管理员下发配置，不暴露 /exec 等远程控制接口；聊天接口仍需成员/配对令牌
// 鉴权，/health 与 /api/discover 只回识别信息（无机密）供扫描认机器。
func startChatLAN() {
	chatLANOnce.Do(func() {
		mux := http.NewServeMux()
		mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
			info := buildDiscoveryInfo("")
			writeJSON(w, map[string]any{
				"ok": true, "service": info.Service, "hostname": info.Hostname,
				"version": info.Version, "os": info.OS, "arch": info.Arch,
				"chat_port": info.ChatPort, "discovery_port": info.DiscoveryPort,
				"configured": info.Configured, "need_activation": info.NeedActivation,
			})
		})
		mux.HandleFunc("/api/discover", handleDiscover)
		mux.HandleFunc("/api/admin/config", handleLANAdminConfig)
		mux.HandleFunc("/api/messages", handleChatMessages)
		mux.HandleFunc("/api/members", handleChatMembers)
		mux.HandleFunc("/api/media", handleChatMedia)
		mux.HandleFunc("/api/media/", handleChatMediaGet)
		mux.HandleFunc("/api/files", handleFiles)
		mux.HandleFunc("/api/files/", handleFiles)
		var ln net.Listener
		port := chatLANPort
		for {
			var err error
			// 先标准端口 8766；同机已有 agent（如 Termux 后端与 APK
			// 内置 agent 并存）占了就改用备用端口 8768 并在发现回复里
			// 广告实际端口，手机选中哪台就连哪台，不再等对方退出。
			for _, p := range []int{chatLANPort, chatLANFallbackPort} {
				ln, err = net.Listen("tcp", fmt.Sprintf(":%d", p))
				if err == nil {
					port = p
					break
				}
			}
			if err == nil {
				break
			}
			log.Printf("chat LAN listen :%d/:%d failed: %v (retry in 10s)",
				chatLANPort, chatLANFallbackPort, err)
			time.Sleep(10 * time.Second)
		}
		setActualChatPort(port)
		log.Printf("chat LAN listening on :%d", port)
		go func() {
			if err := http.Serve(ln, mux); err != nil {
				log.Printf("chat LAN serve failed: %v", err)
			}
		}()
	})
}
