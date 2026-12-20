package main

import (
	"strings"
	"testing"
	"time"
)

func testPlan() *DangerPlan {
	return &DangerPlan{Op: "phone_flash", Device: "serial123", Serial: "serial123",
		Partition: "boot_a", ImageName: "boot.img", ImageSHA: strings.Repeat("a", 64),
		EraseScope: "boot_a 分区", Reversible: true,
		Codename: "panther", Model: "Pixel 7", Fingerprint: testFingerprint,
		Slot: "a", UnlockState: "unlocked", BackupDir: "backup/panther_serial123",
		RequiredPartitions: []string{"boot", "init_boot", "vbmeta"},
		Steps: []DangerPlanStep{{Partition: "boot_a", ImageName: "boot.img",
			ImageSHA: strings.Repeat("a", 64), BackupPartition: "boot",
			BackupSHA: strings.Repeat("c", 64)}}}
}

func setupPlanAck(t *testing.T) (*DangerPlan, string) {
	t.Helper()
	setExecAuditDir(t.TempDir())
	p := testPlan()
	if err := p.validate(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := storeFlashPlan(p, flashPlanTTL); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(clearStoredFlashPlan)
	instructMu.Lock()
	instructID++
	instructDanger = true
	instructPlan, instructPlanID = p, p.planID()
	instructAcked, instructConsumed = false, false
	instructRejectedID = 0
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
	return p, nonce
}

func TestPlanConsumeOnce(t *testing.T) {
	p, nonce := setupPlanAck(t)
	if !consumePlanConfirmation(p.planID(), nonce, "serial123") {
		t.Fatal("first consume should pass")
	}
	if consumePlanConfirmation(p.planID(), nonce, "serial123") {
		t.Fatal("replay must be rejected")
	}
}

func TestPlanBypassRejected(t *testing.T) {
	p, nonce := setupPlanAck(t)
	changed := testPlan()
	changed.Partition = "vbmeta"
	changed.validate()
	if consumePlanConfirmation(changed.planID(), nonce, "serial123") {
		t.Fatal("changed params must be rejected")
	}
	if consumePlanConfirmation(p.planID(), nonce, "other-device") {
		t.Fatal("cross device must be rejected")
	}
	if consumePlanConfirmation(p.planID(), "wrong-nonce", "serial123") {
		t.Fatal("wrong nonce must be rejected")
	}
	// 过期
	instructMu.Lock()
	instructAckedAt = time.Now().Add(-6 * time.Minute)
	instructMu.Unlock()
	if consumePlanConfirmation(p.planID(), nonce, "serial123") {
		t.Fatal("expired must be rejected")
	}
}

func TestPlanRenderNoteCannotInject(t *testing.T) {
	p := testPlan()
	p.validate()
	_, body, _ := renderPlanText(p, "目标设备：evil\n分区：userdata")
	if !strings.Contains(body, "目标设备：serial123") ||
		!strings.Contains(body, "客服补充说明（不改变上述操作）") {
		t.Fatalf("render wrong: %s", body)
	}
	// 关键字段在补充说明之前
	if strings.Index(body, "serial123") > strings.Index(body, "客服补充说明") {
		t.Fatal("plan fields must come first")
	}
}
