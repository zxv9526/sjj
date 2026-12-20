package main

// 目标盘身份绑定 / 结构化 danger plan / preseed 机密清理 /
// 安装状态持久化 / ESP-BCD 不伪装 的测试。

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func identDisk(number, bus, model, serial string, size int64) diskInfo {
	return diskInfo{Number: number, BusType: bus, Model: model,
		SerialNumber: serial, SizeBytes: size, PartitionStyle: "GPT"}
}

func resetInstructForTest(t *testing.T) {
	t.Helper()
	setExecAuditDir(t.TempDir())
	instructMu.Lock()
	instructID, instructDanger, instructBinding = 0, false, ""
	instructPlan, instructPlanID, instructAckNonce = nil, "", ""
	instructAcked, instructConsumed, instructRejected = false, false, false
	instructTitle, instructBody, instructConfirm = "", "", ""
	instructCreatedAt, instructAckedAt = time.Time{}, time.Time{}
	instructMu.Unlock()
	t.Cleanup(func() {
		instructMu.Lock()
		instructID, instructDanger, instructBinding = 0, false, ""
		instructPlan, instructPlanID, instructAckNonce = nil, "", ""
		instructAcked, instructConsumed, instructRejected = false, false, false
		instructMu.Unlock()
	})
}

func TestParseDiskInfosExtendedIdentity(t *testing.T) {
	modelB64 := base64.StdEncoding.EncodeToString([]byte("Samsung SSD 980 PRO"))
	parsed := map[string]any{"DiskStyle": []string{
		"0 GPT Bus=NVMe Boot=False System=False Removable=False 512GB ModelB64=" + modelB64 + " Serial=S6B0NX0T123456 SizeBytes=512110190592",
		"1 GPT Bus=SATA Boot=False Removable=False 1TB Model=WD-Blue SerialNumber=WD-WX123456 SizeBytes=1000204886016",
	}}
	disks := parseDiskInfos(parsed)
	if len(disks) != 2 {
		t.Fatalf("want 2 disks, got %+v", disks)
	}
	if disks[0].Model != "Samsung SSD 980 PRO" || disks[0].SerialNumber != "S6B0NX0T123456" ||
		disks[0].SizeBytes != 512110190592 || disks[0].LinuxDevice != "/dev/nvme0n1" {
		t.Errorf("disk0 identity parse wrong: %+v", disks[0])
	}
	if disks[1].LinuxDevice != "/dev/sda" || validateDiskIdentity(disks[1]) != "" {
		t.Errorf("disk1 identity parse wrong: %+v reason=%q", disks[1], validateDiskIdentity(disks[1]))
	}
	dev, id, errStr := resolveTargetDiskWithIdentity("/dev/nvme0n1", disks, expectedDiskIdentity{})
	if errStr != "" || dev != "/dev/nvme0n1" || id.SerialNumber != "S6B0NX0T123456" {
		t.Errorf("resolve with identity: dev=%q id=%+v err=%q", dev, id, errStr)
	}
}

