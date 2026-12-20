package main

// 本轮安全修复回归测试：switch plan 绑 reboot/回读校验/默认
// 系统如实/权限预检/忙碌冷却、暂停全链路、proxy 白名单、
// download 状态黑名单、discovery 签名绑定+HTTP 限速、
// instruct TTL 对齐/限 POST/暂停撤销 pending、preseed 清理。

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestSwitchPlanBindsReboot(t *testing.T) {
	for _, target := range []string{"debian", "windows"} {
		yes := buildSwitchPlan(target, true, "0002")
		no := buildSwitchPlan(target, false, "0002")
		if yes.planID() == no.planID() {
			t.Fatalf("%s: reboot true/false must have different plan_id", target)
		}
		if err := yes.validate(); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(yes.EraseScope+yes.StageNote, "立即重启") {
			t.Fatalf("reboot plan wording must say immediate reboot: %+v", yes)
		}
		if !strings.Contains(no.EraseScope+no.StageNote, "不立即重启") &&
			!strings.Contains(no.StageNote, "不重启") {
			t.Fatalf("no-reboot plan wording must say no immediate reboot: %+v", no)
		}
		// 默认系统未确认不得宣称 Debian 是默认。
		if strings.Contains(yes.StageNote, "默认系统（Debian）") ||
			strings.Contains(no.StageNote, "默认系统（Debian）") {
			t.Fatalf("plan must not claim Debian is default: %q", yes.StageNote)
		}
	}
}

func TestBootNextParsersAndDefaultSystem(t *testing.T) {
	bm := "Windows Boot Manager\nidentifier              {bootmgr}\ndefault                 {current}\nbootsequence            {11111111-2222-3333-4444-555555555555}\n                        {66666666-7777-8888-9999-aaaaaaaaaaaa}\ntimeout                 30\n"
	guids := parseBootSequenceGUIDs(bm)
	if len(guids) != 2 || guids[0] != "{11111111-2222-3333-4444-555555555555}" {
		t.Fatalf("bootsequence parse: %v", guids)
	}
	if name, ok := parseDefaultSystemWindows(bm, ""); !ok || name != "windows" {
		t.Fatalf("default={current} should be windows: %s %v", name, ok)
	}
	bm2 := strings.Replace(bm, "{current}", "{11111111-2222-3333-4444-555555555555}", 1)
	fw := "identifier              {11111111-2222-3333-4444-555555555555}\ndescription             Debian\n"
	if name, ok := parseDefaultSystemWindows(bm2, fw); !ok || name != "debian" {
		t.Fatalf("default GUID mapping to debian: %s %v", name, ok)
	}
	if _, ok := parseDefaultSystemWindows(bm2, "nothing"); ok {
		t.Fatal("unmappable default GUID must be unconfirmed")
	}
	efi := "BootCurrent: 0001\nBootNext: 0002\nBootOrder: 0001,0002\nBoot0001* debian\nBoot0002* Windows Boot Manager\n"
	if got := parseEFIBootNext(efi); got != "0002" {
		t.Fatalf("BootNext parse: %q", got)
	}
	if name, ok := parseDefaultSystemLinux(efi); !ok || name != "debian" {
		t.Fatalf("BootOrder first debian: %s %v", name, ok)
	}
	efiWin := strings.Replace(efi, "BootOrder: 0001,0002", "BootOrder: 0002,0001", 1)
	if name, ok := parseDefaultSystemLinux(efiWin); !ok || name != "windows" {
		t.Fatalf("BootOrder first windows: %s %v", name, ok)
	}
	if _, ok := parseDefaultSystemLinux("BootOrder: 0009\nBoot0001* debian\n"); ok {
		t.Fatal("BootOrder pointing at unknown entry must be unconfirmed")
	}
}

