package main

// 范围说明（2026-12-20 用户明确“令牌先保留写死”）：构建注入
// buildAuthKey 优先于保存配置的现行行为保留，本文件不测、也不
// 引入客户配置优先或配对令牌轮换；只测不改变令牌行为的完善：
// health 指纹最小化、尾网代理转发面与暂停约束、生效来源如实
// 报告与界面文案。文件名为任务指定名，避免与其他人同名冲突。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func decodeBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("bad json %q: %v", rec.Body.String(), err)
	}
	return out
}

// 尾网 /health：未鉴权只回 ok/service，带正确配对令牌才回指纹字段。
func TestTailnetHealthFingerprintMinimized(t *testing.T) {
	oldToken := token
	token = "0123456789abcdef0123456789abcdef"
	t.Cleanup(func() { token = oldToken })

	rec := httptest.NewRecorder()
	handleTailnetHealth(rec, httptest.NewRequest(http.MethodGet, "/health", nil), "family-nas-test")
	if rec.Code != http.StatusOK {
		t.Fatalf("unauth health status = %d", rec.Code)
	}
	out := decodeBody(t, rec)
	if out["ok"] != true || out["service"] != discoveryServiceName {
		t.Fatalf("unauth health missing ok/service: %v", out)
	}
	for _, k := range []string{"hostname", "os", "arch", "version", "build"} {
		if _, leaked := out[k]; leaked {
			t.Fatalf("unauth health leaked %q: %v", k, out)
		}
	}

	// 错误令牌同样不给指纹。
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	req.Header.Set("X-Agent-Token", "wrong")
	rec = httptest.NewRecorder()
	handleTailnetHealth(rec, req, "family-nas-test")
	if _, leaked := decodeBody(t, rec)["version"]; leaked {
		t.Fatal("wrong-token health leaked version")
	}

	// 正确令牌保留诊断字段（operator.py 兼容）。
	req = httptest.NewRequest(http.MethodGet, "/health", nil)
	req.Header.Set("X-Agent-Token", token)
	rec = httptest.NewRecorder()
	handleTailnetHealth(rec, req, "family-nas-test")
	out = decodeBody(t, rec)
	if out["hostname"] != "family-nas-test" || out["version"] == nil || out["os"] == nil {
		t.Fatalf("authed health lost diagnostics: %v", out)
	}

	rec = httptest.NewRecorder()
	handleTailnetHealth(rec, httptest.NewRequest(http.MethodPost, "/health", nil), "h")
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST health status = %d, want 405", rec.Code)
	}
}

