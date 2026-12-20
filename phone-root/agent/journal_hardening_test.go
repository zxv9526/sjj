package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 确认/计划 TTL 统一 5 分钟，detect 新鲜度 30 分钟。
func TestConfirmTTLUnified(t *testing.T) {
	if dangerAckWindow != 5*time.Minute || dangerConfirmWindow != 5*time.Minute ||
		planAckTTL != 5*time.Minute || flashPlanTTL != 5*time.Minute {
		t.Fatalf("TTL 应统一 5 分钟: ack=%s confirm=%s plan=%s flashPlan=%s",
			dangerAckWindow, dangerConfirmWindow, planAckTTL, flashPlanTTL)
	}
	if detectFreshWindow != 30*time.Minute {
		t.Fatalf("detect 新鲜度应 30 分钟，得 %s", detectFreshWindow)
	}
}

// 救援命令带 -s serial、路径加引号、注明只能本地手工执行。
func TestRescuePlanSerialAndQuotedPath(t *testing.T) {
	m := &backupManifest{Serial: "SERIAL123", Partitions: map[string]manifestPartition{
		"boot":   {File: "boot.img"},
		"vbmeta": {File: "vbmeta.img"},
	}}
	plan := strings.Join(buildRollbackPlan(m, filepath.Join("C:", "my backup", "panther_SERIAL123")), "\n")
	for _, want := range []string{
		"fastboot -s SERIAL123 getvar product",
		`fastboot -s SERIAL123 flash boot "`,
		"my backup",
		"fastboot -s SERIAL123 reboot",
		"客户电脑本地终端",
		"/exec",
	} {
		if !strings.Contains(plan, want) {
			t.Fatalf("救援计划缺 %q:\n%s", want, plan)
		}
	}
	if strings.Contains(plan, "fastboot flash ") || strings.Contains(plan, "fastboot reboot") {
		t.Fatalf("救援命令不应有无 -s 的 flash/reboot:\n%s", plan)
	}
}

// manifest 含 recovery 时不误拒：首次生成含 recovery，再次校验复核通过。
func TestManifestWithRecoveryNotRejected(t *testing.T) {
	setupBackupGuard(t, "SERIAL123", "panther")
	root := t.TempDir()
	dir := makeValidBackup(t, root, "panther_SERIAL123")
	writeTestImage(t, filepath.Join(dir, "recovery.img"), "ANDROID!", (1<<20)+7)
	if body := callBackupVerify(t, url.Values{"dir": {root}}); !strings.Contains(body, `"ok":true`) ||
		!strings.Contains(body, `"recovery"`) {
		t.Fatalf("含 recovery 首次校验应放行并记录: %s", body)
	}
	if body := callBackupVerify(t, url.Values{"dir": {root}, "create_manifest": {"false"}}); !strings.Contains(body, `"ok":true`) {
		t.Fatalf("manifest 含 recovery 再次校验不应误拒: %s", body)
	}
	manifest, _, err := loadBackupManifest(dir)
	if err != nil || manifest.Partitions["recovery"].SHA256 == "" {
		t.Fatalf("manifest 应含 recovery 条目: %+v err=%v", manifest, err)
	}
}

func callJournalStep(t *testing.T, partition, status string) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/phone/flash/journal/step",
		strings.NewReader(`{"partition":"`+partition+`","status":"`+status+`"}`))
	req.Header.Set("X-Agent-Token", token)
	rec := httptest.NewRecorder()
	handleFlashJournalStep(rec, req)
	return rec.Body.String()
}

