package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 刷机安全冗余：备份完整性/manifest/第二副本、电量门禁、单设备锁定、
// fingerprint 匹配、journal 与救援计划。

func setDetectSnapshot(snap detectSnapshot) {
	// 测试便利：未显式给的机型/版本/槽位补齐全值，专门测字段缺失
	// 的用例直接写 lastDetect，不走这里。
	if snap.Model == "" {
		snap.Model = "Pixel 7"
	}
	if snap.Version == "" {
		snap.Version = "1234567"
	}
	if !snap.SlotKnown {
		snap.Slot, snap.SlotKnown, snap.ABUpdate = "a", true, true
	}
	backupBindMu.Lock()
	lastDetect = snap
	backupBindMu.Unlock()
}

func TestParseBattery(t *testing.T) {
	if level, ok := parseDumpsysBattery("Current Battery Service state:\n  level: 85\n  scale: 100\n"); !ok || level != 85 {
		t.Fatalf("dumpsys 85 应解析，得 %d %v", level, ok)
	}
	if level, ok := parseDumpsysBattery("level: 1\nscale: 2\n"); !ok || level != 50 {
		t.Fatalf("scale 换算应 50，得 %d %v", level, ok)
	}
	for _, bad := range []string{"", "level: abc", "level: 101\nscale: 100", "status: 2"} {
		if _, ok := parseDumpsysBattery(bad); ok {
			t.Fatalf("坏 dumpsys %q 不应解析出电量", bad)
		}
	}
	if level, ok := parseFastbootBattery("(bootloader) battery-level: 72\nOKAY"); !ok || level != 72 {
		t.Fatalf("fastboot 72 应解析，得 %d %v", level, ok)
	}
	// 电压值（mV）不能误当电量百分比放行
	for _, bad := range []string{"battery-level: 4200", "battery-level: ", "FAILED"} {
		if _, ok := parseFastbootBattery(bad); ok {
			t.Fatalf("坏 fastboot 电量 %q 不应解析", bad)
		}
	}
}

func TestBackupVerifyBatteryGate(t *testing.T) {
	root := t.TempDir()
	makeValidBackup(t, root, "panther_SERIAL123")
	cases := map[string]detectSnapshot{
		"电量低于50": {Serial: "SERIAL123", Device: "panther", Fingerprint: testFingerprint,
			Battery: 49, BatteryKnown: true, At: time.Now()},
		"电量读不到": {Serial: "SERIAL123", Device: "panther", Fingerprint: testFingerprint,
			BatteryKnown: false, At: time.Now()},
		"detect过期": {Serial: "SERIAL123", Device: "panther", Fingerprint: testFingerprint,
			Battery: 90, BatteryKnown: true, At: time.Now().Add(-time.Hour)},
		"fingerprint读不到": {Serial: "SERIAL123", Device: "panther",
			Battery: 90, BatteryKnown: true, At: time.Now()},
	}
	for name, snap := range cases {
		t.Run(name, func(t *testing.T) {
			setupBackupGuard(t, "SERIAL123", "panther")
			setDetectSnapshot(snap)
			seedOldBinding(t)
			body := callBackupVerify(t, url.Values{"dir": {root}})
			if strings.Contains(body, `"ok":true`) {
				t.Fatalf("%s 应拒绝备份校验: %s", name, body)
			}
			assertBindingCleared(t)
		})
	}
	// 恰好 50% 放行
	setupBackupGuard(t, "SERIAL123", "panther")
	setDetectSnapshot(detectSnapshot{Serial: "SERIAL123", Device: "panther",
		Fingerprint: testFingerprint, Battery: 50, BatteryKnown: true, At: time.Now()})
	if body := callBackupVerify(t, url.Values{"dir": {root}}); !strings.Contains(body, `"ok":true`) {
		t.Fatalf("电量 50%% 应放行: %s", body)
	}
}