func TestSetBootNextReadbackVerify(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux branch only")
	}
	old := runBootCmd
	defer func() { runBootCmd = old }()
	seq := func(readback string) func(context.Context, string, ...string) (string, error) {
		calls := 0
		return func(ctx context.Context, name string, args ...string) (string, error) {
			calls++
			switch calls {
			case 1: // findWindowsBootNum
				return "Boot0001* debian\nBoot0002* Windows Boot Manager\n", nil
			case 2: // efibootmgr -n 0002
				if len(args) != 2 || args[0] != "-n" || args[1] != "0002" {
					return "", fmt.Errorf("unexpected args %v", args)
				}
				return "", nil
			default: // readback
				return readback, nil
			}
		}
	}
	runBootCmd = seq("BootNext: 0002\nBoot0001* debian\nBoot0002* Windows Boot Manager\n")
	if err := setBootNext(context.Background(), "windows", "0002"); err != nil {
		t.Fatalf("readback match should pass: %v", err)
	}
	runBootCmd = seq("BootNext: 0001\nBoot0001* debian\nBoot0002* Windows Boot Manager\n")
	if err := setBootNext(context.Background(), "windows", "0002"); err == nil ||
		!strings.Contains(err.Error(), "回读校验失败") {
		t.Fatalf("readback mismatch must fail: %v", err)
	}
	runBootCmd = seq("Boot0001* debian\nBoot0002* Windows Boot Manager\n")
	if err := setBootNext(context.Background(), "windows", "0002"); err == nil {
		t.Fatal("missing BootNext on readback must fail")
	}
}

func TestSwitchBusyIncludesExec(t *testing.T) {
	execSem <- struct{}{}
	defer func() { <-execSem }()
	if switchBusy(false) == "" {
		t.Fatal("exec running must block switch")
	}
}

// switchHandlerFixture 准备 token/远程开启/权限放行/引导命令桩，
// 返回目标系统与恢复函数。
func switchHandlerFixture(t *testing.T) (string, func()) {
	t.Helper()
	oldToken, oldBoot, oldPerm := token, runBootCmd, switchPrivilegePrecheck
	token = "0123456789abcdef0123456789abcdef"
	setRemoteEnabled(true)
	switchPrivilegePrecheck = func(context.Context) error { return nil }
	runBootCmd = func(ctx context.Context, name string, args ...string) (string, error) {
		if name == "bcdedit" {
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "{bootmgr}") {
				return "bootsequence            {11111111-2222-3333-4444-555555555555}\n", nil
			}
			if strings.Contains(joined, "/bootsequence") {
				return "", nil
			}
			return "identifier              {11111111-2222-3333-4444-555555555555}\ndescription             Debian\n", nil
		}
		// efibootmgr：-n 写入，其余为查询（找 Windows + 回读）。
		for _, a := range args {
			if a == "-n" {
				return "", nil
			}
		}
		return "BootNext: 0002\nBoot0001* debian\nBoot0002* Windows Boot Manager\n", nil
	}
	switchMu.Lock()
	lastSwitchAt = time.Time{}
	switchInFlight = false
	switchMu.Unlock()
	target := "windows"
	if currentSystem() == "windows" {
		target = "debian"
	}
	return target, func() {
		token, runBootCmd, switchPrivilegePrecheck = oldToken, oldBoot, oldPerm
		setRemoteEnabled(true)
		switchMu.Lock()
		lastSwitchAt = time.Time{}
		switchInFlight = false
		switchMu.Unlock()
	}
}

func postSwitch(t *testing.T, body string) map[string]any {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/system/switch", strings.NewReader(body))
	req.Header.Set("X-Agent-Token", token)
	rec := httptest.NewRecorder()
	handleSystemSwitch(rec, req)
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("switch resp not json: %s", rec.Body.String())
	}
	return out
}

