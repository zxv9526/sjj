package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// /healthz 无令牌可达且不含机密；/uistatus 仍要令牌。
func TestHealthzNoTokenNoSecrets(t *testing.T) {
	oldTok := uiAuthToken
	uiAuthToken = "test-ui-token"
	t.Cleanup(func() { uiAuthToken = oldTok })
	setUIConnected("100.64.0.9, fd7a::1")
	t.Cleanup(func() { setUIStatus("正在连接，请稍候…") })
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", handleHealthz)
	h := uiGuard(mux)
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18080/healthz", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"connected":true`) ||
		!strings.Contains(rec.Body.String(), "100.64.0.9") {
		t.Fatalf("healthz = %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "token") {
		t.Fatalf("healthz leaks token field: %s", rec.Body.String())
	}
}

// firstboot 脚本：用 /healthz；agent_url 为空不写 done、非零退出。
func TestFirstbootScriptHealthzAndEmptyURL(t *testing.T) {
	script := buildFirstbootScript(debianAgentOptions{})
	if !strings.Contains(script, "/healthz") || strings.Contains(script, "/uistatus") {
		t.Fatal("firstboot script must use /healthz, not /uistatus")
	}
	empty := script[strings.Index(script, `if [ -z "$AGENT_URL_B64" ]`):]
	empty = empty[:strings.Index(empty, "\nfi\n")]
	if strings.Contains(empty, `touch "$DONE_MARKER"`) || !strings.Contains(empty, "exit 1") {
		t.Fatalf("empty agent_url must fail without done marker:\n%s", empty)
	}
	for _, f := range []string{"../deploy/family-nas-firstboot.sh", "../deploy/health-check.sh"} {
		b, err := os.ReadFile(filepath.Clean(f))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), "/uistatus") || !strings.Contains(string(b), "/healthz") {
			t.Fatalf("%s must use /healthz", f)
		}
	}
}

// 暂停不能被配置保存/外部改文件洗掉；只能本地 UI 恢复；暂停撤销 danger。
func TestPauseCannotBeWashedByConfigSave(t *testing.T) {
	resetConfigState(t)
	dir := t.TempDir()
	writeConfig(t, dir, `{"remote_assist":false}`)
	loadTailscaleConfig(dir)
	if remoteIsEnabled() {
		t.Fatal("should start paused")
	}
	// 普通保存（管理员组网配置）想开启 -> 强制保持暂停落盘
	enabled := true
	if err := saveTailscaleConfig(tailscaleConfig{AuthKey: "tskey-auth-x", RemoteAssist: &enabled}); err != nil {
		t.Fatal(err)
	}
	if remoteIsEnabled() {
		t.Fatal("config save washed away pause")
	}
	b, _ := os.ReadFile(filepath.Join(dir, "tailscale.json"))
	if !strings.Contains(string(b), `"remote_assist": false`) {
		t.Fatalf("saved config should keep pause: %s", b)
	}
	// 外部改文件开启 -> 不恢复
	writeConfig(t, dir, `{"remote_assist":true}`)
	reloadTailscaleConfig()
	if remoteIsEnabled() {
		t.Fatal("external config edit washed away pause")
	}
	// 本地 UI 明确恢复 -> 可以
	if err := saveTailscaleConfigLocal(tailscaleConfig{RemoteAssist: &enabled}); err != nil {
		t.Fatal(err)
	}
	if !remoteIsEnabled() {
		t.Fatal("local UI resume should work")
	}
	// 损坏 fail-closed 后重存配置也不能恢复
	writeConfig(t, dir, "{corrupt")
	reloadTailscaleConfig()
	if remoteIsEnabled() {
		t.Fatal("corrupt should pause")
	}
	if err := saveTailscaleConfig(tailscaleConfig{RemoteAssist: &enabled}); err != nil {
		t.Fatal(err)
	}
	if remoteIsEnabled() {
		t.Fatal("re-saving config after fail-closed washed away pause")
	}
}

func TestPauseRevokesDangerAck(t *testing.T) {
	setRemoteEnabled(true)
	instructMu.Lock()
	instructID, instructDanger, instructAcked, instructConsumed = 99, true, true, false
	instructAckedAt = time.Now()
	instructMu.Unlock()
	setRemoteEnabled(false)
	instructMu.Lock()
	acked, rejected := instructAcked, instructRejected
	instructMu.Unlock()
	if acked || !rejected {
		t.Fatalf("pause must revoke danger ack: acked=%v rejected=%v", acked, rejected)
	}
	setRemoteEnabled(true)
}