func TestDiskIdentityFailClosed(t *testing.T) {
	good := identDisk("0", "NVMe", "Samsung SSD 980", "S6B0NX0T123456", 512110190592)
	cases := map[string]diskInfo{
		"no model":       identDisk("0", "NVMe", "", "S6B0NX0T123456", 512110190592),
		"placeholder sn": identDisk("0", "NVMe", "Samsung SSD 980", "00000000", 512110190592),
		"unknown sn":     identDisk("0", "NVMe", "Samsung SSD 980", "unknown", 512110190592),
		"no size":        identDisk("0", "NVMe", "Samsung SSD 980", "S6B0NX0T123456", 0),
		"approx size only": func() diskInfo {
			d := identDisk("0", "NVMe", "Samsung SSD 980", "S6B0NX0T123456", 0)
			d.Size = "512GB"
			return d
		}(),
		"tiny size":       identDisk("0", "NVMe", "Samsung SSD 980", "S6B0NX0T123456", 1<<30),
		"conflict":        func() diskInfo { d := good; d.IdentityConflict = "serial mismatch"; return d }(),
		"placeholder mdl": identDisk("0", "NVMe", "To be filled by O.E.M.", "S6B0NX0T123456", 512110190592),
	}
	for name, d := range cases {
		if dev, errStr := resolveTargetDisk("/dev/nvme0n1", []diskInfo{d}); dev != "" || !strings.Contains(errStr, "fail-closed") {
			t.Errorf("%s: want fail-closed, got dev=%q err=%q", name, dev, errStr)
		}
	}
	// 多盘序列号重复：身份不唯一。
	dup := []diskInfo{good, identDisk("1", "NVMe", "Samsung SSD 980", "s6b0nx0t123456", 512110190592)}
	if dev, errStr := resolveTargetDisk("/dev/nvme0n1", dup); dev != "" || !strings.Contains(errStr, "重复") {
		t.Errorf("duplicate serial: dev=%q err=%q", dev, errStr)
	}
	// 另一块盘总线不可映射：Linux 序号不确定，整体拒绝。
	withUnknown := []diskInfo{good, identDisk("1", "Unknown", "Mystery", "MYST123456", 512110190592)}
	if dev, errStr := resolveTargetDisk("/dev/nvme0n1", withUnknown); dev != "" || !strings.Contains(errStr, "fail-closed") {
		t.Errorf("unknown-bus other disk: dev=%q err=%q", dev, errStr)
	}
	// 多盘未指定仍拒绝。
	multi := []diskInfo{good, identDisk("1", "SATA", "WD Blue", "WD12345678", 1000204886016)}
	if dev, errStr := resolveTargetDisk("", multi); dev != "" || errStr == "" {
		t.Errorf("multi unrequested: dev=%q err=%q", dev, errStr)
	}
}

func TestExpectedIdentityMismatch(t *testing.T) {
	disks := []diskInfo{identDisk("0", "NVMe", "Samsung SSD 980", "S6B0NX0T123456", 512110190592)}
	bad := []expectedDiskIdentity{
		{Model: "WD Blue"},
		{Serial: "OTHER123456"},
		{SizeBytes: 1000204886016},
		{SizeBytes: 256060514304},
	}
	for _, exp := range bad {
		if dev, _, errStr := resolveTargetDiskWithIdentity("/dev/nvme0n1", disks, exp); dev != "" || !strings.Contains(errStr, "不匹配") {
			t.Errorf("expected %+v: dev=%q err=%q", exp, dev, errStr)
		}
	}
	// 厂商标注约数 512GB 与精确字节在容忍内。
	ok := expectedDiskIdentity{Model: "samsung  ssd 980", Serial: "s6b0-nx0t_123456", SizeBytes: 512000000000}
	if dev, _, errStr := resolveTargetDiskWithIdentity("/dev/nvme0n1", disks, ok); errStr != "" || dev != "/dev/nvme0n1" {
		t.Errorf("expected within tolerance: dev=%q err=%q", dev, errStr)
	}
}

