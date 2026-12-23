package main

// 小主机文件服务（APK 文件页）：列表 / 容量 / 上传 / 下载 / 新建文件夹 /
// 重命名 / 删除 / 最近文件 / 搜索。tailnet :8765 与局域网 :8766 均暴露，
// 全部需成员令牌（X-Family-Token）或配对令牌（X-Agent-Token）鉴权，
// 与聊天接口同一套 chatAuth。
//
// 文件根目录：环境变量 FAMILY_NAS_FILES_DIR 优先；Debian 小主机上
// /srv/nas 已存在时用它（与 Samba 共享同一目录，手机存的、电脑共享里
// 看到的是同一份）；其余情况（Termux 测试、Windows 刷机前）用状态目录
// 下的 files/。根目录下预置分类文件夹：照片/视频/文档/音乐/下载/备份。
//
// 安全：路径必须落在根目录内（拒绝绝对路径、..、符号链接逃逸、隐藏文件）；
// 上传拒绝可执行/脚本文件；下载一律 attachment + nosniff；同名上传自动
// 改名不覆盖；删除分类文件夹本身被拒绝。暂停远程控制时配对令牌读写
// 一律 403（成员不受影响，见 authz.go）。
//
// 第二轮：总量配额（FAMILY_NAS_FILES_QUOTA_MB，0=不限）+ 磁盘最低空闲
// 保留（FAMILY_NAS_MIN_FREE_MB，默认 256）；删除进回收站 .trash/
// （GET /api/files/trash、POST /api/files/trash/restore|purge，
// 默认保留 30 天 FAMILY_NAS_TRASH_DAYS）；上传/建夹记录所有者到
// .owners.json，成员只能删除/重命名自己上传的（无主旧文件/Samba 文件
// 任何成员可删，但进回收站可恢复；配对令牌不受限）。

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	maxNASFileBytes  = 2 << 30 // 单文件上限 2GB（流式写入，不占内存）
	maxListEntries   = 1000
	maxWalkEntries   = 20000 // 最近/搜索/目录大小统计的遍历上限，防超大目录拖死
	maxFileNameRunes = 120
)

var nasCategories = []struct{ Dir, Label, Icon string }{
	{"照片", "照片", "🖼"},
	{"视频", "视频", "🎬"},
	{"文档", "文档", "📄"},
	{"音乐", "音乐", "🎵"},
	{"下载", "下载", "⬇"},
	{"备份", "备份", "💾"},
}

// 上传拒绝的可执行/脚本扩展名（NAS 存家庭文件，不存程序）。
var blockedFileExt = map[string]bool{
	".exe": true, ".dll": true, ".com": true, ".scr": true, ".msi": true,
	".bat": true, ".cmd": true, ".ps1": true, ".vbs": true, ".vbe": true,
	".js": true, ".jse": true, ".wsf": true, ".wsh": true, ".jar": true,
	".sh": true, ".bash": true, ".apk": true, ".appimage": true,
	".so": true, ".dylib": true, ".deb": true, ".rpm": true,
	".html": true, ".htm": true, ".svg": true, ".lnk": true, ".url": true,
	".reg": true, ".hta": true, ".msc": true, ".cpl": true, ".psm1": true,
	".iso": true, ".img": true, ".py": true, ".php": true,
	".msix": true, ".appx": true, ".msp": true, ".pif": true, ".scf": true,
	".inf": true, ".sys": true, ".ocx": true, ".sct": true, ".wsc": true,
	".shb": true, ".xll": true, ".gadget": true, ".application": true,
}

var (
	filesRootOnce sync.Once
	filesRoot     string
)

func nasFilesRoot() string {
	filesRootOnce.Do(func() {
		root := strings.TrimSpace(os.Getenv("FAMILY_NAS_FILES_DIR"))
		if root == "" {
			if st, err := os.Stat("/srv/nas"); err == nil && st.IsDir() {
				root = "/srv/nas"
			} else {
				root = filepath.Join(chatStateDir, "files")
			}
		}
		_ = os.MkdirAll(root, 0o755)
		for _, c := range nasCategories {
			_ = os.MkdirAll(filepath.Join(root, c.Dir), 0o755)
		}
		if real, err := filepath.EvalSymlinks(root); err == nil {
			root = real
		}
		filesRoot = root
	})
	return filesRoot
}

type fileEntry struct {
	Name     string `json:"name"`
	Path     string `json:"path"` // 相对根目录，斜杠分隔；根目录为空串
	IsDir    bool   `json:"is_dir"`
	Size     int64  `json:"size"`
	Modified string `json:"modified"` // RFC3339
	Kind     string `json:"kind"`     // image/video/audio/document/archive/other/folder
	Icon     string `json:"icon,omitempty"`
	Count    int    `json:"count,omitempty"`    // 文件夹内文件数（统计上限内）
	MediaID  string `json:"media_id,omitempty"` // 聊天媒体汇总项：下载走 /api/media/{id}，不可改名删除
	Owner    string `json:"owner,omitempty"`    // 上传者显示名（无主旧文件为空）
}

func fileKind(name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	switch ext {
	case ".jpg", ".jpeg", ".png", ".gif", ".webp", ".heic", ".heif", ".bmp", ".svg", ".tif", ".tiff":
		return "image"
	case ".mp4", ".mov", ".webm", ".mkv", ".avi", ".3gp", ".m4v", ".wmv":
		return "video"
	case ".mp3", ".m4a", ".aac", ".wav", ".ogg", ".opus", ".flac", ".amr":
		return "audio"
	case ".pdf", ".txt", ".md", ".doc", ".docx", ".xls", ".xlsx", ".ppt", ".pptx",
		".csv", ".json", ".epub", ".mobi", ".azw3", ".rtf", ".odt":
		return "document"
	case ".zip", ".rar", ".7z", ".tar", ".gz", ".bz2", ".xz":
		return "archive"
	}
	return "other"
}

func kindIcon(kind string) string {
	switch kind {
	case "image":
		return "🖼"
	case "video":
		return "🎬"
	case "audio":
		return "🎵"
	case "document":
		return "📄"
	case "archive":
		return "🗜"
	case "folder":
		return "📁"
	}
	return "📎"
}

