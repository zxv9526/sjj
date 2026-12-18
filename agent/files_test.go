package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func setupFilesTest(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("FAMILY_NAS_FILES_DIR", dir)
	filesRootOnce = sync.Once{}
	filesRoot = ""
	chatStateDir = dir
	token = "test-pairing-token-0123456789"
	// addOp 依赖 UI 状态，测试里确保不 panic 即可
	root := nasFilesRoot()
	if root == "" {
		t.Fatal("empty files root")
	}
	return root
}

func filesReq(method, target, body string, auth bool) *httptest.ResponseRecorder {
	var r *http.Request
	if body != "" {
		r = httptest.NewRequest(method, target, strings.NewReader(body))
	} else {
		r = httptest.NewRequest(method, target, nil)
	}
	if auth {
		r.Header.Set("X-Agent-Token", token)
	}
	w := httptest.NewRecorder()
	handleFiles(w, r)
	return w
}

func TestFilesFlow(t *testing.T) {
	root := setupFilesTest(t)

	// 未鉴权拒绝
	if w := filesReq("GET", "/api/files", "", false); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauth code=%d", w.Code)
	}
	// 根列表含分类文件夹与容量
	w := filesReq("GET", "/api/files", "", true)
	if w.Code != 200 {
		t.Fatalf("list code=%d body=%s", w.Code, w.Body)
	}
	var list struct {
		Entries []fileEntry    `json:"entries"`
		Storage map[string]any `json:"storage"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Entries) != len(nasCategories) {
		t.Fatalf("root entries=%d want %d", len(list.Entries), len(nasCategories))
	}
	if list.Storage["total_bytes"] == nil {
		t.Fatal("storage missing total_bytes")
	}

	// 上传中文名文件到 文档/
	r := httptest.NewRequest("POST", "/api/files/upload?path="+url.QueryEscape("文档"),
		strings.NewReader("hello nas"))
	r.Header.Set("X-Agent-Token", token)
	r.Header.Set("X-File-Name", url.PathEscape("家庭账本.txt"))
	w = httptest.NewRecorder()
	handleFiles(w, r)
	if w.Code != 200 {
		t.Fatalf("upload code=%d body=%s", w.Code, w.Body)
	}
	if _, err := os.Stat(filepath.Join(root, "文档", "家庭账本.txt")); err != nil {
		t.Fatal(err)
	}
	// 同名上传自动改名不覆盖
	r = httptest.NewRequest("POST", "/api/files/upload?path="+url.QueryEscape("文档"),
		strings.NewReader("second"))
	r.Header.Set("X-Agent-Token", token)
	r.Header.Set("X-File-Name", url.PathEscape("家庭账本.txt"))
	w = httptest.NewRecorder()
	handleFiles(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "家庭账本 (1).txt") {
		t.Fatalf("dup upload code=%d body=%s", w.Code, w.Body)
	}
	// 可执行文件拒绝
	r = httptest.NewRequest("POST", "/api/files/upload", strings.NewReader("MZ"))
	r.Header.Set("X-Agent-Token", token)
	r.Header.Set("X-File-Name", "evil.exe")
	w = httptest.NewRecorder()
	handleFiles(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("exe upload code=%d", w.Code)
	}

	// 下载
	w = filesReq("GET", "/api/files/download?path="+url.QueryEscape("文档/家庭账本.txt"), "", true)
	if w.Code != 200 || w.Body.String() != "hello nas" {
		t.Fatalf("download code=%d body=%q", w.Code, w.Body)
	}
	// 路径穿越拒绝
	for _, p := range []string{"../chat.json", "文档/../../etc/passwd", "/etc/passwd", ".hidden"} {
		w = filesReq("GET", "/api/files/download?path="+url.QueryEscape(p), "", true)
		if w.Code == 200 {
			t.Fatalf("traversal %q allowed", p)
		}
	}
	// 符号链接逃逸拒绝
	outside := filepath.Join(t.TempDir(), "secret.txt")
	_ = os.WriteFile(outside, []byte("secret"), 0o600)
	if err := os.Symlink(outside, filepath.Join(root, "文档", "link.txt")); err == nil {
		w = filesReq("GET", "/api/files/download?path="+url.QueryEscape("文档/link.txt"), "", true)
		if w.Code == 200 {
			t.Fatal("symlink escape allowed")
		}
	}

	// 新建文件夹 / 重命名 / 搜索 / 最近 / 删除
	w = filesReq("POST", "/api/files/mkdir", `{"path":"照片","name":"2026春节"}`, true)
	if w.Code != 200 {
		t.Fatalf("mkdir code=%d body=%s", w.Code, w.Body)
	}
	w = filesReq("POST", "/api/files/rename",
		`{"path":"文档/家庭账本.txt","new_name":"账本2026.txt"}`, true)
	if w.Code != 200 {
		t.Fatalf("rename code=%d body=%s", w.Code, w.Body)
	}
	w = filesReq("GET", "/api/files/search?q="+url.QueryEscape("账本"), "", true)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "账本2026.txt") {
		t.Fatalf("search code=%d body=%s", w.Code, w.Body)
	}
	w = filesReq("GET", "/api/files/recent", "", true)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "账本2026.txt") {
		t.Fatalf("recent code=%d body=%s", w.Code, w.Body)
	}
	// 分类文件夹不可删
	w = filesReq("POST", "/api/files/delete", `{"path":"照片"}`, true)
	if w.Code != http.StatusForbidden {
		t.Fatalf("delete category code=%d", w.Code)
	}
	w = filesReq("POST", "/api/files/delete", `{"path":"文档/账本2026.txt"}`, true)
	if w.Code != 200 {
		t.Fatalf("delete code=%d body=%s", w.Code, w.Body)
	}
	if _, err := os.Stat(filepath.Join(root, "文档", "账本2026.txt")); !os.IsNotExist(err) {
		t.Fatal("file still exists after delete")
	}
}
