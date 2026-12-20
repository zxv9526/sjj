package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// 单设备枚举 fail-closed：超时/解析失败不等于 0 台。
func TestParseDeviceListStrictFailClosed(t *testing.T) {
	ok, err := parseDeviceListStrict("List of devices attached\nSERIAL123\tdevice product:panther\n", "adb")
	if err != nil || len(ok) != 1 {
		t.Fatalf("正常 adb 输出应解析: %v %v", ok, err)
	}
	if _, err := parseDeviceListStrict("", "fastboot"); err != nil {
		t.Fatalf("fastboot 空输出（成功退出）应是 0 台: %v", err)
	}
	bad := []struct{ out, kind string }{
		{"(timeout)", "adb"},           // 旧吞错误标记
		{"SERIAL123\tdevice\n", "adb"}, // 缺表头
		{"List of devices attached\n????????????\tno permissions\n", "adb"}, // 序列号非法=有设备读不清
		{"List of devices attached\nSERIAL123\tweirdstate\n", "adb"},
		{"List of devices attached\nSERIAL123\tdevice\nSERIAL123\tdevice\n", "adb"}, // 重复
		{"SERIAL123\tfastboot\nOTHER999\tbogus\n", "fastboot"},
		{"SERIAL123 fastboot\n...(output truncated)", "fastboot"},
		{"garbage line here", "fastboot"},
	}
	for _, tc := range bad {
		if _, err := parseDeviceListStrict(tc.out, tc.kind); err == nil {
			t.Errorf("应解析失败（未知）: kind=%s out=%q", tc.kind, tc.out)
		}
	}
}

func TestCheckSingleDeviceToolErrorNotZero(t *testing.T) {
	oldList := listDevicesFn
	t.Cleanup(func() { listDevicesFn = oldList })
	oneFB := []map[string]string{{"serial": "SERIAL123", "state": "fastboot"}}
	oneADB := []map[string]string{{"serial": "SERIAL123", "state": "device"}}
	cases := map[string]deviceLists{
		// 关键回归：adb 超时被当 0 台时，fastboot 一台合计=1 误放行。
		"adb超时+fastboot一台": {ADBFound: true, FastbootFound: true,
			ADBErr: errors.New("adb devices failed (timeout): device count unknown"), Fastboot: oneFB},
		"fastboot解析失败+adb一台": {ADBFound: true, FastbootFound: true,
			ADB: oneADB, FastbootErr: errors.New("fastboot devices output unparseable")},
		"双双超时": {ADBFound: true, FastbootFound: true,
			ADBErr: errors.New("adb devices failed (timeout): device count unknown"), FastbootErr: errors.New("fastboot devices failed (timeout): device count unknown")},
	}
	for name, lists := range cases {
		listDevicesFn = func(ctx context.Context) deviceLists { return lists }
		if _, err := checkSingleDevice(context.Background(), "SERIAL123", true); err == nil ||
			!strings.Contains(err.Error(), "unknown") && !strings.Contains(err.Error(), "unparseable") {
			t.Errorf("%s 应拒绝且说明未知，得 %v", name, err)
		}
	}
	// 枚举可信且恰好一台仍放行。
	listDevicesFn = func(ctx context.Context) deviceLists {
		return deviceLists{ADBFound: true, FastbootFound: true, ADB: oneADB}
	}
	if mode, err := checkSingleDevice(context.Background(), "SERIAL123", false); err != nil || mode != "adb" {
		t.Fatalf("单台应放行: %s %v", mode, err)
	}
}

func TestPhoneStatusEnumerationErrorNotSingle(t *testing.T) {
	setupBackupGuard(t, "SERIAL123", "panther")
	listDevicesFn = func(ctx context.Context) deviceLists {
		return deviceLists{ADBFound: true, FastbootFound: true,
			ADBErr:   errors.New("adb devices failed (timeout): device count unknown"),
			Fastboot: []map[string]string{{"serial": "SERIAL123", "state": "fastboot"}}}
	}
	req := httptest.NewRequest(http.MethodGet, "/phone/status", nil)
	req.Header.Set("X-Agent-Token", token)
	rec := httptest.NewRecorder()
	handlePhoneStatus(rec, req)
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp["single_device"] != false || resp["device_count_unknown"] != true ||
		resp["device_list_error"] == nil {
		t.Fatalf("枚举失败不得报 single_device: %v", resp)
	}
}