// 局域网 /health：未鉴权保留 APK 发现字段、去掉版本/系统指纹。
func TestLANHealthFingerprintMinimized(t *testing.T) {
	oldToken := token
	token = "0123456789abcdef0123456789abcdef"
	t.Cleanup(func() { token = oldToken })

	rec := httptest.NewRecorder()
	handleLANHealth(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	out := decodeBody(t, rec)
	for _, k := range []string{"ok", "service", "hostname", "chat_port", "configured", "need_activation"} {
		if _, ok := out[k]; !ok {
			t.Fatalf("LAN health missing discovery field %q: %v", k, out)
		}
	}
	for _, k := range []string{"version", "os", "arch", "discovery_port"} {
		if _, leaked := out[k]; leaked {
			t.Fatalf("unauth LAN health leaked %q: %v", k, out)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	req.Header.Set("X-Agent-Token", token)
	rec = httptest.NewRecorder()
	handleLANHealth(rec, req)
	if decodeBody(t, rec)["version"] == nil {
		t.Fatal("authed LAN health lost version")
	}
}

func proxyReq(method, url string, headers map[string]string) *http.Request {
	req := httptest.NewRequest(method, url, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return req
}

// 代理转发面：只允许对端 8765 的聊天/文件类路径。
func TestProxyRequestAllowedSurface(t *testing.T) {
	setRemoteEnabled(true)
	t.Cleanup(func() { setRemoteEnabled(true) })
	allowed := []string{
		"http://100.64.1.2:8765/health",
		"http://100.64.1.2:8765/api/messages?since=1",
		"http://family-nas-abc:8765/api/files?path=/",
		"http://family-nas-abc.example.ts.net:8765/api/media/abc",
		"http://[fd7a:115c:a1e0::1]:8765/api/members",
	}
	for _, u := range allowed {
		if code, msg := proxyRequestAllowed(proxyReq(http.MethodGet, u, nil)); code != 0 {
			t.Fatalf("proxy should allow %s, got %d %s", u, code, msg)
		}
	}
	blocked := []string{
		"http://100.64.1.2:8765/exec",           // 远程控制不经代理
		"http://100.64.1.2:8765/detect",         // 同上
		"http://100.64.1.2:8765/install/debian", // 同上
		"http://100.64.1.2:22/api/messages",     // 对端其他端口
		"http://100.64.1.2/api/messages",        // 无端口（80）不放行
		"http://192.168.1.5:8765/api/messages",  // 局域网地址不走组网代理
		"http://8.8.8.8:8765/api/messages",      // 公网
		"http://localhost:8765/api/messages",    // 本机名
		"http://evil.example.com:8765/api/messages",
		"https://100.64.1.2:8765/api/messages",     // 非 http
		"http://user@100.64.1.2:8765/api/messages", // userinfo
	}
	for _, u := range blocked {
		if code, _ := proxyRequestAllowed(proxyReq(http.MethodGet, u, nil)); code == 0 {
			t.Fatalf("proxy should block %s", u)
		}
	}
}

// 代理暂停约束：成员聊天照常，配对令牌/管理写拒绝，探活放行。
func TestProxyPausedConstraints(t *testing.T) {
	setRemoteEnabled(false)
	t.Cleanup(func() { setRemoteEnabled(true) })
	base := "http://100.64.1.2:8765"
	cases := []struct {
		method, path string
		headers      map[string]string
		wantBlocked  bool
	}{
		{http.MethodGet, "/health", nil, false},
		{http.MethodGet, "/api/messages", map[string]string{"X-Family-Token": "m"}, false},
		{http.MethodPost, "/api/messages", map[string]string{"X-Family-Token": "m", "X-Agent-Token": "p"}, false},
		{http.MethodGet, "/api/files", map[string]string{"X-Family-Token": "m"}, false},
		{http.MethodGet, "/api/messages", map[string]string{"X-Agent-Token": "p"}, true},
		{http.MethodGet, "/api/messages", nil, true},
		{http.MethodPost, "/api/members", map[string]string{"X-Family-Token": "m"}, true},
		{http.MethodDelete, "/api/members?name=x", map[string]string{"X-Family-Token": "m"}, true},
		{http.MethodGet, "/api/members", map[string]string{"X-Family-Token": "m"}, false},
		{http.MethodPost, "/api/admin/config", map[string]string{"X-Agent-Token": "p"}, true},
	}
	for _, c := range cases {
		code, _ := proxyRequestAllowed(proxyReq(c.method, base+c.path, c.headers))
		if blocked := code != 0; blocked != c.wantBlocked {
			t.Fatalf("paused proxy %s %s headers=%v blocked=%v want %v (code %d)",
				c.method, c.path, c.headers, blocked, c.wantBlocked, code)
		}
	}
}

// 生效来源：构建注入优先（现行写死行为），文案与状态如实区分。
func TestConfigSourceAndNoticeTruthful(t *testing.T) {
	if got := configSourceOf("tskey-auth-fake", "tskey-auth-saved"); got != "build" {
		t.Fatalf("build+saving source = %q, want build (retained behavior)", got)
	}
	if got := configSourceOf("", "tskey-auth-saved"); got != "saved" {
		t.Fatalf("saved-only source = %q, want saved", got)
	}
	if got := configSourceOf("", ""); got != "none" {
		t.Fatalf("empty source = %q, want none", got)
	}

	oldBuild := buildAuthKey
	t.Cleanup(func() { buildAuthKey = oldBuild })

	buildAuthKey = "tskey-auth-FAKEFAKEFAKE"
	notice := networkingNoticeHTML()
	if !strings.Contains(notice, "内置组网机密") || !strings.Contains(notice, "不会覆盖内置机密") {
		t.Fatalf("injected notice not truthful: %s", notice)
	}
	if strings.Contains(notice, "组网由你自己注册配置") {
		t.Fatalf("injected notice still claims customer self-config: %s", notice)
	}

	buildAuthKey = ""
	notice = networkingNoticeHTML()
	if !strings.Contains(notice, "组网由你自己注册配置") {
		t.Fatalf("non-injected notice should describe self-config: %s", notice)
	}

	if !strings.Contains(lanPlaintextWarningHTML, "明文") ||
		!strings.Contains(lanPlaintextWarningHTML, "转发到公网") {
		t.Fatalf("LAN plaintext warning incomplete: %s", lanPlaintextWarningHTML)
	}
}

// adminStatus：内置时 configured=true、来源 build、且不露机密片段。
func TestAdminStatusBuildInjected(t *testing.T) {
	resetConfigState(t)
	dir := t.TempDir()
	loadTailscaleConfig(dir) // 无保存配置
	oldBuild := buildAuthKey
	t.Cleanup(func() { buildAuthKey = oldBuild })
	buildAuthKey = "tskey-auth-FAKEFAKEFAKE"

	st := adminStatus()
	if st["configured"] != true || st["effective_source"] != "build" ||
		st["build_injected"] != true || st["saved_configured"] != false {
		t.Fatalf("adminStatus with build key: %v", st)
	}
	if mask, _ := st["auth_key_mask"].(string); strings.Contains(mask, "FAKE") ||
		strings.Contains(mask, "tskey") {
		t.Fatalf("adminStatus leaked build key fragment: %q", mask)
	}
}