// cleanNASRel 校验并规范化客户端相对路径（不访问文件系统）。
func cleanNASRel(rel string) (string, error) {
	if len(rel) > 2048 {
		return "", fmt.Errorf("bad path")
	}
	rel = strings.ReplaceAll(strings.TrimSpace(rel), "\\", "/")
	rel = strings.Trim(rel, "/")
	if rel == "." {
		rel = ""
	}
	if rel != "" {
		for _, seg := range strings.Split(rel, "/") {
			if seg == "" || seg == "." || seg == ".." || strings.HasPrefix(seg, ".") {
				return "", fmt.Errorf("bad path")
			}
		}
	}
	cleanRel := strings.TrimPrefix(path.Clean("/"+rel), "/")
	if cleanRel == "." {
		cleanRel = ""
	}
	return cleanRel, nil
}

// resolveNASPath 把客户端相对路径解析为根目录内的绝对路径。
// mustExist 时目标须存在；否则校验其父目录。拒绝隐藏文件与符号链接逃逸。
// 返回的 cleanRel 是真实路径相对根目录的规范形式：经符号链接别名访问时
// 所有权/回收站记录仍按真实路径判定，不能借别名绕过 ACL。
// 注意：最终分量是符号链接时 abs 指向链接目标，删除/重命名链接本身
// 必须走 resolveNASLink 单独处理，否则会误删目标。
func resolveNASPath(rel string, mustExist bool) (abs, cleanRel string, err error) {
	root := nasFilesRoot()
	cleanRel, err = cleanNASRel(rel)
	if err != nil {
		return "", "", err
	}
	abs = filepath.Join(root, filepath.FromSlash(cleanRel))
	check := abs
	if !mustExist {
		check = filepath.Dir(abs)
	}
	real, evalErr := filepath.EvalSymlinks(check)
	if evalErr != nil {
		if mustExist {
			return "", "", fmt.Errorf("not found")
		}
		return "", "", fmt.Errorf("parent not found")
	}
	if real != root && !strings.HasPrefix(real, root+string(filepath.Separator)) {
		return "", "", fmt.Errorf("bad path")
	}
	if mustExist {
		abs = real
		if relToRoot, rerr := filepath.Rel(root, real); rerr == nil {
			cleanRel = filepath.ToSlash(relToRoot)
			if cleanRel == "." {
				cleanRel = ""
			}
		}
	} else {
		abs = filepath.Join(real, filepath.Base(abs))
	}
	return abs, cleanRel, nil
}

// resolveNASLink 若 rel 的最终分量是符号链接，返回链接本身的绝对路径与
// 词法相对路径（父目录仍须在根内，防中间分量链接逃逸后删外部链接）。
// 不是符号链接时 ok=false，调用方走 resolveNASPath。
func resolveNASLink(rel string) (abs, cleanRel string, info os.FileInfo, ok bool) {
	root := nasFilesRoot()
	cleanRel, err := cleanNASRel(rel)
	if err != nil || cleanRel == "" {
		return "", "", nil, false
	}
	abs = filepath.Join(root, filepath.FromSlash(cleanRel))
	info, err = os.Lstat(abs)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		return "", "", nil, false
	}
	parentReal, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil || (parentReal != root &&
		!strings.HasPrefix(parentReal, root+string(filepath.Separator))) {
		return "", "", nil, false
	}
	return abs, cleanRel, info, true
}

func validFileName(name string) bool {
	if name != strings.TrimSpace(name) || strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ") {
		return false // Windows 会剥离尾随点/空格，可绕过扩展名黑名单
	}
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." || strings.HasPrefix(name, ".") {
		return false
	}
	if utf8.RuneCountInString(name) > maxFileNameRunes || len(name) > 200 {
		return false
	}
	stem := strings.ToUpper(strings.SplitN(name, ".", 2)[0])
	switch stem {
	case "CON", "PRN", "AUX", "NUL", "COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		return false
	}
	for _, c := range name {
		if c < 0x20 {
			return false
		}
	}
	return !strings.ContainsAny(name, `/\:*?"<>|`+"\x00")
}

// dirStats 统计目录总大小与文件数（遍历有上限，超出只报已统计部分）。
func dirStats(abs string) (size int64, count int) {
	seen := 0
	_ = filepath.WalkDir(abs, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		seen++
		if seen > maxWalkEntries {
			return filepath.SkipAll
		}
		if d.IsDir() {
			if strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if info, err := d.Info(); err == nil {
			size += info.Size()
			count++
		}
		return nil
	})
	return size, count
}

func storageInfo() map[string]any {
	root := nasFilesRoot()
	total, free, ok := diskSpace(root)
	out := map[string]any{"root": root, "ok": ok}
	if ok {
		out["total_bytes"] = total
		out["free_bytes"] = free
		out["used_bytes"] = total - free
	}
	return out
}

func entryOf(abs, rel string, info os.FileInfo) fileEntry {
	if info == nil {
		// 操作已成功但 Stat 失败时不 panic，回最小条目。
		name := path.Base(rel)
		return fileEntry{Name: name, Path: rel, Kind: fileKind(name), Icon: kindIcon(fileKind(name))}
	}
	e := fileEntry{
		Name: info.Name(), Path: rel, IsDir: info.IsDir(),
		Modified: info.ModTime().Format(time.RFC3339),
	}
	if info.IsDir() {
		e.Kind = "folder"
		e.Icon = kindIcon("folder")
		e.Size, e.Count = dirStats(abs)
	} else {
		e.Size = info.Size()
		e.Kind = fileKind(info.Name())
		e.Icon = kindIcon(e.Kind)
	}
	return e
}

func handleFiles(w http.ResponseWriter, r *http.Request) {
	caller, ok := requireChatCaller(w, r)
	if !ok {
		return
	}
	switch strings.TrimPrefix(r.URL.Path, "/api/files") {
	case "", "/":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		handleFilesList(w, r)
	case "/storage":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeJSON(w, map[string]any{"ok": true, "storage": storageInfo()})
	case "/recent":
		handleFilesRecent(w, r)
	case "/search":
		handleFilesSearch(w, r)
	case "/download":
		handleFilesDownload(w, r)
	case "/upload":
		handleFilesUpload(w, r, caller)
	case "/mkdir":
		handleFilesMkdir(w, r, caller)
	case "/rename":
		handleFilesRename(w, r, caller)
	case "/delete":
		handleFilesDelete(w, r, caller)
	case "/trash":
		handleFilesTrashList(w, r, caller)
	case "/trash/restore":
		handleFilesTrashRestore(w, r, caller)
	case "/trash/purge":
		handleFilesTrashPurge(w, r, caller)
	default:
		http.NotFound(w, r)
	}
}