func TestBackupVerifySingleDeviceLock(t *testing.T) {
	root := t.TempDir()
	makeValidBackup(t, root, "panther_SERIAL123")
	dev := func(serial, state string) map[string]string {
		return map[string]string{"serial": serial, "state": state}
	}
	cases := map[string]deviceLists{
		"两台adb": {ADBFound: true, FastbootFound: true,
			ADB: []map[string]string{dev("SERIAL123", "device"), dev("OTHER999", "device")}},
		"adb加fastboot": {ADBFound: true, FastbootFound: true,
			ADB:      []map[string]string{dev("SERIAL123", "device")},
			Fastboot: []map[string]string{dev("OTHER999", "fastboot")}},
		"第二台unauthorized": {ADBFound: true, FastbootFound: true,
			ADB: []map[string]string{dev("SERIAL123", "device"), dev("OTHER999", "unauthorized")}},
		"零台": {ADBFound: true, FastbootFound: true},
		"序列号不符": {ADBFound: true, FastbootFound: true,
			ADB: []map[string]string{dev("OTHER999", "device")}},
		"本机在fastboot": {ADBFound: true, FastbootFound: true,
			Fastboot: []map[string]string{dev("SERIAL123", "fastboot")}},
		"工具缺失": {ADBFound: false, FastbootFound: true,
			ADB: []map[string]string{dev("SERIAL123", "device")}},
	}
	for name, lists := range cases {
		t.Run(name, func(t *testing.T) {
			setupBackupGuard(t, "SERIAL123", "panther")
			listDevicesFn = func(ctx context.Context) deviceLists { return lists }
			seedOldBinding(t)
			body := callBackupVerify(t, url.Values{"dir": {root}})
			if strings.Contains(body, `"ok":true`) {
				t.Fatalf("%s 应拒绝: %s", name, body)
			}
			assertBindingCleared(t)
		})
	}
}

func TestBackupManifestLifecycle(t *testing.T) {
	setupBackupGuard(t, "SERIAL123", "panther")
	root := t.TempDir()
	dir := makeValidBackup(t, root, "panther_SERIAL123")

	// 无 manifest 且未显式 create_manifest：拒绝，不自动盖章
	body := callBackupVerify(t, url.Values{"dir": {root}, "create_manifest": {"false"}})
	if strings.Contains(body, `"ok":true`) || !strings.Contains(body, "manifest") {
		t.Fatalf("无 manifest 应拒绝并说明: %s", body)
	}
	// 首次显式生成：manifest 记录 fingerprint+哈希+大小，可选缺失明确记录
	body = callBackupVerify(t, url.Values{"dir": {root}})
	if !strings.Contains(body, `"ok":true`) || !strings.Contains(body, `"manifest_created":true`) ||
		!strings.Contains(body, `"missing_optional":["vendor_boot","dtbo"]`) {
		t.Fatalf("首次生成 manifest 应放行并记录可选缺失: %s", body)
	}
	manifest, exists, err := loadBackupManifest(dir)
	if err != nil || !exists || manifest.Fingerprint != testFingerprint ||
		len(manifest.Partitions) != 3 || manifest.Partitions["boot"].SHA256 == "" ||
		manifest.Partitions["boot"].Size != (1<<20)+1 {
		t.Fatalf("manifest 内容不对: %+v err=%v", manifest, err)
	}
	// 第二副本存在且哈希一致，journal 落盘
	copyDir := dir + ".copy"
	for _, name := range []string{"boot.img", "init_boot.img", "vbmeta.img", "manifest.json", "flash-journal.json"} {
		if _, err := os.Stat(filepath.Join(copyDir, name)); err != nil {
			t.Fatalf("第二副本缺 %s: %v", name, err)
		}
	}
	if !recheckBackupBindingHashes(context.Background()) {
		t.Fatal("主副本+第二副本+manifest 未变时复检应通过")
	}
	// 再次校验（不带 create）走 manifest 复核放行
	body = callBackupVerify(t, url.Values{"dir": {root}, "create_manifest": {"false"}})
	if !strings.Contains(body, `"ok":true`) || !strings.Contains(body, `"manifest_created":false`) {
		t.Fatalf("manifest 复核应放行: %s", body)
	}
	// fingerprint 变了（OTA 后）：manifest 不一致拒绝，create 也不能覆盖
	setDetectSnapshot(detectSnapshot{Serial: "SERIAL123", Device: "panther",
		Fingerprint: "google/panther/panther:15/AP3A.999/999:user/release-keys",
		Battery:     90, BatteryKnown: true, At: time.Now()})
	seedOldBinding(t)
	body = callBackupVerify(t, url.Values{"dir": {root}}) // create_manifest=true
	if strings.Contains(body, `"ok":true`) || !strings.Contains(body, "fingerprint") {
		t.Fatalf("fingerprint 不一致应拒绝且不可覆盖盖章: %s", body)
	}
	assertBindingCleared(t)
	// fingerprint 恢复但镜像被换：哈希与 manifest 不一致拒绝
	setDetectSnapshot(detectSnapshot{Serial: "SERIAL123", Device: "panther",
		Fingerprint: testFingerprint, Battery: 90, BatteryKnown: true, At: time.Now()})
	writeTestImage(t, filepath.Join(dir, "boot.img"), "ANDROID!", (1<<20)+77)
	body = callBackupVerify(t, url.Values{"dir": {root}, "create_manifest": {"false"}})
	if strings.Contains(body, `"ok":true`) {
		t.Fatalf("镜像哈希与 manifest 不一致应拒绝: %s", body)
	}
}

