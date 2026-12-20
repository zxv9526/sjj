package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWinOptValidateOptions(t *testing.T) {
	got, err := validateWinOptOptions([]string{"widgets_off", "fast_startup_off", "widgets_off"})
	if err != nil || len(got) != 2 || got[0] != "fast_startup_off" {
		t.Fatalf("normalize: %v %v", got, err)
	}
	for _, bad := range [][]string{{}, {"rm_rf"}, {"fast_startup_off", "exec:calc"}} {
		if _, err := validateWinOptOptions(bad); err == nil {
			t.Fatalf("bad options %v must reject", bad)
		}
	}
}

func TestWinOptimizeEligibility(t *testing.T) {
	dual := classifyDual(map[string]any{"RAM_GB": 16.0, "SystemDriveFreeGB": 200.0,
		"UEFI": "UEFI", "BitLocker": []string{"C: Off FullyDecrypted"}})
	if ok, reasons := winOptimizeEligibility(true, true, dual, false); !ok {
		t.Fatalf("dual should eligible: %v", reasons)
	}
	// 已装双系统后空闲 <80G：有 Debian 引导项仍可优化。
	lowFree := classifyDual(map[string]any{"RAM_GB": 16.0, "SystemDriveFreeGB": 30.0,
		"UEFI": "UEFI", "BitLocker": []string{"C: Off FullyDecrypted"}})
	if ok, _ := winOptimizeEligibility(true, true, lowFree, true); !ok {
		t.Fatal("installed dual should eligible despite low free")
	}
	if ok, _ := winOptimizeEligibility(true, true, lowFree, false); ok {
		t.Fatal("low free without debian entry must not eligible")
	}
	lowRAM := classifyDual(map[string]any{"RAM_GB": 4.0, "SystemDriveFreeGB": 200.0,
		"UEFI": "UEFI", "BitLocker": []string{"C: Off FullyDecrypted"}})
	if ok, _ := winOptimizeEligibility(true, true, lowRAM, true); ok {
		t.Fatal("low RAM must not eligible even with debian entry")
	}
	if ok, _ := winOptimizeEligibility(false, true, dual, true); ok {
		t.Fatal("non-windows must not eligible")
	}
	if ok, _ := winOptimizeEligibility(true, false, dual, true); ok {
		t.Fatal("non-admin must not eligible")
	}
}

func testWinOptSnapshot() *winOptSnapshot {
	v1 := 1
	return &winOptSnapshot{
		Username: "customer", PowerSchemeGUID: "381b4222-f694-41f0-9685-ff5bb260df2e",
		HibernateValue: &v1,
		Registry: []winOptRegSnap{
			{ID: "fast_startup", Exists: true, Value: &v1},
			{ID: "widgets", Exists: false},
		},
		Services: []winOptSvcSnap{
			{Name: "DiagTrack", Exists: true, StartType: "Automatic", Status: "Running"},
			{Name: "Fax", Exists: false},
		},
		Startup: []winOptStartupSnap{
			{Scope: "HKCU", Name: "Spotify", Command: `"C:\Users\c\AppData\Roaming\Spotify\Spotify.exe"`,
				ApprovedExists: true, ApprovedB64: "AgAAAAAAAAAAAA=="},
		},
		Apps: []winOptAppSnap{
			{Name: "Microsoft.BingNews", PackageFullName: "Microsoft.BingNews_1.0_x64__8wekyb3d8bbwe",
				InstallLocation: `C:\Program Files\WindowsApps\Microsoft.BingNews_1.0_x64__8wekyb3d8bbwe`},
		},
	}
}