func TestSwitchHandlerRebootMismatchPermissionAndCooldown(t *testing.T) {
	target, restore := switchHandlerFixture(t)
	defer restore()
	entry := "0002"
	if target == "debian" {
		entry = "{11111111-2222-3333-4444-555555555555}"
	}
	planNo := buildSwitchPlan(target, false, entry)
	// 推送并确认 reboot=false 的 plan。
	planJSON, _ := json.Marshal(planNo)
	req := httptest.NewRequest(http.MethodPost, "/phone/instruct",
		strings.NewReader(fmt.Sprintf(`{"danger":true,"plan":%s}`, planJSON)))
	req.Header.Set("X-Agent-Token", token)
	rec := httptest.NewRecorder()
	handleInstruct(rec, req)
	var pushed map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &pushed); err != nil || pushed["ok"] != true {
		t.Fatalf("push instruct: %s", rec.Body.String())
	}
	id := int(pushed["id"].(float64))
	if _, ok := ackInstruct(id); !ok {
		t.Fatal("ack should succeed")
	}
	nonce, _ := instructStatusFields()["ack_nonce"].(string)
	if nonce == "" {
		t.Fatal("ack nonce missing")
	}
	// reboot=true 与已确认 plan 不一致：拒绝+回 required_plan，
	// 且不消费确认。
	out := postSwitch(t, fmt.Sprintf(
		`{"target":%q,"reboot":true,"instruct_id":%d,"plan_id":%q,"ack_nonce":%q}`,
		target, id, planNo.planID(), nonce))
	if out["ok"] == true || out["required_plan"] == nil {
		t.Fatalf("reboot mismatch must reject with required_plan: %v", out)
	}
	if instructStatusFields()["acked"] != true {
		t.Fatal("reboot mismatch must not consume confirmation")
	}
	// 权限不足：消费确认之前拒绝，确认仍可用。
	switchPrivilegePrecheck = func(context.Context) error { return errors.New("权限不足测试") }
	out = postSwitch(t, fmt.Sprintf(
		`{"target":%q,"reboot":false,"instruct_id":%d,"plan_id":%q,"ack_nonce":%q}`,
		target, id, planNo.planID(), nonce))
	if out["ok"] == true || !strings.Contains(fmt.Sprint(out["error"]), "权限不足") {
		t.Fatalf("permission precheck must reject: %v", out)
	}
	if instructStatusFields()["acked"] != true {
		t.Fatal("permission failure must not consume confirmation")
	}
	switchPrivilegePrecheck = func(context.Context) error { return nil }
	// 一致执行成功（回读校验通过）。
	out = postSwitch(t, fmt.Sprintf(
		`{"target":%q,"reboot":false,"instruct_id":%d,"plan_id":%q,"ack_nonce":%q}`,
		target, id, planNo.planID(), nonce))
	if out["ok"] != true {
		t.Fatalf("matching switch should succeed: %v", out)
	}
	// 成功后冷却期内再切被拒。
	out = postSwitch(t, fmt.Sprintf(`{"target":%q,"reboot":false}`, target))
	if out["ok"] == true || !strings.Contains(fmt.Sprint(out["error"]), "冷却") {
		t.Fatalf("cooldown must reject: %v", out)
	}
}

func TestSystemStatusPausedMinimal(t *testing.T) {
	oldToken := token
	token = "0123456789abcdef0123456789abcdef"
	defer func() { token = oldToken; setRemoteEnabled(true) }()
	setRemoteEnabled(false)
	req := httptest.NewRequest(http.MethodGet, "/system/status?detect=1", nil)
	req.Header.Set("X-Agent-Token", token)
	rec := httptest.NewRecorder()
	handleSystemStatus(rec, req)
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out["advice"] != nil || out["detect_skipped"] != "paused" {
		t.Fatalf("paused detect=1 must return minimal info: %v", out)
	}
	if out["default_system"] != "unknown" || out["default_system_confirmed"] != false {
		t.Fatalf("paused default system must be unconfirmed: %v", out)
	}
}