func TestBackupOptionalAndDualSlot(t *testing.T) {
	setupBackupGuard(t, "SERIAL123", "panther")
	root := t.TempDir()
	dir := filepath.Join(root, "panther_SERIAL123")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// 双槽 boot/vbmeta + vendor_boot + dtbo 全备齐
	writeTestImage(t, filepath.Join(dir, "boot_a.img"), "ANDROID!", (1<<20)+1)
	writeTestImage(t, filepath.Join(dir, "boot_b.img"), "ANDROID!", (1<<20)+2)
	writeTestImage(t, filepath.Join(dir, "init_boot_a.img"), "ANDROID!", (1<<20)+3)
	writeTestImage(t, filepath.Join(dir, "init_boot_b.img"), "ANDROID!", (1<<20)+4)
	writeTestImage(t, filepath.Join(dir, "vendor_boot.img"), "VNDRBOOT", (1<<20)+5)
	dtbo := make([]byte, (1<<20)+6)
	copy(dtbo, []byte{0xD7, 0xB7, 0xAB, 0x1E})
	if err := os.WriteFile(filepath.Join(dir, "dtbo.img"), dtbo, 0o600); err != nil {
		t.Fatal(err)
	}
	writeTestImage(t, filepath.Join(dir, "vbmeta_a.img"), "AVB0", 8192)
	writeTestImage(t, filepath.Join(dir, "vbmeta_b.img"), "AVB0", 8193)
	body := callBackupVerify(t, url.Values{"dir": {root}})
	if !strings.Contains(body, `"ok":true`) || !strings.Contains(body, `"missing_optional":[]`) ||
		!strings.Contains(body, `"boot_a"`) || !strings.Contains(body, `"vbmeta_b"`) {
		t.Fatalf("双槽全备应放行并记录两槽: %s", body)
	}
	manifest, _, _ := loadBackupManifest(dir)
	if len(manifest.Partitions) != 8 {
		t.Fatalf("manifest 应记录 8 个条目，得 %d", len(manifest.Partitions))
	}
	// 清单内明确要求 vendor_boot 时缺失即拒绝（另一目录验证）
	root2 := t.TempDir()
	makeValidBackup(t, root2, "panther_SERIAL123")
	body = callBackupVerify(t, url.Values{"dir": {root2},
		"partitions": {"boot,init_boot,vbmeta,vendor_boot,dtbo"}})
	if strings.Contains(body, `"ok":true`) {
		t.Fatalf("清单明确要求的可选分区缺失应拒绝: %s", body)
	}
	// 只有单槽：放行但 missing_slots 明确记录
	root3 := t.TempDir()
	dir3 := filepath.Join(root3, "panther_SERIAL123")
	if err := os.MkdirAll(dir3, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestImage(t, filepath.Join(dir3, "boot_a.img"), "ANDROID!", (1<<20)+1)
	writeTestImage(t, filepath.Join(dir3, "init_boot.img"), "ANDROID!", (1<<20)+2)
	writeTestImage(t, filepath.Join(dir3, "vbmeta.img"), "AVB0", 8192)
	body = callBackupVerify(t, url.Values{"dir": {root3}})
	if !strings.Contains(body, `"ok":true`) || !strings.Contains(body, `"missing_slots":["boot_b"]`) {
		t.Fatalf("单槽应放行并记录缺槽: %s", body)
	}
	// 无槽位+带槽位并存：歧义拒绝
	writeTestImage(t, filepath.Join(dir3, "boot.img"), "ANDROID!", (1<<20)+9)
	body = callBackupVerify(t, url.Values{"dir": {root3}, "create_manifest": {"false"}})
	if strings.Contains(body, `"ok":true`) {
		t.Fatalf("无槽位与带槽位并存应拒绝: %s", body)
	}
	// dtbo 魔数坏： present-but-invalid 拒绝（不能当缺失放过）
	root4 := t.TempDir()
	dir4 := makeValidBackup(t, root4, "panther_SERIAL123")
	writeTestImage(t, filepath.Join(dir4, "dtbo.img"), "XXXX", 8192)
	body = callBackupVerify(t, url.Values{"dir": {root4}})
	if strings.Contains(body, `"ok":true`) {
		t.Fatalf("坏 dtbo 应拒绝: %s", body)
	}
}

func TestSecondCopyRecheckAndRepair(t *testing.T) {
	setupBackupGuard(t, "SERIAL123", "panther")
	root := t.TempDir()
	dir := makeValidBackup(t, root, "panther_SERIAL123")
	if body := callBackupVerify(t, url.Values{"dir": {root}}); !strings.Contains(body, `"ok":true`) {
		t.Fatalf("首次校验应放行: %s", body)
	}
	// 第二副本被损坏：flash 前复检作废绑定
	writeTestImage(t, filepath.Join(dir+".copy", "boot.img"), "ANDROID!", (1<<20)+55)
	if recheckBackupBindingHashes(context.Background()) {
		t.Fatal("第二副本损坏时复检应失败")
	}
	if backupBindingValid() {
		t.Fatal("复检失败后绑定应作废")
	}
	// 重新校验会从已验证主副本修复第二副本并复核哈希
	body := callBackupVerify(t, url.Values{"dir": {root}, "create_manifest": {"false"}})
	if !strings.Contains(body, `"ok":true`) || !strings.Contains(body, `"second_copy_ok":true`) {
		t.Fatalf("重新校验应修复第二副本: %s", body)
	}
	if !recheckBackupBindingHashes(context.Background()) {
		t.Fatal("修复后复检应通过")
	}
}

func TestFlashJournalAndRescuePlan(t *testing.T) {
	setupBackupGuard(t, "SERIAL123", "panther")
	root := t.TempDir()
	dir := makeValidBackup(t, root, "panther_SERIAL123")
	writeTestImage(t, filepath.Join(dir, "vendor_boot.img"), "VNDRBOOT", (1<<20)+5)
	body := callBackupVerify(t, url.Values{"dir": {root}})
	if !strings.Contains(body, `"ok":true`) || !strings.Contains(body, `"flash_execution_wired":false`) {
		t.Fatalf("校验应放行且标注执行未接入: %s", body)
	}
	journal, err := loadFlashJournal(dir)
	if err != nil || journal.ExecutionWired || len(journal.Steps) != 4 {
		t.Fatalf("journal 应落盘 4 步且 execution_wired=false: %+v err=%v", journal, err)
	}
	for _, step := range journal.Steps {
		if step.Status != "planned" || step.SHA256 == "" || step.Size == 0 {
			t.Fatalf("journal 步骤应 planned+哈希+大小: %+v", step)
		}
	}
	// 救援顺序：vendor_boot/init_boot/boot 在 vbmeta 之前，含绝不重启警告
	plan := strings.Join(journal.RescuePlan, "\n")
	idx := func(s string) int { return strings.Index(plan, s) }
	if !(idx("flash vendor_boot") < idx("flash init_boot") &&
		idx("flash init_boot") < idx("flash boot ") &&
		idx("flash boot ") < idx("flash vbmeta")) {
		t.Fatalf("救援顺序应 vbmeta 最后:\n%s", plan)
	}
	if !strings.Contains(plan, "绝不重启") || !strings.Contains(plan, "fastboot devices") {
		t.Fatalf("救援计划应含单设备核对与绝不重启警告:\n%s", plan)
	}
	// GET 查询（绑定路径与 dir 直读路径）
	for _, u := range []string{"/phone/flash/journal", "/phone/flash/journal?dir=" + url.QueryEscape(dir)} {
		req := httptest.NewRequest(http.MethodGet, u, nil)
		req.Header.Set("X-Agent-Token", token)
		rec := httptest.NewRecorder()
		handleFlashJournal(rec, req)
		if !strings.Contains(rec.Body.String(), `"ok":true`) ||
			!strings.Contains(rec.Body.String(), "rescue_plan") {
			t.Fatalf("journal 查询 %s 应成功: %s", u, rec.Body.String())
		}
	}
	// 登记手工步骤 done（单设备+电量门禁通过）并落盘到两处
	req := httptest.NewRequest(http.MethodPost, "/phone/flash/journal/step",
		strings.NewReader(`{"partition":"boot","status":"done","note":"manual"}`))
	req.Header.Set("X-Agent-Token", token)
	rec := httptest.NewRecorder()
	handleFlashJournalStep(rec, req)
	if !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("登记 done 应成功: %s", rec.Body.String())
	}
	for _, d := range []string{dir, dir + ".copy"} {
		j, err := loadFlashJournal(d)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, s := range j.Steps {
			if s.Partition == "boot" && s.Status == "done" {
				found = true
			}
		}
		if !found {
			t.Fatalf("%s journal 应记录 boot=done", d)
		}
	}
	// 登记 failed 回救援计划+绝不重启警告；未知分区拒绝
	req = httptest.NewRequest(http.MethodPost, "/phone/flash/journal/step",
		strings.NewReader(`{"partition":"vbmeta","status":"failed"}`))
	req.Header.Set("X-Agent-Token", token)
	rec = httptest.NewRecorder()
	handleFlashJournalStep(rec, req)
	if !strings.Contains(rec.Body.String(), "绝不重启") ||
		!strings.Contains(rec.Body.String(), "rescue_plan") {
		t.Fatalf("登记 failed 应回救援路径: %s", rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodPost, "/phone/flash/journal/step",
		strings.NewReader(`{"partition":"system","status":"done"}`))
	req.Header.Set("X-Agent-Token", token)
	rec = httptest.NewRecorder()
	handleFlashJournalStep(rec, req)
	if strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("journal 外分区应拒绝: %s", rec.Body.String())
	}
	// 重复校验保留已登记步骤状态，不抹记录
	body = callBackupVerify(t, url.Values{"dir": {root}, "create_manifest": {"false"}})
	if !strings.Contains(body, `"ok":true`) {
		t.Fatalf("重复校验应放行: %s", body)
	}
	journal, _ = loadFlashJournal(dir)
	status := map[string]string{}
	for _, s := range journal.Steps {
		status[s.Partition] = s.Status
	}
	if status["boot"] != "done" || status["vbmeta"] != "failed" {
		t.Fatalf("重复校验应保留步骤状态，得 %v", status)
	}
	// journal JSON 可独立解析（客服/救援时直读文件）
	data, err := os.ReadFile(filepath.Join(dir, "flash-journal.json"))
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil || raw["execution_wired"] != false {
		t.Fatalf("journal 文件应含 execution_wired=false: %v %v", raw["execution_wired"], err)
	}
}