func handleFilesList(w http.ResponseWriter, r *http.Request) {
	abs, rel, err := resolveNASPath(r.URL.Query().Get("path"), true)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	info, err := os.Stat(abs)
	if err != nil || !info.IsDir() {
		http.Error(w, "not a folder", http.StatusBadRequest)
		return
	}
	des, err := os.ReadDir(abs)
	if err != nil {
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}
	entries := []fileEntry{}
	truncated := false
	for _, de := range des {
		if strings.HasPrefix(de.Name(), ".") {
			continue
		}
		if len(entries) >= maxListEntries {
			truncated = true
			break
		}
		fi, err := de.Info()
		if err != nil {
			continue
		}
		childRel := de.Name()
		if rel != "" {
			childRel = rel + "/" + de.Name()
		}
		e := entryOf(filepath.Join(abs, de.Name()), childRel, fi)
		// 根目录的分类文件夹带上专属图标
		if rel == "" && e.IsDir {
			for _, c := range nasCategories {
				if c.Dir == e.Name {
					e.Icon = c.Icon
				}
			}
		}
		entries = append(entries, e)
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].IsDir != entries[j].IsDir {
			return entries[i].IsDir // 文件夹在前
		}
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})
	annotateOwners(entries)
	parent := ""
	if rel != "" {
		parent = path.Dir(rel)
		if parent == "." {
			parent = ""
		}
	}
	writeJSON(w, map[string]any{
		"ok": true, "path": rel, "parent": parent, "entries": entries,
		"truncated": truncated, "storage": storageInfo(),
	})
}

// walkFiles 遍历全部文件（上限内），fn 返回 false 停止。
func walkFiles(fn func(rel string, info os.FileInfo) bool) {
	root := nasFilesRoot()
	seen := 0
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || p == root {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		seen++
		if seen > maxWalkEntries {
			return filepath.SkipAll
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return nil
		}
		if !fn(filepath.ToSlash(rel), info) {
			return filepath.SkipAll
		}
		return nil
	})
}

// chatMediaEntries 把聊天里发过的图片/语音/视频/文件汇总成文件条目，
// 这样文件页「最近/搜索」能找到聊天文件，不用回聊天记录里翻。
func chatMediaEntries() []fileEntry {
	des, err := os.ReadDir(mediaDir())
	if err != nil {
		return nil
	}
	out := []fileEntry{}
	for _, de := range des {
		if !strings.HasSuffix(de.Name(), ".json") {
			continue
		}
		var meta mediaMeta
		b, err := os.ReadFile(filepath.Join(mediaDir(), de.Name()))
		if err != nil || json.Unmarshal(b, &meta) != nil || meta.ID == "" {
			continue
		}
		kind := meta.Kind
		if kind == "voice" {
			kind = "audio"
		} else if kind == "file" {
			kind = fileKind(meta.Name)
		}
		out = append(out, fileEntry{
			Name: meta.Name, Path: "聊天文件/" + meta.Name, Size: meta.Size,
			Modified: meta.Created, Kind: kind, Icon: kindIcon(kind),
			MediaID: meta.ID, Owner: meta.From,
		})
	}
	return out
}

func handleFilesRecent(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	entries := []fileEntry{}
	walkFiles(func(rel string, info os.FileInfo) bool {
		entries = append(entries, entryOf("", rel, info))
		return true
	})
	entries = append(entries, chatMediaEntries()...)
	annotateOwners(entries)
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Modified > entries[j].Modified
	})
	if len(entries) > limit {
		entries = entries[:limit]
	}
	writeJSON(w, map[string]any{"ok": true, "entries": entries})
}

func handleFilesSearch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	if len([]rune(q)) > 128 {
		q = string([]rune(q)[:128])
	}
	if q == "" {
		writeJSON(w, map[string]any{"ok": true, "entries": []fileEntry{}})
		return
	}
	entries := []fileEntry{}
	walkFiles(func(rel string, info os.FileInfo) bool {
		if strings.Contains(strings.ToLower(info.Name()), q) {
			entries = append(entries, entryOf("", rel, info))
		}
		return len(entries) < 200
	})
	for _, e := range chatMediaEntries() {
		if strings.Contains(strings.ToLower(e.Name), q) && len(entries) < 200 {
			entries = append(entries, e)
		}
	}
	annotateOwners(entries)
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Modified > entries[j].Modified
	})
	writeJSON(w, map[string]any{"ok": true, "entries": entries})
}

func handleFilesDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	abs, _, err := resolveNASPath(r.URL.Query().Get("path"), true)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(abs)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.IsDir() {
		http.Error(w, "not a file", http.StatusBadRequest)
		return
	}
	ctype := mediaMimeByExt[strings.ToLower(filepath.Ext(fi.Name()))]
	if ctype == "" {
		ctype = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ctype)
	dispName := strings.ReplaceAll(url.PathEscape(fi.Name()), "'", "%27")
	w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+dispName)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, fi.Name(), fi.ModTime(), f) // 支持 Range 断点续传
}