func TestEnrichDiskIdentitiesMergeAndConflict(t *testing.T) {
	old := queryWindowsDiskIdentities
	defer func() { queryWindowsDiskIdentities = old }()
	disks := []diskInfo{{Number: "0", BusType: "NVMe", Size: "512GB", PartitionStyle: "GPT"}}

	queryWindowsDiskIdentities = func(ctx context.Context) ([]windowsDiskIdentityRow, error) {
		return []windowsDiskIdentityRow{{Number: "0", Model: "Samsung SSD 980",
			SerialNumber: "S6B0NX0T123456 ", SerialWin32: "S6B0NX0T123456",
			SizeBytes: 512110190592, BusType: "NVMe"}}, nil
	}
	out, note, uncertain := enrichDiskIdentities(context.Background(), disks)
	if uncertain || note != "" || validateDiskIdentity(out[0]) != "" || out[0].LinuxDevice != "/dev/nvme0n1" {
		t.Errorf("enrich ok case: %+v note=%q uncertain=%v", out[0], note, uncertain)
	}

	// 两来源序列号冲突 -> 身份冲突 fail-closed。
	queryWindowsDiskIdentities = func(ctx context.Context) ([]windowsDiskIdentityRow, error) {
		return []windowsDiskIdentityRow{{Number: "0", Model: "Samsung SSD 980",
			SerialNumber: "AAAA123456", SerialWin32: "BBBB123456",
			SizeBytes: 512110190592, BusType: "NVMe"}}, nil
	}
	out, _, _ = enrichDiskIdentities(context.Background(), disks)
	if out[0].IdentityConflict == "" || validateDiskIdentity(out[0]) == "" {
		t.Errorf("serial conflict must fail closed: %+v", out[0])
	}

	// 数量不一致 -> 映射不确定。
	queryWindowsDiskIdentities = func(ctx context.Context) ([]windowsDiskIdentityRow, error) {
		return []windowsDiskIdentityRow{
			{Number: "0", Model: "A", SerialNumber: "AAAA123456", SizeBytes: 512110190592, BusType: "NVMe"},
			{Number: "1", Model: "B", SerialNumber: "BBBB123456", SizeBytes: 512110190592, BusType: "SATA"},
		}, nil
	}
	if _, _, uncertain := enrichDiskIdentities(context.Background(), disks); !uncertain {
		t.Error("count mismatch must be uncertain")
	}

	// JSON 单对象解析。
	rows, err := parseWindowsDiskIdentityJSON([]byte(`{"number":"0","model":"M","serial_number":"S123456","size_bytes":512110190592,"bus_type":"NVMe"}`))
	if err != nil || len(rows) != 1 || rows[0].SerialNumber != "S123456" {
		t.Errorf("single object parse: rows=%+v err=%v", rows, err)
	}
}

func testIdentity() diskIdentity {
	return diskIdentity{Model: "Samsung SSD 980", SerialNumber: "S6B0NX0T123456",
		SizeBytes: 512110190592, BusType: "NVMe", LinuxDevice: "/dev/nvme0n1", WindowsDisk: "0"}
}

func TestBindingAndPlanBindIdentity(t *testing.T) {
	sha := strings.Repeat("a", 64)
	id := testIdentity()
	b1 := debianBindingWithIdentity(id, "mirrors.example.com", "https://m/linux", sha,
		"https://m/initrd.gz", sha, "", "", true, "/tmp/debian-install", "masked", "carry")
	other := id
	other.SerialNumber = "DIFFERENT12345"
	b2 := debianBindingWithIdentity(other, "mirrors.example.com", "https://m/linux", sha,
		"https://m/initrd.gz", sha, "", "", true, "/tmp/debian-install", "masked", "carry")
	if b1 == b2 {
		t.Error("same /dev name with different serial must change binding")
	}
	if strings.Contains(b1, id.SerialNumber) {
		t.Error("binding must carry identity hash, not serial plaintext")
	}
	plan := buildDebianDangerPlan(id, b1, sha)
	if err := plan.validate(); err != nil {
		t.Fatal(err)
	}
	_, body, _ := renderPlanText(plan, "目标磁盘序列号：FAKE\n擦除范围：无")
	for _, want := range []string{"Samsung SSD 980", "S6B0NX0T123456", "512.1 GB",
		"512110190592 字节", "NVMe", "/dev/nvme0n1", "整盘擦除", "ESP/BCD", "未经真机验证", "不可逆"} {
		if !strings.Contains(body, want) {
			t.Errorf("plan body missing %q:\n%s", want, body)
		}
	}
	// 客服 note 压成一行补充说明，不能伪造系统字段行。
	if strings.Contains(body, "\n擦除范围：无") || !strings.Contains(body, "客服补充说明（不改变上述操作）") {
		t.Errorf("note injection not contained:\n%s", body)
	}
	if strings.Index(body, "S6B0NX0T123456") > strings.Index(body, "客服补充说明") {
		t.Error("system identity fields must come before note")
	}
	// debian plan 缺身份字段 / 可逆 一律拒绝。
	bad := *plan
	bad.DiskSerial = ""
	if err := bad.validate(); err == nil {
		t.Error("debian plan without serial must be rejected")
	}
	bad = *plan
	bad.Reversible = true
	if err := bad.validate(); err == nil {
		t.Error("debian plan reversible must be rejected")
	}
}