func TestSlotFromProps(t *testing.T) {
	cases := []struct {
		props map[string]string
		slot  string
		known bool
	}{
		{map[string]string{"ro.build.slot_suffix": "_a"}, "a", true},
		{map[string]string{"ro.build.slot_suffix": "_b", "ro.build.ab_update": "true"}, "b", true},
		{map[string]string{"ro.build.ab_update": "false"}, "none", true},
		{map[string]string{"ro.build.ab_update": "true"}, "", false}, // A/B 但当前槽读不到
		{map[string]string{}, "", false},
		{map[string]string{"ro.build.slot_suffix": "_c"}, "", false},
	}
	for _, tc := range cases {
		slot, known, _ := slotFromProps(tc.props)
		if slot != tc.slot || known != tc.known {
			t.Errorf("slotFromProps(%v)=%q,%v want %q,%v", tc.props, slot, known, tc.slot, tc.known)
		}
	}
}

// 备份绑定字段缺失 fail-closed + 当前槽覆盖。
func TestBackupVerifyMissingBindingFieldsAndWrongSlot(t *testing.T) {
	root := t.TempDir()
	makeValidBackup(t, root, "panther_SERIAL123")
	full := detectSnapshot{Serial: "SERIAL123", Device: "panther",
		Fingerprint: testFingerprint, Model: "Pixel 7", Version: "1234567",
		Slot: "a", SlotKnown: true, ABUpdate: true,
		Battery: 90, BatteryKnown: true, At: time.Now()}
	for name, mutate := range map[string]func(*detectSnapshot){
		"model缺失":  func(s *detectSnapshot) { s.Model = "" },
		"slot未知":   func(s *detectSnapshot) { s.Slot, s.SlotKnown = "", false },
		"device缺失": func(s *detectSnapshot) { s.Device = "" },
	} {
		setupBackupGuard(t, "SERIAL123", "panther")
		snap := full
		mutate(&snap)
		backupBindMu.Lock()
		lastDetect = snap
		backupBindMu.Unlock()
		seedOldBinding(t)
		body := callBackupVerify(t, url.Values{"dir": {root}})
		if strings.Contains(body, `"ok":true`) {
			t.Errorf("%s 应拒绝: %s", name, body)
		}
		assertBindingCleared(t)
	}

	// 只有另一槽（b）必需镜像、当前槽 a：拒绝。
	setupBackupGuard(t, "SERIAL123", "panther")
	root2 := t.TempDir()
	dir2 := filepath.Join(root2, "panther_SERIAL123")
	if err := os.MkdirAll(dir2, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestImage(t, filepath.Join(dir2, "boot_b.img"), "ANDROID!", (1<<20)+1)
	writeTestImage(t, filepath.Join(dir2, "init_boot_b.img"), "ANDROID!", (1<<20)+2)
	writeTestImage(t, filepath.Join(dir2, "vbmeta_b.img"), "AVB0", 8192)
	seedOldBinding(t)
	body := callBackupVerify(t, url.Values{"dir": {root2}})
	if strings.Contains(body, `"ok":true`) || !strings.Contains(body, "boot_a") {
		t.Fatalf("只有另一槽应拒绝并指出缺当前槽: %s", body)
	}
	assertBindingCleared(t)

	// 可选分区只有另一槽：present-but-unusable，同样拒绝。
	root3 := t.TempDir()
	dir3 := makeValidBackup(t, root3, "panther_SERIAL123")
	writeTestImage(t, filepath.Join(dir3, "vendor_boot_b.img"), "VNDRBOOT", (1<<20)+5)
	body = callBackupVerify(t, url.Values{"dir": {root3}})
	if strings.Contains(body, `"ok":true`) {
		t.Fatalf("vendor_boot 只有另一槽应拒绝: %s", body)
	}
}

func mustSymlink(t *testing.T, oldname, newname string) {
	t.Helper()
	if err := os.Symlink(oldname, newname); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
}

// 符号链接逃逸：镜像/manifest/备份目录/第二副本任一是链接都拒绝。
func TestBackupVerifyRejectsSymlinks(t *testing.T) {
	// 镜像是链接（指向目录外同魔数文件，哈希也对）仍拒绝。
	setupBackupGuard(t, "SERIAL123", "panther")
	root := t.TempDir()
	dir := makeValidBackup(t, root, "panther_SERIAL123")
	outside := filepath.Join(t.TempDir(), "evil-boot.img")
	writeTestImage(t, outside, "ANDROID!", (1<<20)+1)
	if err := os.Remove(filepath.Join(dir, "boot.img")); err != nil {
		t.Fatal(err)
	}
	mustSymlink(t, outside, filepath.Join(dir, "boot.img"))
	seedOldBinding(t)
	if body := callBackupVerify(t, url.Values{"dir": {root}}); strings.Contains(body, `"ok":true`) {
		t.Fatalf("符号链接镜像应拒绝: %s", body)
	}
	assertBindingCleared(t)

	// manifest 是链接拒绝。
	root2 := t.TempDir()
	dir2 := makeValidBackup(t, root2, "panther_SERIAL123")
	realManifest := filepath.Join(t.TempDir(), "manifest.json")
	if err := os.WriteFile(realManifest, []byte(`{"version":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	mustSymlink(t, realManifest, filepath.Join(dir2, "manifest.json"))
	if body := callBackupVerify(t, url.Values{"dir": {root2}}); strings.Contains(body, `"ok":true`) {
		t.Fatalf("符号链接 manifest 应拒绝: %s", body)
	}

	// 备份目录本身是链接（dir 直指链接）拒绝。
	root3 := t.TempDir()
	realDir := makeValidBackup(t, root3, "panther_SERIAL123")
	linkParent := t.TempDir()
	link := filepath.Join(linkParent, "panther_SERIAL123")
	mustSymlink(t, realDir, link)
	if body := callBackupVerify(t, url.Values{"dir": {link}}); strings.Contains(body, `"ok":true`) {
		t.Fatalf("符号链接备份目录应拒绝: %s", body)
	}

	// 第二副本目录预埋链接拒绝（副本不能写到目录外）。
	root4 := t.TempDir()
	dir4 := makeValidBackup(t, root4, "panther_SERIAL123")
	mustSymlink(t, t.TempDir(), dir4+".copy")
	if body := callBackupVerify(t, url.Values{"dir": {root4}}); strings.Contains(body, `"ok":true`) {
		t.Fatalf("符号链接第二副本目录应拒绝: %s", body)
	}

	// 校验通过后第二副本文件被换成链接：复检作废绑定。
	root5 := t.TempDir()
	dir5 := makeValidBackup(t, root5, "panther_SERIAL123")
	if body := callBackupVerify(t, url.Values{"dir": {root5}}); !strings.Contains(body, `"ok":true`) {
		t.Fatalf("正常校验应放行: %s", body)
	}
	copyBoot := filepath.Join(dir5+".copy", "boot.img")
	if err := os.Remove(copyBoot); err != nil {
		t.Fatal(err)
	}
	mustSymlink(t, filepath.Join(dir5, "boot.img"), copyBoot)
	if recheckBackupBindingHashes(context.Background()) {
		t.Fatal("第二副本变符号链接后复检应失败")
	}
	if backupBindingValid() {
		t.Fatal("复检失败后绑定应作废")
	}
}

// manifest 残缺/字段不一致不能被合并盖章。
func TestManifestRequiredCoverageAndFieldMismatch(t *testing.T) {
	setupBackupGuard(t, "SERIAL123", "panther")
	root := t.TempDir()
	dir := makeValidBackup(t, root, "panther_SERIAL123")
	if body := callBackupVerify(t, url.Values{"dir": {root}}); !strings.Contains(body, `"ok":true`) {
		t.Fatalf("首次校验应放行: %s", body)
	}
	manifest, _, err := loadBackupManifest(dir)
	if err != nil || manifest.Model != "Pixel 7" || manifest.Slot != "a" ||
		manifest.VersionStr != "1234567" {
		t.Fatalf("manifest 应记录 model/slot/version: %+v err=%v", manifest, err)
	}
	// 槽位被改成 b：再次校验拒绝。
	manifest.Slot = "b"
	if err := writeJSONAtomic(filepath.Join(dir, backupManifestName), manifest); err != nil {
		t.Fatal(err)
	}
	seedOldBinding(t)
	if body := callBackupVerify(t, url.Values{"dir": {root}, "create_manifest": {"false"}}); strings.Contains(body, `"ok":true`) ||
		!strings.Contains(body, "slot") {
		t.Fatalf("manifest 槽位不一致应拒绝: %s", body)
	}
	assertBindingCleared(t)
	// 只剩 boot 的残缺 manifest：拒绝合并盖章。
	manifest.Slot = "a"
	delete(manifest.Partitions, "init_boot")
	delete(manifest.Partitions, "vbmeta")
	if err := writeJSONAtomic(filepath.Join(dir, backupManifestName), manifest); err != nil {
		t.Fatal(err)
	}
	if body := callBackupVerify(t, url.Values{"dir": {root}}); strings.Contains(body, `"ok":true`) ||
		!strings.Contains(body, "required partition") {
		t.Fatalf("残缺 manifest 应拒绝: %s", body)
	}
}

func callFlashPlan(t *testing.T, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/phone/flash/plan", strings.NewReader(body))
	req.Header.Set("X-Agent-Token", token)
	rec := httptest.NewRecorder()
	handleFlashPlan(rec, req)
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("plan resp not json: %v %s", err, rec.Body.String())
	}
	return rec.Code, resp
}

// dry-run 计划：回显目标序列号与步骤，明确不执行/danger 未接入。
func TestFlashPlanDryRunOnly(t *testing.T) {
	setupBackupGuard(t, "SERIAL123", "panther")
	root := t.TempDir()
	makeValidBackup(t, root, "panther_SERIAL123")
	if body := callBackupVerify(t, url.Values{"dir": {root}}); !strings.Contains(body, `"ok":true`) {
		t.Fatalf("备份校验应放行: %s", body)
	}
	sha := strings.Repeat("b", 64)
	_, resp := callFlashPlan(t, `{"serial":"SERIAL123","steps":[`+
		`{"partition":"boot","image_name":"patched-boot.img","image_sha256":"`+sha+`"},`+
		`{"partition":"init_boot","image_name":"patched-init_boot.img","image_sha256":"`+sha+`"}]}`)
	if resp["ok"] != true || resp["dry_run"] != true || resp["executable"] != false ||
		resp["danger_wired"] != false || resp["flash_execution_wired"] != false ||
		resp["danger_confirmation_consumed"] != false {
		t.Fatalf("计划须标注 dry-run 且未接入: %v", resp)
	}
	target, _ := resp["target"].(map[string]any)
	if target["serial"] != "SERIAL123" || target["device"] != "panther" ||
		target["model"] != "Pixel 7" || target["slot"] != "a" {
		t.Fatalf("计划须回显目标序列号/机型/槽位: %v", target)
	}
	steps, _ := resp["steps"].([]any)
	if len(steps) != 2 {
		t.Fatalf("应回显 2 步: %v", resp["steps"])
	}
	first, _ := steps[0].(map[string]any)
	if first["resolved_partition"] != "boot_a" || first["backup_partition"] != "boot" ||
		first["image_sha256"] != sha {
		t.Fatalf("第一步应解析到当前槽并带备份覆盖: %v", first)
	}
	argv, _ := first["would_run_argv_not_executed"].([]any)
	if len(argv) != 6 || argv[2] != "SERIAL123" || argv[4] != "boot_a" {
		t.Fatalf("would-run argv 应带目标序列号: %v", argv)
	}
	if resp["plan_id"] == "" || resp["expires_at"] == "" || resp["plan_stored"] != true {
		t.Fatalf("计划应带 plan_id/expires_at 且已保存: %v", resp)
	}
	if target["unlock_state"] != "unlocked" {
		t.Fatalf("计划应回显解锁状态: %v", target)
	}
	stored, _, ok := getStoredFlashPlan(resp["plan_id"].(string))
	if !ok || stored.Serial != "SERIAL123" || len(stored.Steps) != 2 ||
		stored.Steps[0].ImageSHA != sha || stored.Steps[0].BackupSHA == "" ||
		stored.BackupDir == "" {
		t.Fatalf("服务端应保存绑 serial/镜像哈希/备份的计划: %+v ok=%v", stored, ok)
	}

	img := `,"image_name":"patched.img","image_sha256":"` + sha + `"`
	rejects := map[string]string{
		"序列号不符":  `{"serial":"OTHER999","steps":[{"partition":"boot"` + img + `}]}`,
		"另一槽":    `{"steps":[{"partition":"boot_b"` + img + `}]}`,
		"无备份覆盖":  `{"steps":[{"partition":"recovery"` + img + `}]}`,
		"未知分区":   `{"steps":[{"partition":"system"` + img + `}]}`,
		"空步骤":    `{"steps":[]}`,
		"重复分区":   `{"steps":[{"partition":"boot"` + img + `},{"partition":"boot_a"` + img + `}]}`,
		"镜像名带路径": `{"steps":[{"partition":"boot","image_name":"../boot.img","image_sha256":"` + sha + `"}]}`,
		"镜像哈希非法": `{"steps":[{"partition":"boot","image_name":"patched.img","image_sha256":"xyz"}]}`,
		"缺镜像哈希":  `{"steps":[{"partition":"boot","image_name":"patched.img"}]}`,
		"缺镜像名":   `{"steps":[{"partition":"boot","image_sha256":"` + sha + `"}]}`,
		"简写无镜像":  `{"partitions":["boot"]}`,
	}
	for name, body := range rejects {
		if _, resp := callFlashPlan(t, body); resp["ok"] == true {
			t.Errorf("%s 应拒绝生成计划: %v", name, resp)
		}
	}
	// 单设备枚举超时：拒绝生成计划（不等于 0 台）。
	listDevicesFn = func(ctx context.Context) deviceLists {
		return deviceLists{ADBFound: true, FastbootFound: true,
			ADBErr: errors.New("adb devices failed (timeout): device count unknown")}
	}
	if _, resp := callFlashPlan(t, `{"steps":[{"partition":"boot"`+img+`}]}`); resp["ok"] == true {
		t.Fatalf("枚举超时应拒绝生成计划: %v", resp)
	}
	// 无备份绑定：拒绝。
	clearBackupBinding()
	if _, resp := callFlashPlan(t, `{"steps":[{"partition":"boot"`+img+`}]}`); resp["ok"] == true {
		t.Fatalf("无备份绑定应拒绝生成计划: %v", resp)
	}
	// GET 不生成计划。
	req := httptest.NewRequest(http.MethodGet, "/phone/flash/plan", nil)
	req.Header.Set("X-Agent-Token", token)
	rec := httptest.NewRecorder()
	handleFlashPlan(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET plan 应 405，得 %d", rec.Code)
	}
}

// 弹窗拒绝/过期：拒绝后核心 ack/consume 都失败，状态带过期时刻。
func TestInstructRejectBlocksAckAndExpiryVisible(t *testing.T) {
	oldToken := token
	token = "test-token-instruct-reject-ack"
	atomic.StoreInt32(&remoteEnabled, 1)
	setExecAuditDir(t.TempDir())
	instructMu.Lock()
	instructID, instructTitle, instructDanger = 11, "刷机确认", true
	instructAcked, instructConsumed = false, false
	instructRejectedID = 0
	instructCreatedAt, instructAckedAt = time.Now(), time.Time{}
	instructPlan, instructPlanID, instructAckNonce = nil, "", ""
	instructMu.Unlock()
	t.Cleanup(func() {
		token = oldToken
		instructMu.Lock()
		instructID, instructDanger, instructAcked, instructConsumed = 0, false, false, false
		instructRejectedID = 0
		instructMu.Unlock()
	})
	if _, ok := rejectInstruct(11); !ok {
		t.Fatal("拒绝应成功")
	}
	if _, ok := ackInstruct(11); ok {
		t.Fatal("拒绝后不能再确认同一弹窗")
	}
	if consumeDangerConfirmation(11) {
		t.Fatal("拒绝后不能消费确认")
	}
	req := httptest.NewRequest(http.MethodGet, "/phone/instruct/status", nil)
	req.Header.Set("X-Agent-Token", token)
	rec := httptest.NewRecorder()
	handleInstructStatusWithReject(rec, req)
	var st map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st["state"] != "rejected" || st["expires_at"] == "" || st["expires_at"] == nil {
		t.Fatalf("状态应含 rejected 与 expires_at: %v", st)
	}
	// 过期未确认弹窗：ack 拒绝，状态 expired。
	instructMu.Lock()
	instructID, instructRejectedID = 12, 0
	instructCreatedAt = time.Now().Add(-dangerAckWindow - time.Minute)
	instructMu.Unlock()
	if _, ok := ackInstruct(12); ok {
		t.Fatal("过期弹窗不能确认")
	}
	fields := instructStatusFields()
	if fields["expired"] != true || fields["acked"] != false {
		t.Fatalf("过期状态不对: %v", fields)
	}
}
