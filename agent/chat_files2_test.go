package main

// 第二轮修复测试：暂停时配对令牌拒绝而成员放行、成员令牌哈希/迁移/撤销、
// 文件配额、回收站、每用户 ACL、符号链接删除不跟随。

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

// setupChatFiles2Test 隔离状态目录与文件根目录，恢复全局开关。
func setupChatFiles2Test(t *testing.T) (stateDir, filesRoot string) {
	t.Helper()
	stateDir = t.TempDir()
	filesRoot = t.TempDir()
	t.Setenv("FAMILY_NAS_FILES_DIR", filesRoot)
	t.Setenv("FAMILY_NAS_MIN_FREE_MB", "0") // 测试机磁盘空闲不可控，关保留
	filesRootOnce = sync.Once{}
	filesRoot = ""
	chatStateDir = stateDir
	chatCache = nil
	chatLoadBroken = false
	token = "test-pairing-token-0123456789"
	setRemoteEnabled(true)
	t.Cleanup(func() {
		setRemoteEnabled(true)
		chatCache = nil
		chatLoadBroken = false
	})
	return stateDir, nasFilesRoot()
}

func joinMember(t *testing.T, name string) string {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/api/members",
		strings.NewReader(`{"name":"`+name+`"}`))
	r.Header.Set("X-Agent-Token", token)
	w := httptest.NewRecorder()
	handleChatMembers(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("join %s code=%d body=%s", name, w.Code, w.Body)
	}
	var out struct {
		FamilyToken string `json:"family_token"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || out.FamilyToken == "" {
		t.Fatalf("join %s bad response %s", name, w.Body)
	}
	return out.FamilyToken
}

func chatReq(handler http.HandlerFunc, method, target, body, familyToken string, pairing bool) *httptest.ResponseRecorder {
	var r *http.Request
	if body != "" {
		r = httptest.NewRequest(method, target, strings.NewReader(body))
	} else {
		r = httptest.NewRequest(method, target, nil)
	}
	if pairing {
		r.Header.Set("X-Agent-Token", token)
	}
	if familyToken != "" {
		r.Header.Set("X-Family-Token", familyToken)
	}
	w := httptest.NewRecorder()
	handler(w, r)
	return w
}

// 暂停远程控制：配对令牌读写聊天/文件全拒（403），成员令牌不受影响。
func TestPausedPairingBlockedMemberAllowed(t *testing.T) {
	setupChatFiles2Test(t)
	member := joinMember(t, "妈妈")

	setRemoteEnabled(false)
	defer setRemoteEnabled(true)

	// 配对令牌：读消息、发消息、成员列表、加成员、文件列表、上传全拒。
	if w := chatReq(handleChatMessages, "GET", "/api/messages", "", "", true); w.Code != http.StatusForbidden {
		t.Fatalf("paused pairing read messages code=%d", w.Code)
	}
	if w := chatReq(handleChatMessages, "POST", "/api/messages", `{"from":"妈妈","text":"hi"}`, "", true); w.Code != http.StatusForbidden {
		t.Fatalf("paused pairing post message code=%d", w.Code)
	}
	if w := chatReq(handleChatMembers, "GET", "/api/members", "", "", true); w.Code != http.StatusForbidden {
		t.Fatalf("paused pairing list members code=%d", w.Code)
	}
	if w := chatReq(handleChatMembers, "POST", "/api/members", `{"name":"爸爸"}`, "", true); w.Code != http.StatusForbidden {
		t.Fatalf("paused pairing join code=%d", w.Code)
	}
	if w := chatReq(handleFiles, "GET", "/api/files", "", "", true); w.Code != http.StatusForbidden {
		t.Fatalf("paused pairing list files code=%d", w.Code)
	}
	if w := chatReq(handleChatMediaGet, "GET", "/api/media/"+strings.Repeat("a", 32), "", "", true); w.Code != http.StatusForbidden {
		t.Fatalf("paused pairing media get code=%d", w.Code)
	}

	// 成员令牌：照常发/读消息、用文件。
	if w := chatReq(handleChatMessages, "POST", "/api/messages", `{"text":"在家"}`, member, false); w.Code != http.StatusOK {
		t.Fatalf("member post while paused code=%d body=%s", w.Code, w.Body)
	}
	if w := chatReq(handleChatMessages, "GET", "/api/messages", "", member, false); w.Code != http.StatusOK ||
		!strings.Contains(w.Body.String(), "在家") {
		t.Fatalf("member read while paused code=%d body=%s", w.Code, w.Body)
	}
	if w := chatReq(handleFiles, "GET", "/api/files", "", member, false); w.Code != http.StatusOK {
		t.Fatalf("member files while paused code=%d", w.Code)
	}
	// 同时带两种令牌时以成员身份放行。
	if w := chatReq(handleChatMessages, "GET", "/api/messages", "", member, true); w.Code != http.StatusOK {
		t.Fatalf("member+pairing while paused code=%d", w.Code)
	}

	// 恢复后配对令牌恢复可用。
	setRemoteEnabled(true)
	if w := chatReq(handleChatMessages, "GET", "/api/messages", "", "", true); w.Code != http.StatusOK {
		t.Fatalf("pairing after resume code=%d", w.Code)
	}
}

// 成员令牌只存哈希；旧明文 chat.json 自动迁移且令牌仍可用，备份不留明文。
func TestMemberTokenHashStorageAndMigration(t *testing.T) {
	stateDir, _ := setupChatFiles2Test(t)
	member := joinMember(t, "爸爸")

	b, err := os.ReadFile(filepath.Join(stateDir, "chat.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), member) {
		t.Fatal("chat.json contains plaintext member token")
	}
	if !strings.Contains(string(b), memberTokenHash(member)) {
		t.Fatal("chat.json missing token hash")
	}

	// 旧格式明文文件迁移。
	legacy := `{"next_id":1,"messages":[],"members":[{"name":"奶奶","token":"legacy-token-0123456789","joined":"2026-01-01T00:00:00Z"}]}`
	if err := os.WriteFile(filepath.Join(stateDir, "chat.json"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	chatCache = nil
	r := httptest.NewRequest("GET", "/api/messages", nil)
	r.Header.Set("X-Family-Token", "legacy-token-0123456789")
	if name, ok := chatAuth(r); !ok || name != "奶奶" {
		t.Fatalf("legacy token rejected after migration: %q %v", name, ok)
	}
	for _, f := range []string{"chat.json", "chat.json.bak"} {
		b, err := os.ReadFile(filepath.Join(stateDir, f))
		if err == nil && strings.Contains(string(b), "legacy-token-0123456789") {
			t.Fatalf("%s still contains plaintext legacy token", f)
		}
	}
}

// 撤销成员：配对令牌可撤销任何人，成员只能撤销自己，撤销后令牌立即失效。
func TestMemberRevoke(t *testing.T) {
	setupChatFiles2Test(t)
	dad := joinMember(t, "爸爸")
	mom := joinMember(t, "妈妈")

	// 成员不能撤销别人。
	if w := chatReq(handleChatMembers, "DELETE", "/api/members?name="+url.QueryEscape("爸爸"), "", mom, false); w.Code != http.StatusForbidden {
		t.Fatalf("member revoke other code=%d", w.Code)
	}
	// 配对令牌撤销爸爸。
	if w := chatReq(handleChatMembers, "DELETE", "/api/members?name="+url.QueryEscape("爸爸"), "", "", true); w.Code != http.StatusOK {
		t.Fatalf("pairing revoke code=%d body=%s", w.Code, w.Body)
	}
	if w := chatReq(handleChatMessages, "GET", "/api/messages", "", dad, false); w.Code != http.StatusUnauthorized {
		t.Fatalf("revoked token still works code=%d", w.Code)
	}
	// 重复撤销 404；成员撤销自己成功。
	if w := chatReq(handleChatMembers, "DELETE", "/api/members?name="+url.QueryEscape("爸爸"), "", "", true); w.Code != http.StatusNotFound {
		t.Fatalf("revoke missing code=%d", w.Code)
	}
	if w := chatReq(handleChatMembers, "DELETE", "/api/members?name="+url.QueryEscape("妈妈"), "", mom, false); w.Code != http.StatusOK {
		t.Fatalf("member revoke self code=%d body=%s", w.Code, w.Body)
	}
	// 暂停时配对令牌不能撤销。
	joinMember(t, "爷爷")
	setRemoteEnabled(false)
	defer setRemoteEnabled(true)
	if w := chatReq(handleChatMembers, "DELETE", "/api/members?name="+url.QueryEscape("爷爷"), "", "", true); w.Code != http.StatusForbidden {
		t.Fatalf("paused pairing revoke code=%d", w.Code)
	}
}

func uploadAs(t *testing.T, familyToken string, pairing bool, dir, name, content string) *httptest.ResponseRecorder {
	t.Helper()
	target := "/api/files/upload"
	if dir != "" {
		target += "?path=" + url.QueryEscape(dir)
	}
	r := httptest.NewRequest("POST", target, strings.NewReader(content))
	if pairing {
		r.Header.Set("X-Agent-Token", token)
	}
	if familyToken != "" {
		r.Header.Set("X-Family-Token", familyToken)
	}
	r.Header.Set("X-File-Name", url.PathEscape(name))
	w := httptest.NewRecorder()
	handleFiles(w, r)
	return w
}

// 每用户 ACL：成员只能删/改自己上传的；无主文件任何成员可删（进回收站）。
func TestFileOwnerACL(t *testing.T) {
	_, root := setupChatFiles2Test(t)
	dad := joinMember(t, "爸爸")
	mom := joinMember(t, "妈妈")

	if w := uploadAs(t, dad, false, "文档", "爸爸的.txt", "dad"); w.Code != http.StatusOK {
		t.Fatalf("dad upload code=%d body=%s", w.Code, w.Body)
	}
	// 妈妈不能删/改爸爸的文件。
	if w := chatReq(handleFiles, "POST", "/api/files/delete", `{"path":"文档/爸爸的.txt"}`, mom, false); w.Code != http.StatusForbidden {
		t.Fatalf("mom delete dad file code=%d", w.Code)
	}
	if w := chatReq(handleFiles, "POST", "/api/files/rename", `{"path":"文档/爸爸的.txt","new_name":"改名.txt"}`, mom, false); w.Code != http.StatusForbidden {
		t.Fatalf("mom rename dad file code=%d", w.Code)
	}
	if _, err := os.Stat(filepath.Join(root, "文档", "爸爸的.txt")); err != nil {
		t.Fatal("dad file gone after forbidden ops")
	}
	// 爸爸自己可改名；妈妈仍不能删改名后的。
	if w := chatReq(handleFiles, "POST", "/api/files/rename", `{"path":"文档/爸爸的.txt","new_name":"爸爸改名.txt"}`, dad, false); w.Code != http.StatusOK {
		t.Fatalf("dad rename own code=%d body=%s", w.Code, w.Body)
	}
	if w := chatReq(handleFiles, "POST", "/api/files/delete", `{"path":"文档/爸爸改名.txt"}`, mom, false); w.Code != http.StatusForbidden {
		t.Fatalf("mom delete renamed dad file code=%d", w.Code)
	}
	// 配对令牌（未暂停）不受 ACL 限。
	if w := chatReq(handleFiles, "POST", "/api/files/delete", `{"path":"文档/爸爸改名.txt"}`, "", true); w.Code != http.StatusOK {
		t.Fatalf("pairing delete code=%d body=%s", w.Code, w.Body)
	}
	// 无主文件（Samba 放入）任何成员可删。
	if err := os.WriteFile(filepath.Join(root, "文档", "共享.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if w := chatReq(handleFiles, "POST", "/api/files/delete", `{"path":"文档/共享.txt"}`, mom, false); w.Code != http.StatusOK {
		t.Fatalf("mom delete unowned code=%d body=%s", w.Code, w.Body)
	}
}

// 回收站：删除软删、列表可见性、恢复不覆盖、彻底清理、他人不可见。
func TestTrashFlow(t *testing.T) {
	_, root := setupChatFiles2Test(t)
	dad := joinMember(t, "爸爸")
	mom := joinMember(t, "妈妈")

	if w := uploadAs(t, dad, false, "文档", "报告.txt", "v1"); w.Code != http.StatusOK {
		t.Fatalf("upload code=%d", w.Code)
	}
	w := chatReq(handleFiles, "POST", "/api/files/delete", `{"path":"文档/报告.txt"}`, dad, false)
	if w.Code != http.StatusOK {
		t.Fatalf("delete code=%d body=%s", w.Code, w.Body)
	}
	var del struct {
		Trashed bool   `json:"trashed"`
		TrashID string `json:"trash_id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &del); err != nil || !del.Trashed || del.TrashID == "" {
		t.Fatalf("delete response missing trash info: %s", w.Body)
	}
	if _, err := os.Stat(filepath.Join(root, "文档", "报告.txt")); !os.IsNotExist(err) {
		t.Fatal("file still at original path after delete")
	}
	// 妈妈看不到也恢复不了爸爸的回收站项。
	if w := chatReq(handleFiles, "GET", "/api/files/trash", "", mom, false); strings.Contains(w.Body.String(), "报告.txt") {
		t.Fatalf("mom sees dad trash: %s", w.Body)
	}
	if w := chatReq(handleFiles, "POST", "/api/files/trash/restore", `{"id":"`+del.TrashID+`"}`, mom, false); w.Code != http.StatusForbidden {
		t.Fatalf("mom restore dad trash code=%d", w.Code)
	}
	// 原位置已有同名新文件时恢复自动改名不覆盖。
	if w := uploadAs(t, dad, false, "文档", "报告.txt", "v2"); w.Code != http.StatusOK {
		t.Fatalf("re-upload code=%d", w.Code)
	}
	if w := chatReq(handleFiles, "POST", "/api/files/trash/restore", `{"id":"`+del.TrashID+`"}`, dad, false); w.Code != http.StatusOK ||
		!strings.Contains(w.Body.String(), "报告 (1).txt") {
		t.Fatalf("restore code=%d body=%s", w.Code, w.Body)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "文档", "报告.txt")); string(b) != "v2" {
		t.Fatal("restore overwrote existing file")
	}
	if b, _ := os.ReadFile(filepath.Join(root, "文档", "报告 (1).txt")); string(b) != "v1" {
		t.Fatal("restored content mismatch")
	}
	// 彻底清理：删恢复出的文件再 purge，回收站清空。
	w = chatReq(handleFiles, "POST", "/api/files/delete", `{"path":"文档/报告 (1).txt"}`, dad, false)
	_ = json.Unmarshal(w.Body.Bytes(), &del)
	if w := chatReq(handleFiles, "POST", "/api/files/trash/purge", `{"id":"`+del.TrashID+`"}`, dad, false); w.Code != http.StatusOK {
		t.Fatalf("purge code=%d body=%s", w.Code, w.Body)
	}
	if w := chatReq(handleFiles, "GET", "/api/files/trash", "", dad, false); strings.Contains(w.Body.String(), "报告") {
		t.Fatalf("trash not empty after purge: %s", w.Body)
	}
	// 非法 trash id 拒绝。
	if w := chatReq(handleFiles, "POST", "/api/files/trash/restore", `{"id":"../../chat"}`, dad, false); w.Code != http.StatusBadRequest {
		t.Fatalf("bad trash id code=%d", w.Code)
	}
}