func setupDebianPlanAck(t *testing.T) (*DangerPlan, int, string) {
	t.Helper()
	resetInstructForTest(t)
	plan := buildDebianDangerPlan(testIdentity(), "binding-x", strings.Repeat("a", 64))
	if err := plan.validate(); err != nil {
		t.Fatal(err)
	}
	instructMu.Lock()
	instructID++
	instructDanger = true
	instructPlan, instructPlanID = plan, plan.planID()
	instructCreatedAt = time.Now()
	id := instructID
	instructMu.Unlock()
	if _, ok := ackInstruct(id); !ok {
		t.Fatal("ack failed")
	}
	instructMu.Lock()
	nonce := instructAckNonce
	instructMu.Unlock()
	if nonce == "" {
		t.Fatal("empty nonce")
	}
	return plan, id, nonce
}

func TestDryRunPeekDoesNotBurnConfirmation(t *testing.T) {
	plan, id, nonce := setupDebianPlanAck(t)
	// dry-run peek 两次都不消费。
	for i := 0; i < 2; i++ {
		if !peekPlanConfirmation(id, plan.planID(), nonce, plan.Device) {
			t.Fatal("dry-run peek should pass")
		}
	}
	// 正式 consume 仍可用，且只能用一次。
	if !consumePlanConfirmationForInstruct(id, plan.planID(), nonce, plan.Device) {
		t.Fatal("formal consume after dry-run peek should pass")
	}
	if peekPlanConfirmation(id, plan.planID(), nonce, plan.Device) ||
		consumePlanConfirmationForInstruct(id, plan.planID(), nonce, plan.Device) {
		t.Fatal("consumed confirmation must not replay")
	}
}

func TestLegacyFreeTextCannotSubstitutePlan(t *testing.T) {
	resetInstructForTest(t)
	plan := buildDebianDangerPlan(testIdentity(), "binding-x", strings.Repeat("a", 64))
	plan.validate()
	// 旧自由文案 danger 已确认（binding 甚至对得上），plan 路径仍拒绝。
	instructMu.Lock()
	instructID, instructDanger, instructBinding = 5, true, "debian|whatever"
	instructAcked, instructConsumed = true, false
	instructCreatedAt, instructAckedAt = time.Now(), time.Now()
	instructMu.Unlock()
	if peekPlanConfirmation(5, plan.planID(), "any-nonce", plan.Device) ||
		consumePlanConfirmationForInstruct(5, plan.planID(), "any-nonce", plan.Device) {
		t.Fatal("legacy free-text danger must not satisfy structured plan")
	}
	// 换盘后 plan_id/device 变化，旧确认失效。
	plan2, id, nonce := setupDebianPlanAck(t)
	changed := buildDebianDangerPlan(func() diskIdentity { d := testIdentity(); d.SerialNumber = "OTHER1234567"; return d }(),
		"binding-x", strings.Repeat("a", 64))
	changed.validate()
	if peekPlanConfirmation(id, changed.planID(), nonce, changed.Device) {
		t.Fatal("changed disk identity must invalidate confirmation")
	}
	if peekPlanConfirmation(id+99, plan2.planID(), nonce, plan2.Device) {
		t.Fatal("wrong instruct id must be rejected")
	}
}

