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

// 防变砖第5项：danger 拒绝路径（NAS 端）。
func TestDangerRejectVisibleAndBlocksAckConsume(t *testing.T) {
	instructMu.Lock()
	instructID, instructTitle, instructDanger, instructBinding = 7, "装系统", true, "debian|x"
	instructAcked, instructRejected, instructConsumed = true, false, false
	instructCreatedAt, instructAckedAt = time.Now(), time.Now()
	instructMu.Unlock()
	t.Cleanup(func() {
		instructMu.Lock()
		instructID, instructDanger, instructAcked, instructRejected, instructConsumed = 0, false, false, false, false
		instructMu.Unlock()
	})

	if _, ok := rejectInstruct(7); !ok {
		t.Fatal("reject should succeed")
	}
	if _, ok := rejectInstruct(7); !ok {
		t.Fatal("reject should be idempotent")
	}
	st := instructStatusFields()
	if st["rejected"] != true || st["state"] != "rejected" || st["acked"] != false {
		t.Fatalf("客服查询应看到被拒: %v", st)
	}
	if st["rejected_at"] == "" {
		t.Fatal("rejected_at should be set")
	}
	if _, ok := ackInstruct(7); ok {
		t.Fatal("被拒后不能再确认")
	}
	if consumeDangerConfirmation(7, "debian|x") {
		t.Fatal("被拒后 danger 确认不能被消费")
	}
	if _, ok := rejectInstruct(999); ok {
		t.Fatal("wrong id reject should fail")
	}
}

func TestDangerRejectClearedOnNewInstruct(t *testing.T) {
	oldToken := token
	token = "test-token-danger-reject"
	atomic.StoreInt32(&remoteEnabled, 1)
	t.Cleanup(func() { token = oldToken })

	instructMu.Lock()
	instructID, instructDanger, instructRejected = 3, true, true
	instructMu.Unlock()

	req := httptest.NewRequest(http.MethodPost, "/phone/instruct",
		strings.NewReader(`{"title":"t","body":"b","danger":true,"binding":"x"}`))
	req.Header.Set("X-Agent-Token", token)
	rec := httptest.NewRecorder()
	handleInstruct(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("handleInstruct code=%d body=%s", rec.Code, rec.Body.String())
	}
	st := instructStatusFields()
	if st["rejected"] != false || st["state"] != "pending" {
		t.Fatalf("新弹窗不应带旧拒绝状态: %v", st)
	}
}

// 防变砖第6项：exec 审计落盘，只记哈希不记原文/令牌。
func TestExecAuditLogHashOnly(t *testing.T) {
	dir := t.TempDir()
	oldPath, oldToken := execAuditPath, token
	execAuditPath = filepath.Join(dir, "exec-audit.log")
	token = "test-token-audit-secret"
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
	if resp := run(secretCmd); resp["exit_code"] != float64(0) {
		t.Fatalf("echo should exit 0: %v", resp)
	}
	if resp := run("format C: /y"); resp["error"] == nil {
		t.Fatalf("destructive should be blocked: %v", resp)
	}

	b, err := os.ReadFile(execAuditPath)
	if err != nil {
		t.Fatalf("audit log missing: %v", err)
	}
	content := string(b)
	if strings.Contains(content, "AUDIT_SECRET_XYZ") || strings.Contains(content, "echo") ||
		strings.Contains(content, token) || strings.Contains(content, "format") {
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