func handleFilesUpload(w http.ResponseWriter, r *http.Request, caller chatCaller) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	dirAbs, dirRel, err := resolveNASPath(r.URL.Query().Get("path"), true)
	if err != nil {
		http.Error(w, "folder not found", http.StatusNotFound)
		return
	}
	if info, err := os.Stat(dirAbs); err != nil || !info.IsDir() {
		http.Error(w, "not a folder", http.StatusBadRequest)
		return
	}
	// 仅在清理过期临时文件与计算配额/空间上限时短持锁，
	// 绝不在最长 2 GB 的网络流拷贝期间锁死全家文件列表。
	filesMu.Lock()
	cleanupStaleTmp(dirAbs, ".upload-")
	limit := int64(maxNASFileBytes)
	quotaLimited := false
	reservedNow := currentUploadReserved()
	if quota := filesQuotaBytes(); quota > 0 {
		if remaining := quota - filesUsageBytes() - reservedNow; remaining < limit {
			limit, quotaLimited = remaining, true
		}
	}
	if freeLimit, ok := freeSpaceLimit(dirAbs); ok {
		if remaining := freeLimit - reservedNow; remaining < limit {
			limit, quotaLimited = remaining, true
		}
	}
	filesMu.Unlock()
	if limit <= 0 {
		http.Error(w, "storage quota exceeded: 小主机文件空间已满，请清理回收站/旧文件或调大 FAMILY_NAS_FILES_QUOTA_MB",
			http.StatusInsufficientStorage)
		return
	}
	isMultipart := strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "multipart/form-data")
	overhead := int64(0)
	if isMultipart {
		overhead = 1 << 20 // multipart 边界/头预留
	}
	// 在 r.FormFile 把大文件落到 /tmp 之前先拦截已知超限请求。
	if r.ContentLength > 0 && r.ContentLength > limit+overhead {
		if quotaLimited {
			http.Error(w, "storage quota exceeded: 小主机文件空间不足，请清理回收站/旧文件或调大 FAMILY_NAS_FILES_QUOTA_MB",
				http.StatusInsufficientStorage)
		} else {
			http.Error(w, "file too large: max 2GB", http.StatusRequestEntityTooLarge)
		}
		return
	}
	var reserved int64
	if r.ContentLength > 0 {
		reserved = r.ContentLength
		if reserved > limit {
			reserved = limit
		}
		addUploadReserved(reserved)
		defer addUploadReserved(-reserved)
	}
	// 原始 body 与 multipart 都限流，防无限流占带宽/连接；+1 以便返回 413/507 而非 MaxBytesError 落入 400。
	r.Body = http.MaxBytesReader(w, r.Body, limit+overhead+1)
	var src io.Reader
	var name string
	if isMultipart {
		f, hdr, err := r.FormFile("file")
		if r.MultipartForm != nil {
			defer r.MultipartForm.RemoveAll()
		}
		if err != nil {
			http.Error(w, "bad request: multipart file required", http.StatusBadRequest)
			return
		}
		defer f.Close()
		src, name = f, hdr.Filename
	} else {
		src = r.Body
		name = r.Header.Get("X-File-Name")
		if dec, err := url.PathUnescape(name); err == nil {
			name = dec // APK 对中文文件名做 URL 编码后放请求头
		}
		if name == "" {
			name = r.URL.Query().Get("name")
		}
	}
	name = sanitizeMediaName(name)
	if !validFileName(name) {
		http.Error(w, "bad request: invalid file name", http.StatusBadRequest)
		return
	}
	if blockedFileExt[strings.ToLower(filepath.Ext(name))] {
		http.Error(w, "bad request: executable files not allowed", http.StatusBadRequest)
		return
	}
	tmpPath := filepath.Join(dirAbs, ".upload-"+randToken()+".tmp")
	out, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}
	size, copyErr := io.Copy(out, io.LimitReader(src, limit+1))
	closeErr := out.Close()
	if copyErr != nil || closeErr != nil || size == 0 || size > limit {
		_ = os.Remove(tmpPath)
		var mbe *http.MaxBytesError
		tooBig := size > limit || errors.As(copyErr, &mbe)
		if tooBig && quotaLimited {
			http.Error(w, "storage quota exceeded: 小主机文件空间不足，请清理回收站/旧文件或调大 FAMILY_NAS_FILES_QUOTA_MB",
				http.StatusInsufficientStorage)
		} else if tooBig {
			http.Error(w, "file too large: max 2GB", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, "bad request: empty or unreadable file", http.StatusBadRequest)
		}
		return
	}
	// 仅在落位校验、改名与写所有者表期间短持锁。
	filesMu.Lock()
	defer filesMu.Unlock()
	if reserved == 0 {
		quotaExceeded := false
		if quota := filesQuotaBytes(); quota > 0 && filesUsageBytes() > quota {
			quotaExceeded = true
		}
		if freeLimit, ok := freeSpaceLimit(dirAbs); ok && freeLimit < 0 {
			quotaExceeded = true
		}
		if quotaExceeded {
			_ = os.Remove(tmpPath)
			http.Error(w, "storage quota exceeded: 小主机文件空间不足，请清理回收站/旧文件或调大 FAMILY_NAS_FILES_QUOTA_MB",
				http.StatusInsufficientStorage)
			return
		}
	}
	// 同名不覆盖：自动加 (1)(2)…；落位用排他移动，防 Samba/并发抢同名覆盖。
	finalName := name
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	finalPath := ""
	for i := 0; ; i++ {
		candidate := filepath.Join(dirAbs, finalName)
		err := moveNoOverwrite(tmpPath, candidate, false)
		if err == nil {
			finalPath = candidate
			break
		}
		if err != os.ErrExist || i > 999 {
			_ = os.Remove(tmpPath)
			if err == os.ErrExist {
				http.Error(w, "too many files with same name", http.StatusConflict)
			} else {
				http.Error(w, "server error", http.StatusInternalServerError)
			}
			return
		}
		finalName = fmt.Sprintf("%s (%d)%s", stem, i+1, ext)
	}
	rel := finalName
	if dirRel != "" {
		rel = dirRel + "/" + finalName
	}
	info, _ := os.Stat(finalPath)
	owners := loadOwnersLocked()
	recordOwnerLocked(owners, rel, caller, info)
	_ = saveOwnersLocked(owners) // 所有者表写失败不回滚文件本身（按无主处理）
	addOp("文件上传到小主机：" + rel + "（" + caller.ownerName() + "）")
	entry := entryOf(finalPath, rel, info)
	entry.Owner = caller.ownerName()
	writeJSON(w, map[string]any{"ok": true, "entry": entry})
}

type fileOpReq struct {
	Path    string `json:"path"`
	Name    string `json:"name"`
	NewName string `json:"new_name"`
}

func decodeFileOp(w http.ResponseWriter, r *http.Request) (fileOpReq, bool) {
	var req fileOpReq
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return req, false
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req) != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return req, false
	}
	return req, true
}