// 文件总量配额：超限 507，回收站占用也计入，清理后可再传。
func TestFilesQuota(t *testing.T) {
	setupChatFiles2Test(t)
	t.Setenv("FAMILY_NAS_FILES_QUOTA_MB", "1")
	dad := joinMember(t, "爸爸")

	big := strings.Repeat("a", 700<<10)
	if w := uploadAs(t, dad, false, "文档", "a.bin", big); w.Code != http.StatusOK {
		t.Fatalf("first upload code=%d body=%s", w.Code, w.Body)
	}
	if w := uploadAs(t, dad, false, "文档", "b.bin", big); w.Code != http.StatusInsufficientStorage {
		t.Fatalf("over-quota upload code=%d body=%s", w.Code, w.Body)
	}
	// 删进回收站仍占配额。
	w := chatReq(handleFiles, "POST", "/api/files/delete", `{"path":"文档/a.bin"}`, dad, false)
	var del struct {
		TrashID string `json:"trash_id"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &del)
	if w := uploadAs(t, dad, false, "文档", "b.bin", big); w.Code != http.StatusInsufficientStorage {
		t.Fatalf("upload with full trash code=%d", w.Code)
	}
	// 彻底清理后可传。
	if w := chatReq(handleFiles, "POST", "/api/files/trash/purge", `{"id":"`+del.TrashID+`"}`, dad, false); w.Code != http.StatusOK {
		t.Fatalf("purge code=%d", w.Code)
	}
	if w := uploadAs(t, dad, false, "文档", "b.bin", big); w.Code != http.StatusOK {
		t.Fatalf("upload after purge code=%d body=%s", w.Code, w.Body)
	}
}

// 删除/重命名符号链接只动链接本身，不跟随删除目标（分类文件夹）。
func TestDeleteSymlinkDoesNotFollow(t *testing.T) {
	_, root := setupChatFiles2Test(t)
	if err := os.WriteFile(filepath.Join(root, "照片", "keep.jpg"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "照片"), filepath.Join(root, "文档", "link")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if w := chatReq(handleFiles, "POST", "/api/files/delete", `{"path":"文档/link"}`, "", true); w.Code != http.StatusOK {
		t.Fatalf("delete symlink code=%d body=%s", w.Code, w.Body)
	}
	if _, err := os.Stat(filepath.Join(root, "照片", "keep.jpg")); err != nil {
		t.Fatal("symlink target contents deleted")
	}
	if _, err := os.Lstat(filepath.Join(root, "文档", "link")); !os.IsNotExist(err) {
		t.Fatal("symlink itself not removed")
	}
}