// journal 状态机：done 终态不可回退；done 前镜像被换则哈希复核拒绝；
// detect 过期时登记 running/done 拒绝、failed 不挡。
func TestJournalStateMachineHashAndFreshness(t *testing.T) {
	setupBackupGuard(t, "SERIAL123", "panther")
	root := t.TempDir()
	dir := makeValidBackup(t, root, "panther_SERIAL123")
	if body := callBackupVerify(t, url.Values{"dir": {root}}); !strings.Contains(body, `"ok":true`) {
		t.Fatalf("校验应放行: %s", body)
	}
	if body := callJournalStep(t, "boot", "done"); !strings.Contains(body, `"ok":true`) {
		t.Fatalf("planned->done 应放行: %s", body)
	}
	if body := callJournalStep(t, "boot", "planned"); strings.Contains(body, `"ok":true`) ||
		!strings.Contains(body, "illegal journal transition") {
		t.Fatalf("done->planned 应拒绝: %s", body)
	}
	if body := callJournalStep(t, "boot", "failed"); strings.Contains(body, `"ok":true`) {
		t.Fatalf("done->failed 应拒绝: %s", body)
	}
	// 镜像被换后登记 done：哈希复核拒绝
	writeTestImage(t, filepath.Join(dir, "init_boot.img"), "ANDROID!", (1<<20)+99)
	if body := callJournalStep(t, "init_boot", "done"); strings.Contains(body, `"ok":true`) ||
		!strings.Contains(body, "hash recheck") {
		t.Fatalf("镜像哈希不一致登记 done 应拒绝: %s", body)
	}
	// detect 过期：running/done 拒绝，failed 记录不挡
	setDetectSnapshot(detectSnapshot{Serial: "SERIAL123", Device: "panther",
		Fingerprint: testFingerprint, Battery: 90, BatteryKnown: true,
		At: time.Now().Add(-31 * time.Minute)})
	if body := callJournalStep(t, "vbmeta", "running"); strings.Contains(body, `"ok":true`) ||
		!strings.Contains(body, "stale") {
		t.Fatalf("detect 过期登记 running 应拒绝: %s", body)
	}
	if body := callJournalStep(t, "vbmeta", "failed"); !strings.Contains(body, `"ok":true`) {
		t.Fatalf("detect 过期登记 failed 不应被挡: %s", body)
	}
}

// journal 读取限备份根：无绑定时任意目录拒绝。
func TestJournalReadLimitedToBackupRoot(t *testing.T) {
	setupBackupGuard(t, "SERIAL123", "panther")
	root := t.TempDir()
	dir := makeValidBackup(t, root, "panther_SERIAL123")
	if body := callBackupVerify(t, url.Values{"dir": {root}}); !strings.Contains(body, `"ok":true`) {
		t.Fatalf("校验应放行: %s", body)
	}
	// 绑定目录可读
	req := httptest.NewRequest(http.MethodGet, "/phone/flash/journal?dir="+url.QueryEscape(dir), nil)
	req.Header.Set("X-Agent-Token", token)
	rec := httptest.NewRecorder()
	handleFlashJournal(rec, req)
	if !strings.Contains(rec.Body.String(), `"ok":true`) ||
		!strings.Contains(rec.Body.String(), "fastboot -s SERIAL123 flash") {
		t.Fatalf("绑定目录 journal 应可读且救援命令带 -s: %s", rec.Body.String())
	}
	// 绑定丢失后，备份根外目录拒绝（即使 journal 文件真实存在）
	clearBackupBinding()
	req = httptest.NewRequest(http.MethodGet, "/phone/flash/journal?dir="+url.QueryEscape(dir), nil)
	req.Header.Set("X-Agent-Token", token)
	rec = httptest.NewRecorder()
	handleFlashJournal(rec, req)
	if strings.Contains(rec.Body.String(), `"ok":true`) ||
		!strings.Contains(rec.Body.String(), "outside backup root") {
		t.Fatalf("备份根外 journal 应拒绝: %s", rec.Body.String())
	}
}

// flash plan 复核 detect 新鲜度：快照过期拒绝生成计划。
func TestFlashPlanStaleDetectRejected(t *testing.T) {
	setupBackupGuard(t, "SERIAL123", "panther")
	root := t.TempDir()
	makeValidBackup(t, root, "panther_SERIAL123")
	if body := callBackupVerify(t, url.Values{"dir": {root}}); !strings.Contains(body, `"ok":true`) {
		t.Fatalf("校验应放行: %s", body)
	}
	setDetectSnapshot(detectSnapshot{Serial: "SERIAL123", Device: "panther",
		Fingerprint: testFingerprint, Battery: 90, BatteryKnown: true,
		At: time.Now().Add(-31 * time.Minute)})
	req := httptest.NewRequest(http.MethodPost, "/phone/flash/plan",
		strings.NewReader(`{"steps":[{"partition":"boot"}]}`))
	req.Header.Set("X-Agent-Token", token)
	rec := httptest.NewRecorder()
	handleFlashPlan(rec, req)
	if strings.Contains(rec.Body.String(), `"ok":true`) ||
		!strings.Contains(rec.Body.String(), "stale") {
		t.Fatalf("detect 过期应拒绝生成计划: %s", rec.Body.String())
	}
}