func handleFilesMkdir(w http.ResponseWriter, r *http.Request, caller chatCaller) {
	req, ok := decodeFileOp(w, r)
	if !ok {
		return
	}
	name := strings.TrimSpace(req.Name)
	if !validFileName(name) {
		http.Error(w, "bad request: invalid folder name", http.StatusBadRequest)
		return
	}
	filesMu.Lock()
	defer filesMu.Unlock()
	dirAbs, dirRel, err := resolveNASPath(req.Path, true)
	if err != nil {
		http.Error(w, "folder not found", http.StatusNotFound)
		return
	}
	if info, err := os.Stat(dirAbs); err != nil || !info.IsDir() {
		http.Error(w, "not a folder", http.StatusBadRequest)
		return
	}
	target := filepath.Join(dirAbs, name)
	if err := os.Mkdir(target, 0o755); err != nil {
		if os.IsExist(err) {
			http.Error(w, "already exists", http.StatusConflict)
		} else {
			http.Error(w, "server error", http.StatusInternalServerError)
		}
		return
	}
	rel := name
	if dirRel != "" {
		rel = dirRel + "/" + name
	}
	info, _ := os.Stat(target)
	owners := loadOwnersLocked()
	recordOwnerLocked(owners, rel, caller, info)
	_ = saveOwnersLocked(owners)
	entry := entryOf(target, rel, info)
	entry.Owner = caller.ownerName()
	writeJSON(w, map[string]any{"ok": true, "entry": entry})
}

func handleFilesRename(w http.ResponseWriter, r *http.Request, caller chatCaller) {
	req, ok := decodeFileOp(w, r)
	if !ok {
		return
	}
	newName := strings.TrimSpace(req.NewName)
	if !validFileName(newName) {
		http.Error(w, "bad request: invalid name", http.StatusBadRequest)
		return
	}
	if blockedFileExt[strings.ToLower(filepath.Ext(newName))] {
		http.Error(w, "bad request: executable files not allowed", http.StatusBadRequest)
		return
	}
	filesMu.Lock()
	defer filesMu.Unlock()
	// 符号链接只改链接本身，绝不跟随到目标（防借链接改分类文件夹等）。
	abs, rel, info, isLink := resolveNASLink(req.Path)
	if !isLink {
		var err error
		abs, rel, err = resolveNASPath(req.Path, true)
		if err != nil || rel == "" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		info, err = os.Stat(abs)
		if err != nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
	}
	if rel == "" || isCategoryRoot(rel) {
		http.Error(w, "category folder cannot be renamed", http.StatusForbidden)
		return
	}
	owners := loadOwnersLocked()
	if !canModifyCaller(caller, owners, rel, info) {
		http.Error(w, "forbidden: only the owner can rename this file", http.StatusForbidden)
		return
	}
	target := filepath.Join(filepath.Dir(abs), newName)
	if err := moveNoOverwrite(abs, target, info.IsDir()); err != nil {
		if err == os.ErrExist {
			http.Error(w, "already exists", http.StatusConflict)
		} else {
			http.Error(w, "server error", http.StatusInternalServerError)
		}
		return
	}
	newRel := newName
	if parent := path.Dir(rel); parent != "." {
		newRel = parent + "/" + newName
	}
	renameOwnerSubtree(owners, rel, newRel)
	_ = saveOwnersLocked(owners)
	newInfo, _ := os.Lstat(target)
	if !isLink {
		newInfo, _ = os.Stat(target)
	}
	entry := entryOf(target, newRel, newInfo)
	if rec, ok := owners[newRel]; ok {
		entry.Owner = rec.Name
	}
	addOp("重命名小主机文件：" + rel + " → " + newRel + "（" + caller.ownerName() + "）")
	writeJSON(w, map[string]any{"ok": true, "entry": entry})
}

func isCategoryRoot(rel string) bool {
	for _, c := range nasCategories {
		if rel == c.Dir {
			return true
		}
	}
	return false
}

// handleFilesDelete 软删除：移入回收站 .trash/，可恢复；
// 彻底删除走 /api/files/trash/purge。分类文件夹本身仍不可删。
func handleFilesDelete(w http.ResponseWriter, r *http.Request, caller chatCaller) {
	req, ok := decodeFileOp(w, r)
	if !ok {
		return
	}
	filesMu.Lock()
	defer filesMu.Unlock()
	// 符号链接只删链接本身，绝不跟随删除目标内容。
	abs, rel, info, isLink := resolveNASLink(req.Path)
	if !isLink {
		var err error
		abs, rel, err = resolveNASPath(req.Path, true)
		if err != nil || rel == "" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		info, err = os.Stat(abs)
		if err != nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
	}
	if rel == "" || isCategoryRoot(rel) {
		http.Error(w, "category folder cannot be deleted", http.StatusForbidden)
		return
	}
	owners := loadOwnersLocked()
	if !canModifyCaller(caller, owners, rel, info) {
		http.Error(w, "forbidden: only the owner can delete this file", http.StatusForbidden)
		return
	}
	if err := os.MkdirAll(trashDir(), 0o700); err != nil {
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}
	purgeExpiredTrashLocked()
	size := info.Size()
	if info.IsDir() {
		size, _ = dirStats(abs)
	}
	ownerRec, hasOwner := ownerRecordFor(owners, rel, info)
	meta := trashMeta{
		ID: randToken(), Name: path.Base(rel), OriginalPath: rel,
		IsDir: info.IsDir(), Size: size,
		DeletedAt:    time.Now().Format(time.RFC3339),
		DeletedByKey: caller.ownerKey(), DeletedBy: caller.ownerName(),
	}
	if hasOwner {
		meta.OwnerKey, meta.Owner = ownerRec.Key, ownerRec.Name
	}
	if info.IsDir() {
		prefix := rel + "/"
		for key, rec := range owners {
			if strings.HasPrefix(key, prefix) {
				if meta.SubtreeOwners == nil {
					meta.SubtreeOwners = map[string]ownerRecord{}
				}
				meta.SubtreeOwners[strings.TrimPrefix(key, prefix)] = rec
			}
		}
	}
	payload := filepath.Join(trashDir(), meta.ID+".payload")
	if err := moveNoOverwrite(abs, payload, info.IsDir()); err != nil {
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}
	metaBytes, merr := json.Marshal(meta)
	if merr == nil {
		metaTmp := filepath.Join(trashDir(), meta.ID+".json.tmp")
		if merr = os.WriteFile(metaTmp, metaBytes, 0o600); merr == nil {
			merr = os.Rename(metaTmp, filepath.Join(trashDir(), meta.ID+".json"))
		}
	}
	if merr != nil {
		// 元数据写不进去的回收站项恢复不了：尽量移回原位再报错。
		_ = moveNoOverwrite(payload, abs, info.IsDir())
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}
	dropOwnerSubtree(owners, rel)
	_ = saveOwnersLocked(owners)
	addOp("删除小主机文件（进回收站）：" + rel + "（" + caller.ownerName() + "）")
	writeJSON(w, map[string]any{"ok": true, "path": rel,
		"trashed": true, "trash_id": meta.ID})
}