func TestWinOptSnapshotValidateAndScripts(t *testing.T) {
	snap := testWinOptSnapshot()
	if err := validateWinOptSnapshot(snap); err != nil {
		t.Fatal(err)
	}
	opts := []string{"fast_startup_off", "power_high_performance", "startup_bloat_off",
		"services_bloat_off", "preinstalled_apps_remove", "hibernation_off"}
	apply := winOptApplyScript(opts, snap)
	for _, want := range []string{"HiberbootEnabled", winOptHighPerfGUID,
		"Set-Service -Name 'DiagTrack' -StartupType Disabled",
		"Remove-AppxPackage", "powercfg /hibernate off", "StartupApproved"} {
		if !strings.Contains(apply, want) {
			t.Fatalf("apply script missing %q", want)
		}
	}
	// 白名单外服务绝不进脚本（Fax 不存在跳过；杀毒/更新不在目录）。
	for _, bad := range []string{"WinDefend", "wuauserv", "WSearch"} {
		if strings.Contains(apply, bad) || strings.Contains(winOptProbeScript(opts), bad) {
			t.Fatalf("script must not touch %s", bad)
		}
	}
	rb := winOptRollbackScript(opts, snap)
	for _, want := range []string{"381b4222-f694-41f0-9685-ff5bb260df2e",
		"Set-Service -Name 'DiagTrack' -StartupType Automatic",
		"Add-AppxPackage -Register", "powercfg /hibernate on",
		"FromBase64String"} {
		if !strings.Contains(rb, want) {
			t.Fatalf("rollback script missing %q", want)
		}
	}
	// 篡改快照：白名单外服务/应用/自启、注入路径一律拒绝。
	for name, mut := range map[string]func(*winOptSnapshot){
		"svc":   func(s *winOptSnapshot) { s.Services[0].Name = "WinDefend" },
		"app":   func(s *winOptSnapshot) { s.Apps[0].Name = "Evil.App" },
		"loc":   func(s *winOptSnapshot) { s.Apps[0].InstallLocation = `C:\evil'; calc; '` },
		"start": func(s *winOptSnapshot) { s.Startup[0].Name = "MyBankApp"; s.Startup[0].Command = "bank.exe" },
		"reg":   func(s *winOptSnapshot) { s.Registry[0].ID = "evil" },
		"guid":  func(s *winOptSnapshot) { s.PowerSchemeGUID = "x';calc" },
	} {
		s2 := testWinOptSnapshot()
		mut(s2)
		if err := validateWinOptSnapshot(s2); err == nil {
			t.Fatalf("tampered snapshot %s must reject", name)
		}
	}
}

func TestWinOptPlanBinding(t *testing.T) {
	opts := []string{"fast_startup_off", "widgets_off"}
	snap := testWinOptSnapshot()
	p := buildWinOptimizePlan(opts, snap)
	if err := p.validate(); err != nil {
		t.Fatal(err)
	}
	if !p.Reversible || !strings.Contains(p.EraseScope, "保留原 Windows") {
		t.Fatalf("plan text dishonest: %+v", p)
	}
	snap2 := testWinOptSnapshot()
	v := 0
	snap2.Registry[0].Value = &v
	if buildWinOptimizePlan(opts, snap2).planID() == p.planID() {
		t.Fatal("snapshot change must change plan_id")
	}
	if buildWinOptimizePlan([]string{"fast_startup_off"}, snap).planID() == p.planID() {
		t.Fatal("options change must change plan_id")
	}
	// 无绑定伪造 plan 拒绝推送。
	forged := &DangerPlan{Op: "windows_optimize", Device: "windows-optimize", Reversible: true}
	if err := forged.validate(); err == nil {
		t.Fatal("unbound windows_optimize plan must reject")
	}
}

func TestParseWinOptSnapshotFlex(t *testing.T) {
	out := "warn line\n{\"username\":\"c\",\"power_scheme_guid\":\"381B4222-F694-41F0-9685-FF5BB260DF2E\",\"registry\":{\"id\":\"fast_startup\",\"exists\":true,\"value\":1},\"services\":null,\"startup\":[],\"apps\":[]}"
	s, err := parseWinOptSnapshot(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Registry) != 1 || s.PowerSchemeGUID != "381b4222-f694-41f0-9685-ff5bb260df2e" {
		t.Fatalf("flex parse: %+v", s)
	}
}

