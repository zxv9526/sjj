package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 首次配置码按 IP 锁定：陌生 IP 乱试不能锁死管理员 IP。
func TestVerifySetupCodePerIP(t *testing.T) {
	discStateMu.Lock()
	setupCode = "12345678"
	setupAttemptsByIP = map[string]*setupAttempt{}
	discStateMu.Unlock()
	for i := 0; i < 5; i++ {
		if verifySetupCode("00000000", "1.2.3.4") {
			t.Fatal("wrong code accepted")
		}
	}
	if verifySetupCode("12345678", "1.2.3.4") {
		t.Fatal("locked IP accepted correct code during lockout")
	}
	if !verifySetupCode("12345678", "5.6.7.8") {
		t.Fatal("other IP locked out by stranger attempts")
	}
}

// 同名重新加入轮换令牌，旧令牌失效。
func TestMemberRejoinRotatesToken(t *testing.T) {
	dir := t.TempDir()
	chatStateDir = dir
	chatCache = nil
	token = "test-pairing-token"
	join := func() string {
		r := httptest.NewRequest(http.MethodPost, "/api/members", strings.NewReader(`{"name":"爸爸"}`))
		r.Header.Set("X-Agent-Token", token)
		w := httptest.NewRecorder()
		handleChatMembers(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("join status %d body %s", w.Code, w.Body.String())
		}
		var out struct {
			FamilyToken string `json:"family_token"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || out.FamilyToken == "" {
			t.Fatalf("bad join response %s err %v", w.Body.String(), err)
		}
		return out.FamilyToken
	}
	old := join()
	rotated := join()
	if old == rotated {
		t.Fatal("rejoin returned same token")
	}
	r := httptest.NewRequest(http.MethodGet, "/api/members", nil)
	r.Header.Set("X-Family-Token", old)
	if _, ok := chatAuth(r); ok {
		t.Fatal("old token still valid after rotation")
	}
	r.Header.Set("X-Family-Token", rotated)
	if name, ok := chatAuth(r); !ok || name != "爸爸" {
		t.Fatalf("new token rejected: %q %v", name, ok)
	}
}

// 媒体总量配额：已满时上传返回 507，.tmp/.json 不计入用量。
func TestMediaQuotaExceeded(t *testing.T) {
	dir := t.TempDir()
	chatStateDir = dir
	chatCache = nil
	token = "test-pairing-token"
	t.Setenv("FAMILY_NAS_MEDIA_QUOTA_MB", "1")
	if err := os.MkdirAll(mediaDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mediaDir(), "old.png"), make([]byte, 1<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(mediaDir(), "x.tmp"), make([]byte, 1<<20), 0o600)
	_ = os.WriteFile(filepath.Join(mediaDir(), "old.json"), []byte("{}"), 0o600)
	if got := mediaDirUsage(); got != 1<<20 {
		t.Fatalf("usage = %d, want %d (tmp/json excluded)", got, 1<<20)
	}
	png := append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 64)...)
	r := httptest.NewRequest(http.MethodPost, "/api/media?kind=image", strings.NewReader(string(png)))
	r.Header.Set("X-Agent-Token", token)
	r.Header.Set("X-File-Name", "a.png")
	r.Header.Set("Content-Type", "image/png")
	w := httptest.NewRecorder()
	handleChatMedia(w, r)
	if w.Code != http.StatusInsufficientStorage {
		t.Fatalf("quota upload status %d body %s", w.Code, w.Body.String())
	}
}

// 外部改 tailscale.json 的 remote_assist 后重读立即生效（暂停持久化一环）。
func TestReloadConfigAppliesRemoteAssist(t *testing.T) {
	dir := t.TempDir()
	cfgMu.Lock()
	cfgDir = dir
	cfgHash = ""
	cfgCurrent = tailscaleConfig{}
	cfgMu.Unlock()
	setRemoteEnabled(true)
	defer setRemoteEnabled(true)
	if err := os.WriteFile(filepath.Join(dir, "tailscale.json"),
		[]byte(`{"remote_assist":false}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if !reloadTailscaleConfig() {
		t.Fatal("reload reported no change")
	}
	if remoteIsEnabled() {
		t.Fatal("remote still enabled after reload with remote_assist=false")
	}
}

// 本地 UI 鉴权：无令牌 401，请求头令牌放行，?t= 种 cookie。
func TestUIGuardAuth(t *testing.T) {
	uiAuthToken = "test-ui-token"
	defer func() { uiAuthToken = "" }()
	h := uiGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18080/uistatus", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("no token status %d", w.Code)
	}
	r.Header.Set("X-UI-Token", "test-ui-token")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("header token status %d", w.Code)
	}
	r2 := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18080/?t=test-ui-token", nil)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r2)
	if w.Code != http.StatusOK || !strings.Contains(w.Header().Get("Set-Cookie"), "ui_token=") {
		t.Fatalf("query token status %d cookie %q", w.Code, w.Header().Get("Set-Cookie"))
	}
}