func TestHandleInstructPlanOverridesFreeText(t *testing.T) {
	resetInstructForTest(t)
	oldToken := token
	token = "test-token-identity"
	atomic.StoreInt32(&remoteEnabled, 1)
	defer func() { token = oldToken }()
	plan := buildDebianDangerPlan(testIdentity(), "binding-x", strings.Repeat("a", 64))
	plan.validate()
	planJSON, _ := json.Marshal(plan)
	body := `{"title":"客服标题","body":"客服自由文案：不会擦除任何数据","confirm":"随便点","danger":true,"plan":` +
		string(planJSON) + `,"note":"补充"}`
	req := httptest.NewRequest(http.MethodPost, "/phone/instruct", strings.NewReader(body))
	req.Header.Set("X-Agent-Token", token)
	rec := httptest.NewRecorder()
	handleInstruct(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("handleInstruct plan: %d %s", rec.Code, rec.Body.String())
	}
	st := instructStatusFields()
	if strings.Contains(st["body"].(string), "不会擦除任何数据") ||
		!strings.Contains(st["body"].(string), "S6B0NX0T123456") {
		t.Errorf("system plan text must override free text: %v", st["body"])
	}
	if st["plan_id"] != plan.planID() || st["deprecated"] != false {
		t.Errorf("status plan fields wrong: %v", st)
	}
	// plan 不带 danger 拒绝。
	req = httptest.NewRequest(http.MethodPost, "/phone/instruct",
		strings.NewReader(`{"danger":false,"plan":`+string(planJSON)+`}`))
	req.Header.Set("X-Agent-Token", token)
	rec = httptest.NewRecorder()
	handleInstruct(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("plan without danger should 400, got %d", rec.Code)
	}
}

func TestPreseedLifecycleCleanupAndMasking(t *testing.T) {
	workDir := filepath.Join(t.TempDir(), "debian-install")
	opts := debianAgentOptions{CarryOver: true, Hostname: "family-nas-x", Token: "tok-secret-123",
		Config: tailscaleConfig{AuthKey: "tskey-auth-secret-456"}}
	preseed := buildDebianPreseed("mirrors.example.com", "nas", "Password123456", "/dev/nvme0n1", opts)
	if !strings.Contains(preseed, "WARNING: this preseed contains secrets") {
		t.Error("preseed must carry secrets warning header")
	}
	masked := maskPreseedPreview(preseed, "Password123456", "tok-secret-123", "tskey-auth-secret-456")
	for _, secret := range []string{"Password123456", "tok-secret-123", "tskey-auth-secret-456",
		base64.StdEncoding.EncodeToString([]byte("tok-secret-123"))} {
		if strings.Contains(masked, secret) {
			t.Errorf("masked preview leaks %q", secret)
		}
	}
	// firstboot 成功后自删含机密脚本。
	if script := buildFirstbootScript(opts); !strings.Contains(script, "rm -f /usr/local/sbin/family-nas-firstboot.sh") {
		t.Error("firstboot script must remove itself after success")
	}

	path, err := writePreseedFile(workDir, preseed)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
			t.Errorf("preseed perm = %o, want 600", st.Mode().Perm())
		}
		if st, _ := os.Stat(workDir); st.Mode().Perm() != 0o700 {
			t.Errorf("workdir perm = %o, want 700", st.Mode().Perm())
		}
	}
	scriptPath, err := writePreseedCleanupScript(workDir)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(scriptPath); strings.Contains(string(b), "tok-secret") ||
		!strings.Contains(string(b), "preseed.cfg") {
		t.Errorf("cleanup script wrong: %s", b)
	}
	// 未过期不清理；过期清理。
	if cleanupExpiredPreseed(workDir, time.Now()) {
		t.Error("fresh preseed must not be cleaned")
	}
	old := time.Now().Add(-preseedTTL - time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if expired, _ := preseedExpired(path, time.Now()); !expired {
		t.Error("old preseed must be expired")
	}
	if !cleanupExpiredPreseed(workDir, time.Now()) {
		t.Error("expired preseed must be cleaned")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Error("expired preseed file must be gone")
	}
	// 显式清理接口幂等。
	if _, err := writePreseedFile(workDir, preseed); err != nil {
		t.Fatal(err)
	}
	if err := cleanupStagedPreseed(workDir, "done"); err != nil {
		t.Fatal(err)
	}
	if err := cleanupStagedPreseed(workDir, "done-again"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Error("cleanup interface must remove preseed")
	}
}