// 全链路：dry-run → 推 plan → 本机确认 → 执行（还原点+记录）→
// 回滚 dry-run → 确认 → 回滚；暂停与还原点失败中止一并覆盖。
func TestWindowsOptimizeHandlerFlow(t *testing.T) {
	oldToken, oldGOOS := token, winOptimizeGOOS
	oldDetect, oldAdmin, oldProbe := winOptDetect, winOptAdminOK, winOptProbe
	oldRP, oldApply, oldRollback := winOptRestorePoint, winOptApply, winOptRollback
	oldChatDir := chatStateDir
	token = "test-win-opt-token"
	winOptimizeGOOS = "windows"
	chatStateDir = t.TempDir()
	winOptDetect = func(context.Context) (string, error) {
		return "RAM_GB=16\nSystemDriveFreeGB=200\nUEFI=UEFI\nBitLocker=C: Off FullyDecrypted\n", nil
	}
	winOptAdminOK = func(context.Context) (bool, string) { return true, "" }
	winOptProbe = func(context.Context, []string) (*winOptSnapshot, error) {
		return testWinOptSnapshot(), nil
	}
	rpOK := true
	winOptRestorePoint = func(context.Context, string) error {
		if !rpOK {
			return fmt.Errorf("创建系统还原点失败，已中止、未做任何优化：test")
		}
		return nil
	}
	applied := 0
	winOptApply = func(context.Context, []string, *winOptSnapshot) ([]winOptStepResult, error) {
		applied++
		return []winOptStepResult{{ID: "fast_startup_off:fast_startup", OK: true}}, nil
	}
	winOptRollback = func(context.Context, []string, *winOptSnapshot) ([]winOptStepResult, error) {
		return []winOptStepResult{{ID: "rollback:fast_startup", OK: true}}, nil
	}
	setRemoteEnabled(true)
	defer func() {
		token, winOptimizeGOOS = oldToken, oldGOOS
		winOptDetect, winOptAdminOK, winOptProbe = oldDetect, oldAdmin, oldProbe
		winOptRestorePoint, winOptApply, winOptRollback = oldRP, oldApply, oldRollback
		chatStateDir = oldChatDir
		setRemoteEnabled(true)
	}()

	post := func(path, body string) map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("X-Agent-Token", token)
		rec := httptest.NewRecorder()
		if strings.HasSuffix(path, "/rollback") {
			handleWindowsOptimizeRollback(rec, req)
		} else {
			handleWindowsOptimize(rec, req)
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("%s resp not json: %s", path, rec.Body.String())
		}
		return out
	}
	confirm := func(plan any) (int, string) {
		t.Helper()
		planJSON, _ := json.Marshal(plan)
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
		return id, nonce
	}

	// 暂停时 dry-run 也拒绝。
	setRemoteEnabled(false)
	if out := post("/system/windows/optimize",
		`{"options":["fast_startup_off"],"dry_run":true}`); out["ok"] == true {
		t.Fatal("paused dry-run must reject")
	}
	setRemoteEnabled(true)

	// 未知优化项拒绝。
	if out := post("/system/windows/optimize",
		`{"options":["evil"],"dry_run":true}`); out["ok"] == true {
		t.Fatal("unknown option must reject")
	}

	dry := post("/system/windows/optimize",
		`{"options":["fast_startup_off","widgets_off"],"dry_run":true}`)
	if dry["ok"] != true || dry["eligible"] != true || dry["required_plan"] == nil {
		t.Fatalf("dry-run: %v", dry)
	}
	planID := dry["plan_id"].(string)
	// 无确认正式执行拒绝且不执行。
	out := post("/system/windows/optimize", fmt.Sprintf(
		`{"options":["fast_startup_off","widgets_off"],"plan_id":%q}`, planID))
	if out["ok"] == true || applied != 0 {
		t.Fatalf("unconfirmed must reject: %v applied=%d", out, applied)
	}
	id, nonce := confirm(dry["required_plan"])
	// 还原点失败：中止、未执行、记录 failed。
	rpOK = false
	out = post("/system/windows/optimize", fmt.Sprintf(
		`{"options":["fast_startup_off","widgets_off"],"instruct_id":%d,"plan_id":%q,"ack_nonce":%q}`,
		id, planID, nonce))
	if out["ok"] == true || applied != 0 || out["record_id"] == nil {
		t.Fatalf("restore point failure must abort: %v applied=%d", out, applied)
	}
	rpOK = true
	// 确认已被消费，须重新确认后才能执行成功。
	id, nonce = confirm(dry["required_plan"])
	out = post("/system/windows/optimize", fmt.Sprintf(
		`{"options":["fast_startup_off","widgets_off"],"instruct_id":%d,"plan_id":%q,"ack_nonce":%q}`,
		id, planID, nonce))
	if out["ok"] != true || applied != 1 || out["record_id"] == nil {
		t.Fatalf("apply: %v applied=%d", out, applied)
	}
	recordID := out["record_id"].(string)
	rec, err := loadWinOptRecord(recordID)
	if err != nil || rec.Status != "applied" || rec.RestorePoint != "created" {
		t.Fatalf("record: %+v err=%v", rec, err)
	}
	// 回滚：dry-run → 确认 → 执行；重复回滚拒绝。
	rdry := post("/system/windows/optimize/rollback",
		fmt.Sprintf(`{"record_id":%q,"dry_run":true}`, recordID))
	if rdry["ok"] != true || rdry["required_plan"] == nil {
		t.Fatalf("rollback dry: %v", rdry)
	}
	rid, rnonce := confirm(rdry["required_plan"])
	out = post("/system/windows/optimize/rollback", fmt.Sprintf(
		`{"record_id":%q,"instruct_id":%d,"plan_id":%q,"ack_nonce":%q}`,
		recordID, rid, rdry["plan_id"], rnonce))
	if out["ok"] != true || out["status"] != "rolled_back" {
		t.Fatalf("rollback: %v", out)
	}
	out = post("/system/windows/optimize/rollback",
		fmt.Sprintf(`{"record_id":%q,"dry_run":true}`, recordID))
	if out["ok"] == true {
		t.Fatal("double rollback must reject")
	}
}

