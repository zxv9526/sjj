package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestValidateBackupPartitions(t *testing.T) {
	if err := validateBackupPartitions([]string{"boot", "init_boot", "vbmeta"}); err != nil {
		t.Errorf("必需清单应放行: %v", err)
	}
	if err := validateBackupPartitions([]string{"boot", "init_boot", "vbmeta", "vendor_boot"}); err != nil {
		t.Errorf("追加 vendor_boot 应放行: %v", err)
	}
	for _, bad := range [][]string{
		{"vbmeta"}, {"foo", "boot", "init_boot", "vbmeta"},
		{"boot", "boot", "init_boot", "vbmeta"}, {},
	} {
		if validateBackupPartitions(bad) == nil {
			t.Errorf("应拒绝清单 %v", bad)
		}
	}
}

func TestBackupBindingExpiryAndClear(t *testing.T) {
	backupBindMu.Lock()
	backupBind = &backupBinding{VerifiedAt: time.Now()}
	backupBindMu.Unlock()
	if !backupBindingValid() {
		t.Error("新校验应有效")
	}
	backupBindMu.Lock()
	backupBind.VerifiedAt = time.Now().Add(-3 * time.Hour)
	backupBindMu.Unlock()
	if backupBindingValid() {
		t.Error("过期校验应失效")
	}
	clearBackupBinding()
	if backupBindingValid() {
		t.Error("清除后应失效")
	}
}

func TestPauseCancelsRemoteContextPhone(t *testing.T) {
	ctx, cancel := remoteContext(context.Background())
	defer cancel()
	cancelRemoteOps()
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("暂停未取消远程操作 context")
	}
}

func TestValidateDownloadPhone(t *testing.T) {
	if validateDownloadURL("http://example.com/x.img") == nil {
		t.Error("http 应拒绝")
	}
	dir := t.TempDir()
	if validateDownloadDest(filepath.Join(dir, "..", "x.img"), dir, filepath.Join(dir, "a.exe")) == nil {
		t.Error("目录外路径应拒绝")
	}
}

func TestValidPairingTokenPhone(t *testing.T) {
	if validPairingToken("0123456789abcdef") {
		t.Error("弱令牌应拒绝")
	}
}

// ---- 第二轮：进程树 / 真锁 / 暂停闸门 / 备份绑定 / 工具调用 ----

func TestFilteredEnvStripsSecrets(t *testing.T) {
	t.Setenv("TS_AUTHKEY", "tskey-auth-secret")
	t.Setenv("HC2_CODE", "HC2:secret")
	t.Setenv("PHONE_ROOT_KEEP", "1")
	for _, kv := range filteredEnv() {
		if strings.HasPrefix(kv, "TS_AUTHKEY=") || strings.HasPrefix(kv, "HC2_CODE=") {
			t.Errorf("子进程环境泄露机密: %s", kv)
		}
	}
	found := false
	for _, kv := range filteredEnv() {
		if kv == "PHONE_ROOT_KEEP=1" {
			found = true
		}
	}
	if !found {
		t.Error("普通环境变量不应被剔除")
	}
}

func TestCappedWriterConcurrent(t *testing.T) {
	capw := &cappedWriter{limit: 1024}
	done := make(chan struct{}, 2)
	for i := 0; i < 2; i++ {
		go func() {
			for j := 0; j < 100; j++ {
				capw.Write(make([]byte, 64))
			}
			done <- struct{}{}
		}()
	}
	<-done
	<-done
	out, truncated := capw.bytes()
	if len(out) != 1024 || !truncated {
		t.Errorf("限长错误 len=%d truncated=%v", len(out), truncated)
	}
}

func TestSingleInstanceFileLock(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agent.lock")
	f1, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f1.Close()
	locked, err := tryLockFile(f1)
	if err != nil || !locked {
		t.Fatalf("首次拿锁应成功 locked=%v err=%v", locked, err)
	}
	f2, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f2.Close()
	locked, err = tryLockFile(f2)
	if err != nil || locked {
		t.Fatalf("第二实例应拿不到锁 locked=%v err=%v", locked, err)
	}
	unlockFile(f1)
	locked, err = tryLockFile(f2)
	if err != nil || !locked {
		t.Fatalf("释放后应能拿锁 locked=%v err=%v", locked, err)
	}
	unlockFile(f2)
}

