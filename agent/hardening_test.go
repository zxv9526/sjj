package main

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestValidateDownloadURL(t *testing.T) {
	for _, bad := range []string{
		"http://example.com/x.iso", "https://127.0.0.1/x", "https://192.168.1.1/x",
		"https://100.64.0.1/x", "https://localhost/x", "ftp://example.com/x",
	} {
		if validateDownloadURL(bad) == nil {
			t.Errorf("应拒绝 %s", bad)
		}
	}
	if err := validateDownloadURL("https://example.com/x.iso"); err != nil {
		t.Errorf("公网 https 应放行: %v", err)
	}
}

func TestValidateDownloadDest(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "agent.exe")
	if err := validateDownloadDest(filepath.Join(dir, "fw.iso"), dir, exe); err != nil {
		t.Errorf("exe 目录内应放行: %v", err)
	}
	for _, bad := range []string{
		filepath.Join(dir, "..", "evil.iso"), exe,
		filepath.Join(dir, "token"), filepath.Join(dir, "tailscale.json"),
	} {
		if validateDownloadDest(bad, dir, exe) == nil {
			t.Errorf("应拒绝 %s", bad)
		}
	}
}

func TestSanitizeDownloadURL(t *testing.T) {
	got := sanitizeDownloadURL("https://user:pass@example.com/x.iso?sig=secret#frag")
	if strings.Contains(got, "secret") || strings.Contains(got, "pass") {
		t.Errorf("未脱敏: %s", got)
	}
}

func TestValidPairingTokenAndWeakRotation(t *testing.T) {
	if validPairingToken("0123456789abcdef") {
		t.Error("16 字符弱令牌应拒绝")
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "token"), []byte("0123456789abcdef"), 0o644)
	tok := loadOrCreateToken(dir)
	if !validPairingToken(tok) || tok == "0123456789abcdef" {
		t.Errorf("弱令牌应被轮换: %q", tok)
	}
	if loadOrCreateToken(dir) != tok {
		t.Error("新令牌应持久化")
	}
}

func TestPauseCancelsRemoteContext(t *testing.T) {
	setRemoteEnabled(true)
	ctx, cancel := remoteContext(context.Background())
	defer cancel()
	setRemoteEnabled(false)
	defer setRemoteEnabled(true)
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("暂停未取消远程操作 context")
	}
}

func TestCappedWriter(t *testing.T) {
	c := &cappedWriter{limit: 4}
	n, _ := c.Write([]byte("0123456789"))
	if n != 10 || len(c.buf) != 4 || !c.truncated {
		t.Errorf("限长 writer 异常 n=%d buf=%q trunc=%v", n, c.buf, c.truncated)
	}
}

func TestPrivateSourceIPExcludesCGNAT(t *testing.T) {
	if isPrivateSourceIP(net.ParseIP("100.64.0.1")) {
		t.Error("100.64/10 不应算局域网")
	}
	for _, ok := range []string{"192.168.1.5", "10.0.0.5", "172.16.0.5", "127.0.0.1"} {
		if !isPrivateSourceIP(net.ParseIP(ok)) {
			t.Errorf("%s 应为私有", ok)
		}
	}
}

func TestValidFileNameWindows(t *testing.T) {
	for _, bad := range []string{"evil.exe.", "evil.exe ", "CON.txt", "照片.", "a:b.txt"} {
		if validFileName(bad) {
			t.Errorf("应拒绝文件名 %q", bad)
		}
	}
	if !validFileName("照片.jpg") {
		t.Error("正常文件名应放行")
	}
}

func TestSanitizeMediaNameLongExtNoPanic(t *testing.T) {
	name := sanitizeMediaName("a." + strings.Repeat("x", 200))
	if len([]rune(name)) > 120 {
		t.Errorf("超长文件名未截断: %d", len([]rune(name)))
	}
}

func TestLoadChatCorruptQuarantine(t *testing.T) {
	dir := t.TempDir()
	chatStateDir = dir
	chatCache = nil
	defer func() { chatCache = nil }()
	os.WriteFile(chatPath(), []byte("{corrupt"), 0o600)
	os.WriteFile(chatPath()+".bak", []byte(`{"next_id":5,"messages":[{"id":9}],"members":[]}`), 0o600)
	st := loadChatLocked()
	if st.NextID != 10 {
		t.Errorf("应恢复备份并修正 NextID，got %d", st.NextID)
	}
	entries, _ := os.ReadDir(dir)
	found := false
	for _, e := range entries {
		if strings.Contains(e.Name(), ".corrupt-") {
			found = true
		}
	}
	if !found {
		t.Error("损坏 chat.json 应被隔离保留")
	}
}