// ---------- 配额与磁盘保护 ----------

// filesMu 串行化文件写操作（上传/建夹/改名/删除/回收站/所有者表）：
// 防并发同名上传互相覆盖、并发上传一起绕过配额、所有者表写坏。
// 读操作（列表/下载/搜索）不持锁。
var filesMu sync.Mutex

var (
	uploadReserveMu sync.Mutex
	uploadReserved  int64
)

func addUploadReserved(delta int64) {
	uploadReserveMu.Lock()
	uploadReserved += delta
	if uploadReserved < 0 {
		uploadReserved = 0
	}
	uploadReserveMu.Unlock()
}

func currentUploadReserved() int64 {
	uploadReserveMu.Lock()
	v := uploadReserved
	uploadReserveMu.Unlock()
	return v
}

// filesQuotaBytes 文件总量配额：FAMILY_NAS_FILES_QUOTA_MB（MB），
// 默认 0=不限（NAS 本就是存文件的，默认限额可能误伤已有大库）；
// 设置后上传总量（含回收站）不得超过。磁盘写满另有最低空闲保留兜底。
func filesQuotaBytes() int64 {
	if v := strings.TrimSpace(os.Getenv("FAMILY_NAS_FILES_QUOTA_MB")); v != "" {
		if mb, err := strconv.ParseInt(v, 10, 64); err == nil && mb >= 0 {
			return mb << 20
		}
	}
	return 0
}

// minFreeBytes 上传后至少保留的磁盘空闲：FAMILY_NAS_MIN_FREE_MB，默认 256MB，
// 设 0 关闭。防文件/媒体把系统盘写满导致小主机起不来。
func minFreeBytes() int64 {
	if v := strings.TrimSpace(os.Getenv("FAMILY_NAS_MIN_FREE_MB")); v != "" {
		if mb, err := strconv.ParseInt(v, 10, 64); err == nil && mb >= 0 {
			return mb << 20
		}
	}
	return 256 << 20
}

// freeSpaceLimit 返回在保留最低空闲的前提下 dir 所在盘还能写多少字节。
func freeSpaceLimit(dir string) (int64, bool) {
	reserve := minFreeBytes()
	if reserve <= 0 {
		return 0, false
	}
	_, free, ok := diskSpace(dir)
	if !ok {
		return 0, false
	}
	if free <= reserve {
		return 0, true
	}
	return free - reserve, true
}