func TestRemoteContextAfterPauseCancelled(t *testing.T) {
	atomic.StoreInt32(&remoteEnabled, 1)
	defer atomic.StoreInt32(&remoteEnabled, 1)
	if toggleRemote() {
		t.Fatal("应暂停")
	}
	ctx, cancel := remoteContext(context.Background())
	defer cancel()
	if ctx.Err() == nil {
		t.Fatal("暂停后创建的 remoteContext 必须是已取消状态（防竞态启动）")
	}
	if !toggleRemote() {
		t.Fatal("应恢复")
	}
	ctx2, cancel2 := remoteContext(context.Background())
	defer cancel2()
	if ctx2.Err() != nil {
		t.Fatal("恢复后 remoteContext 不应取消")
	}
}

func TestPausedReadOnlyEndpointsRejected(t *testing.T) {
	oldToken := token
	token = "0123456789abcdef0123456789abcdef"
	defer func() { token = oldToken }()
	atomic.StoreInt32(&remoteEnabled, 0)
	defer atomic.StoreInt32(&remoteEnabled, 1)
	handlers := map[string]http.HandlerFunc{
		"health":          handleHealth,
		"download/status": handleDownloadStatus,
		"instruct/status": handleInstructStatus,
		"stage":           handlePhoneStage,
	}
	for name, h := range handlers {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("X-Agent-Token", token)
		rec := httptest.NewRecorder()
		h(rec, req)
		body := rec.Body.String()
		if !strings.Contains(body, `"paused":true`) {
			t.Errorf("%s 暂停时应拒绝，body=%s", name, body)
		}
		if strings.Contains(body, "hostname") || strings.Contains(body, "acked") || strings.Contains(body, "stage") {
			t.Errorf("%s 暂停时泄露状态数据: %s", name, body)
		}
	}
	// 无令牌 health 必须 401
	rec := httptest.NewRecorder()
	handleHealth(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("无令牌 health 应 401，得 %d", rec.Code)
	}
}

func TestDangerAckInvalidatedOnPause(t *testing.T) {
	instructMu.Lock()
	instructID, instructDanger, instructAcked, instructConsumed = 7, true, true, false
	instructCreatedAt, instructAckedAt = time.Now(), time.Now()
	instructMu.Unlock()
	defer func() {
		instructMu.Lock()
		instructID, instructDanger, instructAcked, instructConsumed = 0, false, false, false
		instructMu.Unlock()
	}()
	invalidateDangerAckOnPause()
	if consumeDangerConfirmation(7) {
		t.Fatal("暂停后旧 danger 确认不应可消费")
	}
}

func TestInitRemoteStateCorruptFailsClosed(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "remote-paused"), []byte("garbage"), 0o600)
	atomic.StoreInt32(&remoteEnabled, 1)
	defer atomic.StoreInt32(&remoteEnabled, 1)
	initRemoteState(dir)
	if remoteIsEnabled() {
		t.Fatal("暂停状态文件损坏时应 fail closed（暂停）")
	}
}