func TestJournalStepGateBatteryAndDevices(t *testing.T) {
	setupBackupGuard(t, "SERIAL123", "panther")
	root := t.TempDir()
	makeValidBackup(t, root, "panther_SERIAL123")
	if body := callBackupVerify(t, url.Values{"dir": {root}}); !strings.Contains(body, `"ok":true`) {
		t.Fatalf("校验应放行: %s", body)
	}
	step := func(status string) string {
		req := httptest.NewRequest(http.MethodPost, "/phone/flash/journal/step",
			strings.NewReader(`{"partition":"boot","status":"`+status+`"}`))
		req.Header.Set("X-Agent-Token", token)
		rec := httptest.NewRecorder()
		handleFlashJournalStep(rec, req)
		return rec.Body.String()
	}
	// 电量掉到门槛下：登记 running/done 拒绝，登记 failed 不挡
	setDetectSnapshot(detectSnapshot{Serial: "SERIAL123", Device: "panther",
		Fingerprint: testFingerprint, Battery: 30, BatteryKnown: true, At: time.Now()})
	if body := step("done"); strings.Contains(body, `"ok":true`) {
		t.Fatalf("低电量登记 done 应拒绝: %s", body)
	}
	if body := step("failed"); !strings.Contains(body, `"ok":true`) {
		t.Fatalf("低电量登记 failed 不应被挡: %s", body)
	}
	// 多台设备：登记 done 拒绝
	setDetectSnapshot(detectSnapshot{Serial: "SERIAL123", Device: "panther",
		Fingerprint: testFingerprint, Battery: 90, BatteryKnown: true, At: time.Now()})
	listDevicesFn = func(ctx context.Context) deviceLists {
		return deviceLists{ADBFound: true, FastbootFound: true,
			ADB:      []map[string]string{{"serial": "SERIAL123", "state": "device"}},
			Fastboot: []map[string]string{{"serial": "OTHER999", "state": "fastboot"}}}
	}
	if body := step("done"); strings.Contains(body, `"ok":true`) {
		t.Fatalf("多台设备登记 done 应拒绝: %s", body)
	}
	// 本机在 fastboot（手工刷机中）：单台允许登记
	listDevicesFn = func(ctx context.Context) deviceLists {
		return deviceLists{ADBFound: true, FastbootFound: true,
			Fastboot: []map[string]string{{"serial": "SERIAL123", "state": "fastboot"}}}
	}
	if body := step("done"); !strings.Contains(body, `"ok":true`) {
		t.Fatalf("单台 fastboot 登记 done 应放行: %s", body)
	}
}