// filesUsageBytes 统计文件根目录总占用（含回收站与隐藏临时文件，
// 它们都真实占盘）。不设遍历上限：设上限会被大量小文件绕过配额；
// 仅在设置了配额时调用。符号链接只计链接本身，不跟随。
func filesUsageBytes() int64 {
	var total int64
	_ = filepath.WalkDir(nasFilesRoot(), func(_ string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, ierr := d.Info(); ierr == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}

// cleanupStaleTmp 删除 dir 下超过 1 小时的临时文件（崩溃/断电残留）。
// suffix 为 ".tmp" 时匹配 *.tmp；为 ".upload-" 时匹配上传临时文件。
func cleanupStaleTmp(dir, marker string) {
	des, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-time.Hour)
	for _, de := range des {
		name := de.Name()
		match := strings.HasSuffix(name, marker) || strings.HasPrefix(name, marker)
		if !match || de.IsDir() {
			continue
		}
		if info, err := de.Info(); err == nil && info.ModTime().Before(cutoff) {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}

// moveNoOverwrite 把 src 移到 dst，dst 已存在时返回 os.ErrExist，绝不覆盖。
// 普通文件/链接用硬链接+删源实现原子排他（同目录必同文件系统；
// FAT 等不支持硬链接时退回查存在+改名，写操作已串行化）。
func moveNoOverwrite(src, dst string, isDir bool) error {
	if !isDir {
		if err := os.Link(src, dst); err == nil {
			return os.Remove(src)
		} else if os.IsExist(err) {
			return os.ErrExist
		}
		// 硬链接不支持（如 FAT/exFAT、符号链接在部分平台）：退回改名。
	}
	if _, err := os.Lstat(dst); err == nil {
		return os.ErrExist
	}
	return movePath(src, dst, isDir)
}

// movePath 改名移动；跨文件系统（根内挂载了别的盘）时文件退回复制+删除。
func movePath(src, dst string, isDir bool) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	} else if isDir {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		_ = in.Close()
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	_ = in.Close()
	if copyErr != nil || closeErr != nil {
		_ = os.Remove(dst)
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	}
	return os.Remove(src)
}

// ---------- 文件所有者（每用户 ACL） ----------

const ownersFileName = ".owners.json"

type ownerRecord struct {
	Key         string `json:"key"`  // member:<id> / pairing
	Name        string `json:"name"` // 显示名
	Size        int64  `json:"size,omitempty"`
	ModUnixNano int64  `json:"mod_unix_nano,omitempty"`
	IsDir       bool   `json:"is_dir,omitempty"`
}

func ownersPath() string { return filepath.Join(nasFilesRoot(), ownersFileName) }

// loadOwnersLocked 读所有者表（调用方须持 filesMu）。
// 表损坏时隔离保留并按无主处理（删除仍进回收站，不丢数据），不砖文件服务。
func loadOwnersLocked() map[string]ownerRecord {
	owners := map[string]ownerRecord{}
	b, err := os.ReadFile(ownersPath())
	if err != nil {
		return owners
	}
	if json.Unmarshal(b, &owners) != nil || owners == nil {
		_ = os.Rename(ownersPath(),
			ownersPath()+".corrupt-"+time.Now().Format("20060102150405"))
		return map[string]ownerRecord{}
	}
	return owners
}

func saveOwnersLocked(owners map[string]ownerRecord) error {
	b, err := json.Marshal(owners)
	if err != nil {
		return err
	}
	tmp := ownersPath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, ownersPath()); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	syncDir(nasFilesRoot())
	return nil
}

// ownerRecordFor 返回 rel 的有效所有者记录。文件记录带大小+修改时间，
// 经 Samba 改过/同名重建的文件记录失效，按无主处理，避免旧记录误锁新文件。
func ownerRecordFor(owners map[string]ownerRecord, rel string, info os.FileInfo) (ownerRecord, bool) {
	rec, ok := owners[rel]
	if !ok || rec.Key == "" {
		return ownerRecord{}, false
	}
	if info != nil && !rec.IsDir && !info.IsDir() {
		if rec.Size != info.Size() || rec.ModUnixNano != info.ModTime().UnixNano() {
			return ownerRecord{}, false
		}
	}
	return rec, true
}

// canModifyCaller 成员只能删除/重命名自己上传的；无主文件（旧数据/Samba
// 放入）任何成员可操作（删除进回收站可恢复）；配对令牌不受限。
// 目录还要看子树：里面有别人文件时成员不能整目录删/改名。
func canModifyCaller(caller chatCaller, owners map[string]ownerRecord,
	rel string, info os.FileInfo) bool {
	if caller.Pairing {
		return true
	}
	if rec, ok := ownerRecordFor(owners, rel, info); ok && rec.Key != caller.ownerKey() {
		return false
	}
	if info != nil && info.IsDir() {
		prefix := rel + "/"
		for key, rec := range owners {
			if !strings.HasPrefix(key, prefix) || rec.Key == caller.ownerKey() {
				continue
			}
			// 记录对应的文件已不存在（Samba 删的）则忽略，不误锁目录。
			if _, err := os.Lstat(filepath.Join(nasFilesRoot(),
				filepath.FromSlash(key))); err == nil {
				return false
			}
		}
	}
	return true
}

func recordOwnerLocked(owners map[string]ownerRecord, rel string,
	caller chatCaller, info os.FileInfo) {
	rec := ownerRecord{Key: caller.ownerKey(), Name: caller.ownerName()}
	if info != nil {
		rec.IsDir = info.IsDir()
		if !info.IsDir() {
			rec.Size = info.Size()
			rec.ModUnixNano = info.ModTime().UnixNano()
		}
	}
	owners[rel] = rec
}

// dropOwnerSubtree 删除 rel 及其子树的所有者记录，返回 rel 本身的记录。
func dropOwnerSubtree(owners map[string]ownerRecord, rel string) (ownerRecord, bool) {
	rec, ok := owners[rel]
	prefix := rel + "/"
	for key := range owners {
		if key == rel || strings.HasPrefix(key, prefix) {
			delete(owners, key)
		}
	}
	return rec, ok
}

func renameOwnerSubtree(owners map[string]ownerRecord, oldRel, newRel string) {
	prefix := oldRel + "/"
	for key, rec := range owners {
		if key == oldRel {
			delete(owners, key)
			owners[newRel] = rec
		} else if strings.HasPrefix(key, prefix) {
			delete(owners, key)
			owners[newRel+"/"+strings.TrimPrefix(key, prefix)] = rec
		}
	}
}

// annotateOwners 给条目填 Owner 显示名（列表/最近/搜索用）。
func annotateOwners(entries []fileEntry) {
	filesMu.Lock()
	owners := loadOwnersLocked()
	filesMu.Unlock()
	if len(owners) == 0 {
		return
	}
	for i := range entries {
		if entries[i].MediaID != "" {
			continue
		}
		if rec, ok := owners[entries[i].Path]; ok && rec.Key != "" {
			if !rec.IsDir && !entries[i].IsDir {
				if rec.Size != entries[i].Size {
					continue
				}
				if rec.ModUnixNano != 0 && entries[i].Modified != "" {
					if mt, err := time.Parse(time.RFC3339, entries[i].Modified); err == nil &&
						mt.Unix() != time.Unix(0, rec.ModUnixNano).Unix() {
						continue
					}
				}
			}
			entries[i].Owner = rec.Name
		}
	}
}

// ---------- 回收站（软删除） ----------

const trashDirName = ".trash"

type trashMeta struct {
	ID            string                 `json:"id"`
	Name          string                 `json:"name"`
	OriginalPath  string                 `json:"original_path"`
	IsDir         bool                   `json:"is_dir"`
	Size          int64                  `json:"size"`
	DeletedAt     string                 `json:"deleted_at"` // RFC3339
	DeletedByKey  string                 `json:"deleted_by_key"`
	DeletedBy     string                 `json:"deleted_by"`
	OwnerKey      string                 `json:"owner_key,omitempty"`
	Owner         string                 `json:"owner,omitempty"`
	SubtreeOwners map[string]ownerRecord `json:"subtree_owners,omitempty"`
}

func trashDir() string { return filepath.Join(nasFilesRoot(), trashDirName) }

func trashRetentionDays() int {
	if v := strings.TrimSpace(os.Getenv("FAMILY_NAS_TRASH_DAYS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return n
		}
	}
	return 30
}

func validTrashID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for _, c := range id {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func loadTrashMetasLocked() []trashMeta {
	des, err := os.ReadDir(trashDir())
	if err != nil {
		return nil
	}
	out := []trashMeta{}
	for _, de := range des {
		if !strings.HasSuffix(de.Name(), ".json") {
			continue
		}
		var meta trashMeta
		b, err := os.ReadFile(filepath.Join(trashDir(), de.Name()))
		if err != nil || json.Unmarshal(b, &meta) != nil || !validTrashID(meta.ID) {
			continue
		}
		out = append(out, meta)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].DeletedAt > out[j].DeletedAt })
	return out
}

// trashVisibleTo 成员只能看/恢复/清理自己删的或自己拥有的回收站项。
func trashVisibleTo(caller chatCaller, meta trashMeta) bool {
	if caller.Pairing {
		return true
	}
	key := caller.ownerKey()
	return meta.DeletedByKey == key || meta.OwnerKey == key
}

func purgeTrashItemLocked(meta trashMeta) {
	_ = os.RemoveAll(filepath.Join(trashDir(), meta.ID+".payload"))
	_ = os.Remove(filepath.Join(trashDir(), meta.ID+".json"))
}

// purgeExpiredTrashLocked 清理超过保留期的回收站项（调用方持 filesMu）。
func purgeExpiredTrashLocked() {
	days := trashRetentionDays()
	if days <= 0 {
		return
	}
	cutoff := time.Now().AddDate(0, 0, -days)
	for _, meta := range loadTrashMetasLocked() {
		if t, err := time.Parse(time.RFC3339, meta.DeletedAt); err == nil && t.Before(cutoff) {
			purgeTrashItemLocked(meta)
		}
	}
}