func TestWindowsOptimizeNotEligible(t *testing.T) {
	oldToken, oldGOOS, oldDetect, oldAdmin := token, winOptimizeGOOS, winOptDetect, winOptAdminOK
	token = "test-win-opt-token2"
	winOptimizeGOOS = "windows"
	winOptDetect = func(context.Context) (string, error) {
		return "RAM_GB=4\nSystemDriveFreeGB=30\nUEFI=LegacyBIOS\nBitLocker=unknown\n", nil
	}
	winOptAdminOK = func(context.Context) (bool, string) { return true, "" }
	setRemoteEnabled(true)
	defer func() {
		token, winOptimizeGOOS, winOptDetect, winOptAdminOK = oldToken, oldGOOS, oldDetect, oldAdmin
		setRemoteEnabled(true)
	}()
	req := httptest.NewRequest(http.MethodPost, "/system/windows/optimize",
		strings.NewReader(`{"options":["fast_startup_off"],"dry_run":true}`))
	req.Header.Set("X-Agent-Token", token)
	rec := httptest.NewRecorder()
	handleWindowsOptimize(rec, req)
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out["ok"] == true || out["eligible"] != false || out["required_plan"] != nil {
		t.Fatalf("not eligible must not give plan: %v", out)
	}
}

func TestProxyWindowsOptimizePathsAndPaused(t *testing.T) {
	setRemoteEnabled(true)
	defer setRemoteEnabled(true)
	base := "http://100.64.1.2:8765"
	for _, p := range []string{"/system/windows/optimize",
		"/system/windows/optimize/rollback", "/system/windows/optimize/status"} {
		if code, msg := proxyRequestAllowed(proxyReq(http.MethodPost, base+p, nil)); code != 0 {
			t.Fatalf("proxy should allow %s: %d %s", p, code, msg)
		}
	}
	setRemoteEnabled(false)
	for _, p := range []string{"/system/windows/optimize",
		"/system/windows/optimize/rollback"} {
		code, _ := proxyRequestAllowed(proxyReq(http.MethodPost, base+p,
			map[string]string{"X-Family-Token": "m", "X-Agent-Token": "p"}))
		if code == 0 {
			t.Fatalf("paused proxy must block %s", p)
		}
	}
}