func writeTestImage(t *testing.T, path, magic string, size int) {
	t.Helper()
	data := make([]byte, size)
	copy(data, magic)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestBackupVerifyBindsDetectedAndHashRecheck(t *testing.T) {
	oldToken := token
	token = "0123456789abcdef0123456789abcdef"
	defer func() { token = oldToken }()
	atomic.StoreInt32(&remoteEnabled, 1)
	dir := t.TempDir()
	// 备份目录必须精确匹配 <device>_<serial>，镜像放进对应子目录
	backupDir := filepath.Join(dir, "panther_SERIAL123")
	if err := os.MkdirAll(backupDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestImage(t, filepath.Join(backupDir, "boot.img"), "ANDROID!", (1<<20)+1)
	writeTestImage(t, filepath.Join(backupDir, "init_boot.img"), "ANDROID!", (1<<20)+2)
	writeTestImage(t, filepath.Join(backupDir, "vbmeta.img"), "AVB0", 8192)
	backupBindMu.Lock()
	lastDetect = detectSnapshot{Serial: "SERIAL123", Device: "panther",
		Fingerprint: testFingerprint, Model: "Pixel 7", Version: "1234567",
		Slot: "a", SlotKnown: true, ABUpdate: true,
		Battery: 90, BatteryKnown: true, At: time.Now()}
	backupBindMu.Unlock()
	oldList := listDevicesFn
	listDevicesFn = func(ctx context.Context) deviceLists {
		return deviceLists{ADBFound: true, FastbootFound: true,
			ADB:      []map[string]string{{"serial": "SERIAL123", "state": "device"}},
			Fastboot: []map[string]string{}}
	}
	defer func() {
		listDevicesFn = oldList
		backupBindMu.Lock()
		lastDetect = detectSnapshot{}
		backupBindMu.Unlock()
		clearBackupBinding()
	}()

	// 序列号与 detect 不一致：拒绝且不绑定
	req := httptest.NewRequest(http.MethodPost, "/phone/backup/verify?dir="+dir+"&serial=OTHER999", nil)
	req.Header.Set("X-Agent-Token", token)
	rec := httptest.NewRecorder()
	handleBackupVerify(rec, req)
	if strings.Contains(rec.Body.String(), `"ok":true`) || backupBindingValid() {
		t.Fatalf("串机备份不应放行: %s", rec.Body.String())
	}

	// 不写 serial：绑定到 detect 到的手机
	req = httptest.NewRequest(http.MethodPost, "/phone/backup/verify?dir="+dir+"&create_manifest=true", nil)
	req.Header.Set("X-Agent-Token", token)
	rec = httptest.NewRecorder()
	handleBackupVerify(rec, req)
	if !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("合法备份应放行: %s", rec.Body.String())
	}
	backupBindMu.Lock()
	boundSerial := ""
	if backupBind != nil {
		boundSerial = backupBind.Serial
	}
	backupBindMu.Unlock()
	if boundSerial != "SERIAL123" {
		t.Fatalf("绑定序列号应为检测到的手机，得 %q", boundSerial)
	}
	if !recheckBackupBindingHashes(context.Background()) {
		t.Fatal("文件未变时哈希复检应通过")
	}
	// 校验后替换文件：flash 前复检必须作废
	writeTestImage(t, filepath.Join(backupDir, "boot.img"), "ANDROID!", (1<<20)+99)
	if recheckBackupBindingHashes(context.Background()) {
		t.Fatal("文件被替换后哈希复检应失败")
	}
	if backupBindingValid() {
		t.Fatal("复检失败后绑定应作废")
	}
}

func TestParseDeviceListAndGetvar(t *testing.T) {
	list := parseDeviceList("List of devices attached\nSERIAL123\tdevice product:panther\n* daemon started\n-bad\tdevice\nunauth1\tunauthorized\n")
	if len(list) != 2 || list[0]["serial"] != "SERIAL123" || list[1]["state"] != "unauthorized" {
		t.Fatalf("设备列表解析错误: %v", list)
	}
	if got := parseGetvar("(bootloader) unlocked: yes\nFinished. Total time: 0.1s", "unlocked"); got != "yes" {
		t.Errorf("getvar 解析错误: %q", got)
	}
	if got := parseGetvar("FAILED (remote: 'unknown command')", "unlocked"); got != "" {
		t.Errorf("getvar 失败应为空: %q", got)
	}
}

func TestHintFromLists(t *testing.T) {
	one := []map[string]string{{"serial": "A", "state": "device"}}
	fb := []map[string]string{{"serial": "A", "state": "fastboot"}}
	if hint := hintFromLists(fb, one); !strings.Contains(hint, "多台") {
		t.Errorf("fastboot+adb 同时有设备应报多台: %s", hint)
	}
	if hint := hintFromLists(nil, one); !strings.Contains(hint, "已检测到") {
		t.Errorf("单台 adb 应报已检测: %s", hint)
	}
	unauth := []map[string]string{{"serial": "A", "state": "unauthorized"}}
	if hint := hintFromLists(nil, unauth); !strings.Contains(hint, "允许 USB 调试") {
		t.Errorf("unauthorized 提示错误: %s", hint)
	}
}

func TestDownloadHardeningRound2(t *testing.T) {
	for _, bad := range []string{
		"https://user:pass@example.com/x.img",
		"https://host.tailnet.ts.net/x.img",
		"https://printer.local/x.img",
		"https://100.100.100.100/x.img",
	} {
		if validateDownloadURL(bad) == nil {
			t.Errorf("应拒绝下载 URL %s", bad)
		}
	}
	dir := t.TempDir()
	exe := filepath.Join(dir, "phone-root-agent.exe")
	for _, dest := range []string{
		filepath.Join(dir, "tools", "adb.exe"),
		filepath.Join(dir, "platform-tools", "fastboot.exe"),
		filepath.Join(dir, "remote-paused"),
		filepath.Join(dir, "activation.txt"),
	} {
		if validateDownloadDest(dest, dir, exe) == nil {
			t.Errorf("应拒绝下载目标 %s", dest)
		}
	}
	if got := sanitizeURLsInText("Get https://example.com/x.img?sig=secret123 failed"); strings.Contains(got, "secret123") {
		t.Errorf("错误信息泄露签名 query: %s", got)
	}
}