func TestLANAdminConfigPausedTokenRejected(t *testing.T) {
	oldToken := token
	token = "0123456789abcdef0123456789abcdef"
	defer func() { token = oldToken; setRemoteEnabled(true) }()
	setRemoteEnabled(false)
	req := httptest.NewRequest(http.MethodPost, "/api/admin/config",
		strings.NewReader(`{"auth_key":"tskey-auth-0123456789abcdef"}`))
	req.Header.Set("X-Agent-Token", token)
	req.RemoteAddr = "192.168.1.20:12345"
	rec := httptest.NewRecorder()
	handleLANAdminConfig(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("paused token admin config must 403, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestProxySwitchPathsAndPaused(t *testing.T) {
	setRemoteEnabled(true)
	defer setRemoteEnabled(true)
	base := "http://100.64.1.2:8765"
	for _, p := range []string{"/system/status", "/system/switch",
		"/phone/instruct", "/phone/instruct/status"} {
		if code, msg := proxyRequestAllowed(proxyReq(http.MethodPost, base+p, nil)); code != 0 {
			t.Fatalf("proxy should allow %s: %d %s", p, code, msg)
		}
	}
	// 死路径移除：tailnet 8765 无 /api/admin/config 路由。
	if code, _ := proxyRequestAllowed(proxyReq(http.MethodPost, base+"/api/admin/config", nil)); code == 0 {
		t.Fatal("proxy must not forward dead path /api/admin/config")
	}
	setRemoteEnabled(false)
	// 暂停时切换/推确认即使带成员令牌也不转发。
	for _, p := range []string{"/system/switch", "/phone/instruct"} {
		code, _ := proxyRequestAllowed(proxyReq(http.MethodPost, base+p,
			map[string]string{"X-Family-Token": "m", "X-Agent-Token": "p"}))
		if code == 0 {
			t.Fatalf("paused proxy must block %s", p)
		}
	}
	// 状态查询带成员令牌可过代理（后端接口再把关），无令牌拦。
	if code, _ := proxyRequestAllowed(proxyReq(http.MethodGet, base+"/phone/instruct/status",
		map[string]string{"X-Family-Token": "m"})); code != 0 {
		t.Fatal("paused proxy should pass member-token status query")
	}
	if code, _ := proxyRequestAllowed(proxyReq(http.MethodGet, base+"/system/status", nil)); code == 0 {
		t.Fatal("paused proxy must block tokenless system status")
	}
}

func TestDownloadDestStateBlacklist(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "agent.exe")
	for _, bad := range []string{
		"identity.key", "chat.json", "exec-audit.log", "exec-audit.log.1",
		"danger-audit.log", "debian-install-state.json", "agent.log",
		"activation.txt", filepath.Join("sub", "preseed.cfg"),
		filepath.Join("sub", ".preseed-123"), filepath.Join("tsnet", "state"),
		filepath.Join("debian-install", "linux"),
	} {
		if err := validateDownloadDest(filepath.Join(dir, bad), dir, exe); err == nil {
			t.Errorf("should block state path %s", bad)
		}
	}
	if err := validateDownloadDest(filepath.Join(dir, "fw.iso"), dir, exe); err != nil {
		t.Errorf("normal download dest should pass: %v", err)
	}
}

func TestIdentitySigBindsDiscoveryFields(t *testing.T) {
	info := buildDiscoveryInfo("nonce-bind")
	raw, _ := base64.StdEncoding.DecodeString(info.IdentityPubkey)
	x, y := elliptic.Unmarshal(elliptic.P256(), raw)
	pub := &ecdsa.PublicKey{Curve: elliptic.P256(), X: x, Y: y}
	sig, _ := base64.StdEncoding.DecodeString(info.IdentitySig)
	verify := func(payload string) bool {
		d := sha256.Sum256([]byte(payload))
		return ecdsa.VerifyASN1(pub, d[:], sig)
	}
	good := fmt.Sprintf("nonce-bind|%s|%d|%t|%s",
		info.Hostname, info.ChatPort, info.Configured, info.CurrentSystem)
	if !verify(good) {
		t.Fatal("signature must verify for bound payload")
	}
	for name, payload := range map[string]string{
		"chat_port":      fmt.Sprintf("nonce-bind|%s|%d|%t|%s", info.Hostname, info.ChatPort+1, info.Configured, info.CurrentSystem),
		"configured":     fmt.Sprintf("nonce-bind|%s|%d|%t|%s", info.Hostname, info.ChatPort, !info.Configured, info.CurrentSystem),
		"current_system": fmt.Sprintf("nonce-bind|%s|%d|%t|%s", info.Hostname, info.ChatPort, info.Configured, "windows"),
		"hostname":       fmt.Sprintf("nonce-bind|other|%d|%t|%s", info.ChatPort, info.Configured, info.CurrentSystem),
	} {
		if payload != good && verify(payload) {
			t.Fatalf("tampered %s must not verify", name)
		}
	}
}

func TestHTTPDiscoveryRateLimit(t *testing.T) {
	// 独立来源 IP，避免与其他测试共用窗口计数。
	for i := 0; i < discoveryPerIPPerSec; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/discover?nonce=rl", nil)
		req.RemoteAddr = "10.9.8.7:40000"
		rec := httptest.NewRecorder()
		handleDiscover(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("request %d should pass, got %d", i, rec.Code)
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/api/discover?nonce=rl", nil)
	req.RemoteAddr = "10.9.8.7:40000"
	rec := httptest.NewRecorder()
	handleDiscover(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("over-limit discover must 429, got %d", rec.Code)
	}
}

func TestInstructPostOnlyTTLAndPauseRevokesPending(t *testing.T) {
	if dangerConfirmWindow != planAckTTL || planAckTTL != 5*time.Minute {
		t.Fatalf("confirm window must align with plan TTL 5m: %v %v",
			dangerConfirmWindow, planAckTTL)
	}
	oldToken := token
	token = "0123456789abcdef0123456789abcdef"
	defer func() { token = oldToken; setRemoteEnabled(true) }()
	setRemoteEnabled(true)
	// GET 推弹窗拒绝。
	req := httptest.NewRequest(http.MethodGet, "/phone/instruct", nil)
	req.Header.Set("X-Agent-Token", token)
	rec := httptest.NewRecorder()
	handleInstruct(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET instruct must 405, got %d", rec.Code)
	}
	// 推送 pending danger（未确认），暂停后应作废且不能再确认。
	planJSON, _ := json.Marshal(buildSwitchPlan("windows", false, "0002"))
	req = httptest.NewRequest(http.MethodPost, "/phone/instruct",
		strings.NewReader(fmt.Sprintf(`{"danger":true,"plan":%s}`, planJSON)))
	req.Header.Set("X-Agent-Token", token)
	rec = httptest.NewRecorder()
	handleInstruct(rec, req)
	var pushed map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &pushed); err != nil || pushed["ok"] != true {
		t.Fatalf("push pending danger: %s", rec.Body.String())
	}
	id := int(pushed["id"].(float64))
	setRemoteEnabled(false)
	st := instructStatusFields()
	if st["state"] != "rejected" || st["acked"] == true {
		t.Fatalf("pause must revoke pending danger: %v", st)
	}
	if _, ok := ackInstruct(id); ok {
		t.Fatal("ack after pause-revoke must fail")
	}
}

func TestSweepExpiredPreseed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "preseed.cfg")
	if err := os.WriteFile(path, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-preseedTTL - time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	prev := getDebianState()
	defer setDebianState(prev)
	setDebianState(debianInstallState{State: "staged", WorkDir: dir, PreseedPath: path})
	sweepExpiredPreseed(time.Now())
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expired preseed must be swept, stat err=%v", err)
	}
	if st := getDebianState(); st.State != "staged_expired" {
		t.Fatalf("staged must become staged_expired after sweep: %s", st.State)
	}
	// 未过期不删。
	if err := os.WriteFile(path, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	setDebianState(debianInstallState{State: "staged", WorkDir: dir, PreseedPath: path})
	sweepExpiredPreseed(time.Now())
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("fresh preseed must survive sweep: %v", err)
	}
}
