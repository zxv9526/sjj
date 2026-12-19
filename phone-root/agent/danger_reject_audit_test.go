package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// 防变砖第5项：danger 拒绝路径（phone-root 端，状态在 phone.go，
// 拒绝逻辑在 remote.go）。客服查询须看到 rejected，且明确标注
// consumeDangerConfirmation 未接入真实刷机接口。
func TestDangerRejectVisibleInStatusAndBlocksConsume(t *testing.T) {
	oldToken := token
	token = "test-token-phone-reject"
	atomic.StoreInt32(&remoteEnabled, 1)
	instructMu.Lock()
	instructID, instructTitle, instructDanger = 7, "刷机", true
	instructAcked, instructConsumed = true, false
	instructCreatedAt, instructAckedAt = time.Now(), time.Now()
	instructRejectedID = 0
	instructMu.Unlock()
	t.Cleanup(func() {
		token = oldToken
		instructMu.Lock()
		instructID, instructDanger, instructAcked, instructConsumed = 0, false, false, false
		instructRejectedID = 0
		instructMu.Unlock()
	})

	if _, ok := rejectInstruct(7); !ok {
		t.Fatal("reject should succeed")
	}
	if !instructIsRejected(7) {
		t.Fatal("instructIsRejected should be true")
	}
	if consumeDangerConfirmation(7) {
		t.Fatal("被拒后 danger 确认不能被消费")
	}

	req := httptest.NewRequest(http.MethodGet, "/phone/instruct/status", nil)
	req.Header.Set("X-Agent-Token", token)
	rec := httptest.NewRecorder()
	handleInstructStatusWithReject(rec, req)
	var st map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("status not json: %v %s", err, rec.Body.String())
	}
	if st["rejected"] != true || st["state"] != "rejected" || st["acked"] != false {
		t.Fatalf("客服查询应看到被拒: %v", st)
	}
	if st["danger_wired"] != false || st["flash_execution_wired"] != false {
		t.Fatalf("须明确标注 danger 未接入真实刷机接口: %v", st)
	}

	// 新弹窗（ID 自增）不应带旧拒绝状态。
	req2 := httptest.NewRequest(http.MethodPost, "/phone/instruct",
		strings.NewReader(`{"title":"t","body":"b","danger":true}`))
	req2.Header.Set("X-Agent-Token", token)
	rec2 := httptest.NewRecorder()
	handleInstruct(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("handleInstruct code=%d body=%s", rec2.Code, rec2.Body.String())
	}
	instructMu.Lock()
	rejected := instructRejectedLocked()
	instructMu.Unlock()
	if rejected {
		t.Fatal("新弹窗不应带旧拒绝状态")
	}
}

// 刷机执行未接入：/phone/stage 标记 flash running/done 必须被拒绝，
// blocked 展示照常。
func TestPhoneStageFlashExecutionRefusedUntilWired(t *testing.T) {
	oldToken := token
	token = "test-token-phone-stage"
	atomic.StoreInt32(&remoteEnabled, 1)
	t.Cleanup(func() {
		token = oldToken
		updateFlashStage("detect", "idle", "")
	})

	post := func(body string) map[string]any {
		req := httptest.NewRequest(http.MethodPost, "/phone/stage", strings.NewReader(body))
		req.Header.Set("X-Agent-Token", token)
		rec := httptest.NewRecorder()
		handlePhoneStageGuarded(rec, req)
		var resp map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("stage resp not json: %v %s", err, rec.Body.String())
		}
		return resp
	}

	resp := post(`{"step":"flash","status":"running"}`)
	if resp["ok"] != false || resp["danger_wired"] != false {
		t.Fatalf("flash running 应被拒绝并标注未接入: %v", resp)
	}
	resp = post(`{"step":"flash","status":"done"}`)
	if resp["ok"] != false {
		t.Fatalf("flash done 应被拒绝: %v", resp)
	}
	// flash blocked 不被本守卫拒绝（仍受 phone.go 原有备份校验把关，
	// 故只断言响应不是未接入拒绝）；非 flash 步骤展示照常。
	resp = post(`{"step":"flash","status":"blocked","detail":"等待接入"}`)
	if _, refused := resp["danger_wired"]; refused {
		t.Fatalf("flash blocked 不应被未接入守卫拒绝: %v", resp)
	}
	resp = post(`{"step":"detect","status":"blocked","detail":"等待"}`)
	if resp["ok"] != true {
		t.Fatalf("非 flash 步骤展示应照常: %v", resp)
	}
}

// 防变砖第6项：exec 审计落盘，只记哈希不记原文/令牌。
func TestExecAuditLogHashOnly(t *testing.T) {
	dir := t.TempDir()
	oldPath, oldToken := execAuditPath, token
	execAuditPath = filepath.Join(dir, "exec-audit.log")
	token = "test-token-phone-audit-secret"
	atomic.StoreInt32(&remoteEnabled, 1)
	t.Cleanup(func() { execAuditPath, token = oldPath, oldToken })

	run := func(cmd string) map[string]any {
		body, _ := json.Marshal(map[string]any{"cmd": cmd})
		req := httptest.NewRequest(http.MethodPost, "/exec", strings.NewReader(string(body)))
		req.Header.Set("X-Agent-Token", token)
		rec := httptest.NewRecorder()
		handleExec(rec, req)
		var resp map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("exec resp not json: %v %s", err, rec.Body.String())
		}
		return resp
	}

	secretCmd := "echo AUDIT_SECRET_XYZ"
	run(secretCmd)
	if resp := run("fastboot flash boot boot.img"); resp["error"] == nil {
		t.Fatalf("destructive should be blocked: %v", resp)
	}

	b, err := os.ReadFile(execAuditPath)
	if err != nil {
		t.Fatalf("audit log missing: %v", err)
	}
	content := string(b)
	if strings.Contains(content, "AUDIT_SECRET_XYZ") || strings.Contains(content, "echo") ||
		strings.Contains(content, token) || strings.Contains(content, "fastboot") {
		t.Fatalf("审计日志不得含命令原文/令牌: %s", content)
	}
	lines := strings.Split(strings.TrimSpace(content), "\n")
	if len(lines) != 2 {
		t.Fatalf("want 2 audit lines, got %d: %s", len(lines), content)
	}
	sum := sha256.Sum256([]byte(secretCmd))
	var first, second map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &second); err != nil {
		t.Fatal(err)
	}
	if first["cmd_sha256"] != hex.EncodeToString(sum[:]) || first["exit_code"] != float64(0) ||
		first["blocked"] != false || first["time"] == "" {
		t.Fatalf("bad executed audit record: %v", first)
	}
	if second["blocked"] != true || second["exit_code"] != float64(-1) ||
		second["outcome"] != "blocked_destructive" {
		t.Fatalf("bad blocked audit record: %v", second)
	}
	if st, err := os.Stat(execAuditPath); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("audit log perm should be 0600: %v %v", st, err)
	}
}