func handleFilesTrashList(w http.ResponseWriter, r *http.Request, caller chatCaller) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	filesMu.Lock()
	purgeExpiredTrashLocked()
	metas := loadTrashMetasLocked()
	filesMu.Unlock()
	out := []trashMeta{}
	for _, meta := range metas {
		if trashVisibleTo(caller, meta) {
			meta.DeletedByKey, meta.OwnerKey, meta.SubtreeOwners = "", "", nil // 内部身份键不外发
			out = append(out, meta)
			if len(out) >= 500 {
				break
			}
		}
	}
	writeJSON(w, map[string]any{"ok": true, "entries": out,
		"retention_days": trashRetentionDays()})
}

type trashOpReq struct {
	ID string `json:"id"`
}

func decodeTrashOp(w http.ResponseWriter, r *http.Request) (trashOpReq, bool) {
	var req trashOpReq
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return req, false
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req) != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return req, false
	}
	req.ID = strings.TrimSpace(req.ID)
	return req, true
}

func handleFilesTrashRestore(w http.ResponseWriter, r *http.Request, caller chatCaller) {
	req, ok := decodeTrashOp(w, r)
	if !ok {
		return
	}
	if !validTrashID(req.ID) {
		http.Error(w, "bad request: invalid trash id", http.StatusBadRequest)
		return
	}
	filesMu.Lock()
	defer filesMu.Unlock()
	var meta trashMeta
	b, err := os.ReadFile(filepath.Join(trashDir(), req.ID+".json"))
	if err != nil || json.Unmarshal(b, &meta) != nil || meta.ID != req.ID {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if !trashVisibleTo(caller, meta) {
		http.Error(w, "forbidden: not your trashed file", http.StatusForbidden)
		return
	}
	origRel, err := cleanNASRel(meta.OriginalPath)
	if err != nil || origRel == "" || isCategoryRoot(origRel) {
		http.Error(w, "bad request: invalid original path", http.StatusBadRequest)
		return
	}
	name := path.Base(origRel)
	if !meta.IsDir && blockedFileExt[strings.ToLower(filepath.Ext(name))] {
		// 与上传/重命名一致：可执行文件不经回收站回流（只能彻底清理）。
		http.Error(w, "forbidden: executable files cannot be restored", http.StatusForbidden)
		return
	}
	root := nasFilesRoot()
	parentRel := path.Dir(origRel)
	parentAbs := root
	if parentRel != "." && parentRel != "" {
		parentAbs = filepath.Join(root, filepath.FromSlash(parentRel))
		if err := os.MkdirAll(parentAbs, 0o755); err != nil {
			http.Error(w, "server error", http.StatusInternalServerError)
			return
		}
		real, err := filepath.EvalSymlinks(parentAbs)
		if err != nil || (real != root &&
			!strings.HasPrefix(real, root+string(filepath.Separator))) {
			http.Error(w, "bad request: original folder unavailable", http.StatusBadRequest)
			return
		}
		parentAbs = real
		if relToRoot, rerr := filepath.Rel(root, real); rerr == nil {
			parentRel = filepath.ToSlash(relToRoot)
			if parentRel == "." {
				parentRel = ""
			}
		}
	} else {
		parentRel = ""
	}
	// 原位置已有同名文件时自动改名不覆盖（与上传一致）。
	finalName := name
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 1; ; i++ {
		if _, err := os.Lstat(filepath.Join(parentAbs, finalName)); os.IsNotExist(err) {
			break
		}
		finalName = fmt.Sprintf("%s (%d)%s", stem, i, ext)
		if i > 999 {
			http.Error(w, "too many files with same name", http.StatusConflict)
			return
		}
	}
	payload := filepath.Join(trashDir(), meta.ID+".payload")
	dst := filepath.Join(parentAbs, finalName)
	if err := moveNoOverwrite(payload, dst, meta.IsDir); err != nil {
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}
	_ = os.Remove(filepath.Join(trashDir(), meta.ID+".json"))
	rel := finalName
	if parentRel != "" {
		rel = parentRel + "/" + finalName
	}
	info, _ := os.Stat(dst)
	owners := loadOwnersLocked()
	if meta.OwnerKey != "" {
		rec := ownerRecord{Key: meta.OwnerKey, Name: meta.Owner, IsDir: meta.IsDir}
		if info != nil && !info.IsDir() {
			rec.Size = info.Size()
			rec.ModUnixNano = info.ModTime().UnixNano()
		}
		owners[rel] = rec
	} else {
		recordOwnerLocked(owners, rel, caller, info)
	}
	if meta.IsDir && len(meta.SubtreeOwners) > 0 {
		for sub, rec := range meta.SubtreeOwners {
			if sub != "" && !strings.HasPrefix(sub, "/") && !strings.Contains(sub, "..") {
				owners[rel+"/"+sub] = rec
			}
		}
	}
	_ = saveOwnersLocked(owners)
	addOp("从回收站恢复文件：" + rel)
	entry := entryOf(dst, rel, info)
	entry.Owner = owners[rel].Name
	writeJSON(w, map[string]any{"ok": true, "entry": entry})
}

func handleFilesTrashPurge(w http.ResponseWriter, r *http.Request, caller chatCaller) {
	req, ok := decodeTrashOp(w, r)
	if !ok {
		return
	}
	filesMu.Lock()
	defer filesMu.Unlock()
	if req.ID == "all" {
		n := 0
		for _, meta := range loadTrashMetasLocked() {
			if trashVisibleTo(caller, meta) {
				purgeTrashItemLocked(meta)
				n++
			}
		}
		addOp(fmt.Sprintf("清空回收站（%d 项）", n))
		writeJSON(w, map[string]any{"ok": true, "purged": n})
		return
	}
	if !validTrashID(req.ID) {
		http.Error(w, "bad request: invalid trash id", http.StatusBadRequest)
		return
	}
	for _, meta := range loadTrashMetasLocked() {
		if meta.ID == req.ID {
			if !trashVisibleTo(caller, meta) {
				http.Error(w, "forbidden: not your trashed file", http.StatusForbidden)
				return
			}
			purgeTrashItemLocked(meta)
			addOp("彻底删除回收站文件：" + meta.OriginalPath)
			writeJSON(w, map[string]any{"ok": true, "purged": 1})
			return
		}
	}
	http.Error(w, "not found", http.StatusNotFound)
}
