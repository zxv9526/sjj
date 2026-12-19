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
// 改名不覆盖；删除分类文件夹本身被拒绝。

import (
	"encoding/json"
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

// resolveNASPath 把客户端相对路径解析为根目录内的绝对路径。
// mustExist 时目标须存在；否则校验其父目录。拒绝隐藏文件与符号链接逃逸。
func resolveNASPath(rel string, mustExist bool) (abs, cleanRel string, err error) {
	root := nasFilesRoot()
	rel = strings.ReplaceAll(strings.TrimSpace(rel), "\\", "/")
	rel = strings.Trim(rel, "/")
	if rel == "." {
		rel = ""
	}
	if rel != "" {
		for _, seg := range strings.Split(rel, "/") {
			if seg == "" || seg == "." || seg == ".." || strings.HasPrefix(seg, ".") {
				return "", "", fmt.Errorf("bad path")
			}
		}
	}
	cleanRel = path.Clean("/" + rel)
	cleanRel = strings.TrimPrefix(cleanRel, "/")
	if cleanRel == "." {
		cleanRel = ""
	}
	abs = filepath.Join(root, filepath.FromSlash(cleanRel))
	// 符号链接逃逸校验：解析已存在部分（目标或父目录）的真实路径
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
	} else {
		abs = filepath.Join(real, filepath.Base(abs))
	}
	return abs, cleanRel, nil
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
	if _, ok := chatAuth(r); !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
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
		writeJSON(w, map[string]any{"ok": true, "storage": storageInfo()})
	case "/recent":
		handleFilesRecent(w, r)
	case "/search":
		handleFilesSearch(w, r)
	case "/download":
		handleFilesDownload(w, r)
	case "/upload":
		handleFilesUpload(w, r)
	case "/mkdir":
		handleFilesMkdir(w, r)
	case "/rename":
		handleFilesRename(w, r)
	case "/delete":
		handleFilesDelete(w, r)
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
			MediaID: meta.ID,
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

func handleFilesUpload(w http.ResponseWriter, r *http.Request) {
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
	var src io.Reader
	var name string
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		r.Body = http.MaxBytesReader(w, r.Body, maxNASFileBytes+(1<<20))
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
	// 同名不覆盖：自动加 (1)(2)…
	finalName := name
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 1; ; i++ {
		if _, err := os.Lstat(filepath.Join(dirAbs, finalName)); os.IsNotExist(err) {
			break
		}
		finalName = fmt.Sprintf("%s (%d)%s", stem, i, ext)
		if i > 999 {
			http.Error(w, "too many files with same name", http.StatusConflict)
			return
		}
	}
	tmpPath := filepath.Join(dirAbs, ".upload-"+randToken()+".tmp")
	out, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}
	size, copyErr := io.Copy(out, io.LimitReader(src, maxNASFileBytes+1))
	closeErr := out.Close()
	if copyErr != nil || closeErr != nil || size == 0 || size > maxNASFileBytes {
		_ = os.Remove(tmpPath)
		if size > maxNASFileBytes {
			http.Error(w, "file too large: max 2GB", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, "bad request: empty or unreadable file", http.StatusBadRequest)
		}
		return
	}
	finalPath := filepath.Join(dirAbs, finalName)
	if err := os.Rename(tmpPath, finalPath); err != nil {
		_ = os.Remove(tmpPath)
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}
	rel := finalName
	if dirRel != "" {
		rel = dirRel + "/" + finalName
	}
	addOp("文件上传到小主机：" + rel)
	info, _ := os.Stat(finalPath)
	writeJSON(w, map[string]any{"ok": true, "entry": entryOf(finalPath, rel, info)})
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

func handleFilesMkdir(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeFileOp(w, r)
	if !ok {
		return
	}
	name := strings.TrimSpace(req.Name)
	if !validFileName(name) {
		http.Error(w, "bad request: invalid folder name", http.StatusBadRequest)
		return
	}
	dirAbs, dirRel, err := resolveNASPath(req.Path, true)
	if err != nil {
		http.Error(w, "folder not found", http.StatusNotFound)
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
	writeJSON(w, map[string]any{"ok": true, "entry": entryOf(target, rel, info)})
}

func handleFilesRename(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeFileOp(w, r)
	if !ok {
		return
	}
	newName := strings.TrimSpace(req.NewName)
	if !validFileName(newName) {
		http.Error(w, "bad request: invalid name", http.StatusBadRequest)
		return
	}
	abs, rel, err := resolveNASPath(req.Path, true)
	if err != nil || rel == "" {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if isCategoryRoot(rel) {
		http.Error(w, "category folder cannot be renamed", http.StatusForbidden)
		return
	}
	if blockedFileExt[strings.ToLower(filepath.Ext(newName))] {
		http.Error(w, "bad request: executable files not allowed", http.StatusBadRequest)
		return
	}
	target := filepath.Join(filepath.Dir(abs), newName)
	if _, err := os.Lstat(target); err == nil {
		http.Error(w, "already exists", http.StatusConflict)
		return
	}
	if err := os.Rename(abs, target); err != nil {
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}
	newRel := newName
	if parent := path.Dir(rel); parent != "." {
		newRel = parent + "/" + newName
	}
	info, _ := os.Stat(target)
	writeJSON(w, map[string]any{"ok": true, "entry": entryOf(target, newRel, info)})
}

func isCategoryRoot(rel string) bool {
	for _, c := range nasCategories {
		if rel == c.Dir {
			return true
		}
	}
	return false
}

func handleFilesDelete(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeFileOp(w, r)
	if !ok {
		return
	}
	abs, rel, err := resolveNASPath(req.Path, true)
	if err != nil || rel == "" {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if isCategoryRoot(rel) {
		http.Error(w, "category folder cannot be deleted", http.StatusForbidden)
		return
	}
	if err := os.RemoveAll(abs); err != nil {
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}
	addOp("删除小主机文件：" + rel)
	writeJSON(w, map[string]any{"ok": true, "path": rel})
}