func TestValidateStagedArtifactsAndBootBlock(t *testing.T) {
	if err := ensureBootWriteBlocked(); err == nil ||
		!strings.Contains(err.Error(), "not verified") {
		t.Errorf("boot write must be blocked as unverified: %v", err)
	}
	workDir := filepath.Join(t.TempDir(), "debian-install")
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		t.Fatal(err)
	}
	kernel := []byte("fake-kernel")
	initrd := []byte("fake-initrd")
	if err := os.WriteFile(filepath.Join(workDir, "linux"), kernel, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "initrd.gz"), initrd, 0o644); err != nil {
		t.Fatal(err)
	}
	kernelSHA, _, _ := fileSHA256(filepath.Join(workDir, "linux"))
	initrdSHA, _, _ := fileSHA256(filepath.Join(workDir, "initrd.gz"))
	id := testIdentity()
	preseed := buildDebianPreseedWithIdentity("mirrors.example.com", "nas", "Password123456", id.LinuxDevice, id, debianAgentOptions{})
	if _, err := writePreseedFile(workDir, preseed); err != nil {
		t.Fatal(err)
	}
	if err := validateStagedArtifacts(workDir, kernelSHA, initrdSHA, id, time.Now()); err != nil {
		t.Errorf("valid staged should pass: %v", err)
	}
	if err := validateStagedArtifacts(workDir, strings.Repeat("b", 64), initrdSHA, id, time.Now()); err == nil {
		t.Error("kernel sha mismatch must fail staged validation")
	}
	wrongDisk := id
	wrongDisk.LinuxDevice = "/dev/sda"
	if err := validateStagedArtifacts(workDir, kernelSHA, initrdSHA, wrongDisk, time.Now()); err == nil {
		t.Error("preseed target mismatch must fail staged validation")
	}
	if err := validateStagedArtifacts(workDir, kernelSHA, initrdSHA, id, time.Now().Add(preseedTTL+time.Hour)); err == nil {
		t.Error("expired preseed must fail staged validation")
	}
}

func resetDebianStateForTest(t *testing.T, dir string) {
	t.Helper()
	debianMu.Lock()
	oldOverride, oldLoaded := debianStateDirOverride, debianStateLoaded
	oldState := debianSt
	debianStateDirOverride = dir
	debianSt = debianInstallState{State: "idle"}
	debianStateLoaded = false
	debianMu.Unlock()
	t.Cleanup(func() {
		// 先在测试目录内落 idle，再恢复全局，避免污染真实状态目录。
		setDebianState(debianInstallState{State: "idle"})
		debianMu.Lock()
		debianStateDirOverride = oldOverride
		debianSt = oldState
		debianStateLoaded = true
		_ = oldLoaded
		debianMu.Unlock()
	})
}

func TestDebianStatePersistenceAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	resetDebianStateForTest(t, dir)
	id := testIdentity()
	setDebianState(debianInstallState{
		State: "staged", TargetDisk: id.LinuxDevice, TargetIdentity: &id,
		PlanID: "plan-abc", WorkDir: filepath.Join(dir, "debian-install"),
		PreseedPath: filepath.Join(dir, "debian-install", "preseed.cfg"),
		Message:     "staged https://example.com/linux?sig=secret-signature",
	})
	path := filepath.Join(dir, "debian-install-state.json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
			t.Errorf("state file perm = %o, want 600", st.Mode().Perm())
		}
	}
	for _, leak := range []string{"secret-signature", "tskey-", "Password"} {
		if strings.Contains(string(b), leak) {
			t.Errorf("persisted state leaks %q: %s", leak, b)
		}
	}
	// 模拟重启：内存清零 + 未恢复标记，get 应从磁盘恢复。
	// preseed 文件不存在 -> staged 改判 staged_expired（不假装可用）。
	debianMu.Lock()
	debianSt = debianInstallState{State: "idle"}
	debianStateLoaded = false
	debianMu.Unlock()
	st := getDebianState()
	if st.State != "staged_expired" || st.TargetIdentity == nil ||
		st.TargetIdentity.SerialNumber != id.SerialNumber || st.PlanID != "plan-abc" ||
		st.ESPBCDStatus != espBCDStatus || st.BootWriteEnabled {
		t.Errorf("restored state wrong: %+v", st)
	}
	// downloading 中途重启 -> error 中断，不假装继续。
	setDebianState(debianInstallState{State: "downloading", TargetDisk: id.LinuxDevice, TargetIdentity: &id})
	debianMu.Lock()
	debianSt = debianInstallState{State: "idle"}
	debianStateLoaded = false
	debianMu.Unlock()
	if st := getDebianState(); st.State != "error" || !strings.Contains(st.Message, "中断") {
		t.Errorf("interrupted download state wrong: %+v", st)
	}
}

func TestDebianInstallBootWriteRequestBlocked(t *testing.T) {
	oldToken := token
	token = "test-token-boot"
	defer func() { token = oldToken }()
	sha := strings.Repeat("a", 64)
	body := `{"kernel_sha256":"` + sha + `","initrd_sha256":"` + sha + `","enable_boot_write":true}`
	req := httptest.NewRequest(http.MethodPost, "/install/debian", strings.NewReader(body))
	req.Header.Set("X-Agent-Token", token)
	rec := httptest.NewRecorder()
	handleDebianInstall(rec, req)
	if !strings.Contains(rec.Body.String(), "not_implemented_not_verified") ||
		!strings.Contains(rec.Body.String(), `"boot_write_enabled":false`) {
		t.Errorf("boot write request must be explicitly blocked: %d %s", rec.Code, rec.Body.String())
	}
}

func TestBootOrSystemDiskRejected(t *testing.T) {
	for _, mut := range []func(*diskInfo){
		func(d *diskInfo) { d.IsBoot = true },
		func(d *diskInfo) { d.IsSystem = true },
	} {
		d := identDisk("0", "NVMe", "Samsung SSD 980", "S6B0NX0T123456", 512110190592)
		mut(&d)
		if _, _, errStr := resolveTargetDiskWithIdentity("/dev/nvme0n1", []diskInfo{d}, expectedDiskIdentity{}); errStr == "" {
			t.Error("explicit boot/system disk must be rejected")
		}
		if _, _, errStr := resolveTargetDiskWithIdentity("", []diskInfo{d}, expectedDiskIdentity{}); errStr == "" {
			t.Error("auto-selected boot/system disk must be rejected")
		}
	}
	// preseed 无序列号时 by-id 门禁必须停住，不得放行擦除。
	if g := preseedSerialGate("/dev/nvme0n1", ""); !strings.Contains(g, "halting before partitioning") {
		t.Errorf("empty serial gate must halt: %s", g)
	}
	if g := preseedSerialGate("/dev/nvme0n1", "S6B0NX0T123456"); !strings.Contains(g, "/dev/disk/by-id") || !strings.Contains(g, "S6B0NX0T123456") {
		t.Errorf("serial gate must check by-id: %s", g)
	}
}
