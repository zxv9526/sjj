package main

import (
	"context"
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

// 防变砖第1项：备份防串包。目录必须精确匹配 <device>_<serial>、
// 校验前必须先 detect、校验失败清除旧绑定。

const testFingerprint = "google/panther/panther:14/AP1A.240305.019/1234567:user/release-keys"

func setupBackupGuard(t *testing.T, detectSerial, detectDevice string) {
	t.Helper()
	oldToken := token
	token = "0123456789abcdef0123456789abcdef"
	atomic.StoreInt32(&remoteEnabled, 1)
	backupBindMu.Lock()
	oldDetect := lastDetect
	lastDetect = detectSnapshot{Serial: detectSerial, Device: detectDevice,
		Fingerprint: testFingerprint, Model: "Pixel 7", Version: "1234567",
		Slot: "a", SlotKnown: true, ABUpdate: true,
		Battery: 90, BatteryKnown: true, UnlockState: "unlocked",
		DevicePartitions: []string{"boot", "dtbo", "init_boot", "super",
			"userdata", "vbmeta", "vendor", "vendor_boot"},
		PartitionsKnown: true, At: time.Now()}
	backupBindMu.Unlock()
	oldList := listDevicesFn
	listDevicesFn = func(ctx context.Context) deviceLists {
		return deviceLists{ADBFound: true, FastbootFound: true,
			ADB:      []map[string]string{{"serial": "SERIAL123", "state": "device"}},
			Fastboot: []map[string]string{}}
	}
	t.Cleanup(func() {
		token = oldToken
		atomic.StoreInt32(&remoteEnabled, 1)
		listDevicesFn = oldList
		backupBindMu.Lock()
		lastDetect = oldDetect
		backupBindMu.Unlock()
		clearBackupBinding()
		clearStoredFlashPlan()
	})
}

// seedOldBinding 塞一个看似有效的旧绑定，校验失败后必须被清掉。
func seedOldBinding(t *testing.T) {
	t.Helper()
	backupBindMu.Lock()
	backupBind = &backupBinding{Device: "panther", Serial: "SERIAL123",
		Dir: "old", VerifiedAt: time.Now()}
	backupBindMu.Unlock()
	flashMu.Lock()
	flashSt.BackupVerified = true
	flashMu.Unlock()
	if !backupBindingValid() {
		t.Fatal("旧绑定种子应有效")
	}
}

func assertBindingCleared(t *testing.T) {
	t.Helper()
	backupBindMu.Lock()
	bind := backupBind
	backupBindMu.Unlock()
	if bind != nil {
		t.Fatalf("校验失败后旧绑定应清除，仍有 %+v", bind)
	}
	if getFlashStage().BackupVerified {
		t.Fatal("校验失败后 BackupVerified 应为 false")
	}
}

// makeValidBackup 在 root/name 下放一套魔数/尺寸合法的必需镜像。
func makeValidBackup(t *testing.T, root, name string) string {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestImage(t, filepath.Join(dir, "boot.img"), "ANDROID!", (1<<20)+1)
	writeTestImage(t, filepath.Join(dir, "init_boot.img"), "ANDROID!", (1<<20)+2)
	writeTestImage(t, filepath.Join(dir, "vbmeta.img"), "AVB0", 8192)
	return dir
}

func callBackupVerify(t *testing.T, params url.Values) string {
	t.Helper()
	if params.Get("create_manifest") == "" {
		params.Set("create_manifest", "true")
	}
	req := httptest.NewRequest(http.MethodPost, "/phone/backup/verify?"+params.Encode(), nil)
	req.Header.Set("X-Agent-Token", token)
	rec := httptest.NewRecorder()
	handleBackupVerify(rec, req)
	return rec.Body.String()
}

func TestBackupVerifyRejectsCrossDeviceDirs(t *testing.T) {
	setupBackupGuard(t, "SERIAL123", "panther")
	root := t.TempDir()
	// 全是串包/近似名：别的手机、同机型别的序列号、序列号多一位、
	// 前缀多字符、机型不对但序列号对——子串匹配会误放行，精确匹配须全拒。
	for _, name := range []string{
		"husky_OTHER999", "panther_OTHER999", "panther_SERIAL1234",
		"xpanther_SERIAL123", "husky_SERIAL123", "panther_SERIAL12",
	} {
		makeValidBackup(t, root, name)
	}
	seedOldBinding(t)
	body := callBackupVerify(t, url.Values{"dir": {root}})
	if strings.Contains(body, `"ok":true`) {
		t.Fatalf("串包目录不应放行: %s", body)
	}
	assertBindingCleared(t)
}

func TestBackupVerifyNoSingleDirFallback(t *testing.T) {
	setupBackupGuard(t, "SERIAL123", "panther")
	cases := map[string]func(t *testing.T, root string){
		"只有一个任意名子目录": func(t *testing.T, root string) {
			makeValidBackup(t, root, "backup1")
		},
		"只有一个机型名子目录": func(t *testing.T, root string) {
			makeValidBackup(t, root, "panther")
		},
		"只有一个序列号子目录": func(t *testing.T, root string) {
			makeValidBackup(t, root, "SERIAL123")
		},
		"镜像直接堆在根目录": func(t *testing.T, root string) {
			writeTestImage(t, filepath.Join(root, "boot.img"), "ANDROID!", (1<<20)+1)
			writeTestImage(t, filepath.Join(root, "init_boot.img"), "ANDROID!", (1<<20)+2)
			writeTestImage(t, filepath.Join(root, "vbmeta.img"), "AVB0", 8192)
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			setup(t, root)
			seedOldBinding(t)
			body := callBackupVerify(t, url.Values{"dir": {root}})
			if strings.Contains(body, `"ok":true`) {
				t.Fatalf("单目录兜底不应再放行: %s", body)
			}
			assertBindingCleared(t)
		})
	}
}

func TestBackupVerifyFailureClearsBinding(t *testing.T) {
	setupBackupGuard(t, "SERIAL123", "panther")
	root := t.TempDir()
	dir := makeValidBackup(t, root, "panther_SERIAL123")
	// 目录对但 vbmeta 魔数坏：校验失败须清旧绑定
	writeTestImage(t, filepath.Join(dir, "vbmeta.img"), "XXXX", 8192)
	seedOldBinding(t)
	body := callBackupVerify(t, url.Values{"dir": {root}})
	if strings.Contains(body, `"ok":true`) {
		t.Fatalf("坏镜像不应放行: %s", body)
	}
	assertBindingCleared(t)

	// 传参序列号与 detect 不一致：同样清旧绑定
	writeTestImage(t, filepath.Join(dir, "vbmeta.img"), "AVB0", 8192)
	seedOldBinding(t)
	body = callBackupVerify(t, url.Values{"dir": {root}, "serial": {"OTHER999"}})
	if strings.Contains(body, `"ok":true`) {
		t.Fatalf("序列号不一致不应放行: %s", body)
	}
	assertBindingCleared(t)
}

func TestBackupVerifyRequiresDetect(t *testing.T) {
	root := t.TempDir()
	makeValidBackup(t, root, "panther_SERIAL123")
	// 无 detect / detect 不完整时，即使传参齐全、目录精确也拒绝
	for _, tc := range []struct{ serial, device string }{
		{"", ""}, {"SERIAL123", ""}, {"", "panther"},
	} {
		setupBackupGuard(t, tc.serial, tc.device)
		seedOldBinding(t)
		body := callBackupVerify(t, url.Values{
			"dir": {root}, "device": {"panther"}, "serial": {"SERIAL123"},
		})
		if strings.Contains(body, `"ok":true`) || !strings.Contains(body, "detect") {
			t.Fatalf("detect=(%q,%q) 应拒绝并提示先 detect: %s", tc.serial, tc.device, body)
		}
		assertBindingCleared(t)
	}
}

func TestBackupVerifyExactDirAccepted(t *testing.T) {
	setupBackupGuard(t, "SERIAL123", "panther")
	root := t.TempDir()
	dir := makeValidBackup(t, root, "panther_SERIAL123")

	// dir 指向备份根目录：在子目录里精确命中
	body := callBackupVerify(t, url.Values{"dir": {root}})
	if !strings.Contains(body, `"ok":true`) {
		t.Fatalf("精确目录应放行: %s", body)
	}
	backupBindMu.Lock()
	bind := backupBind
	backupBindMu.Unlock()
	if bind == nil || bind.Serial != "SERIAL123" || bind.Device != "panther" || bind.Dir != dir {
		t.Fatalf("绑定应落到 detect 的手机与精确目录，得 %+v", bind)
	}

	// dir 直接指向精确目录本身
	body = callBackupVerify(t, url.Values{"dir": {dir}})
	if !strings.Contains(body, `"ok":true`) {
		t.Fatalf("dir 直指精确目录应放行: %s", body)
	}

	// 仅大小写不同（手工建目录/Windows 文件系统）仍算精确
	root2 := t.TempDir()
	makeValidBackup(t, root2, "Panther_serial123")
	body = callBackupVerify(t, url.Values{"dir": {root2}})
	if !strings.Contains(body, `"ok":true`) {
		t.Fatalf("大小写不同的精确目录应放行: %s", body)
	}
}
