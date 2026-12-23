package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestPreseedLateCommandChunkedAndCapped(t *testing.T) {
	if maxCarryChatBytes > 64<<10 {
		t.Fatalf("maxCarryChatBytes too large for preseed late_command: %d", maxCarryChatBytes)
	}
	opts := debianAgentOptions{
		URL:       "https://example.com/agent",
		SHA256:    strings.Repeat("a", 64),
		CarryOver: true,
		Hostname:  "nas-test",
		Token:     "0123456789abcdef0123456789abcdef",
		ChatJSON:  `{"members":[],"messages":[{"id":"1","text":"` + strings.Repeat("x", 50<<10) + `"}]}`,
	}
	preseed := buildDebianPreseedWithIdentity(
		"deb.debian.org", "nas", "StrongPass!1234", "/dev/nvme0n1",
		diskIdentity{Model: "NVMe", SerialNumber: "S123456", SizeBytes: 256 << 30, LinuxDevice: "/dev/nvme0n1"},
		opts,
	)
	// firstboot 脚本在 preseed 里是 base64 分块写入的，明文断言要先解码拼接。
	var b64 strings.Builder
	for _, m := range regexp.MustCompile(`printf %s ([A-Za-z0-9+/=]+) >> /var/lib/family-nas-agent/\.firstboot\.b64`).FindAllStringSubmatch(preseed, -1) {
		b64.WriteString(m[1])
	}
	script, err := base64.StdEncoding.DecodeString(b64.String())
	if err != nil {
		t.Fatalf("decode firstboot script: %v", err)
	}
	if !strings.Contains(string(script), "PROTO_REDIR='=https'") {
		t.Fatalf("expected https redirect downgrade guard in firstboot script")
	}
	if !strings.Contains(preseed, ".firstboot.b64") {
		t.Fatalf("expected chunked .firstboot.b64 staging in late_command")
	}
	if !strings.Contains(preseed, "rm -f /var/lib/family-nas-agent/.firstboot.b64") {
		t.Fatalf("expected .firstboot.b64 cleanup even on decode failure")
	}
	for _, line := range strings.Split(preseed, "\n") {
		if strings.HasPrefix(line, "d-i preseed/late_command string ") {
			for _, cmd := range strings.Split(strings.TrimPrefix(line, "d-i preseed/late_command string "), "; ") {
				if len(cmd) > 32<<10 {
					t.Fatalf("single late_command step too large (%d bytes)", len(cmd))
				}
			}
		}
	}
}

func TestPreseedSerialGateBoundaryTokens(t *testing.T) {
	g := preseedSerialGate("/dev/nvme0n1", "S12345")
	if !strings.Contains(g, "*-part[0-9]*") {
		t.Fatalf("expected partition symlink exclusion in serial gate: %s", g)
	}
	if !strings.Contains(g, "*_S12345") || !strings.Contains(g, "*-S12345") {
		t.Fatalf("expected delimited serial matching: %s", g)
	}
	if strings.Contains(g, "*S12345*") {
		t.Fatalf("must not use loose substring match: %s", g)
	}
}

func TestCallICEConfigurableSTUN(t *testing.T) {
	t.Setenv("SJJ_TURN_URLS", "")
	t.Setenv("SJJ_STUN_URLS", "stun:stun.example.cn:3478, bogus, stuns:stuns.example.cn:5349")
	servers, ok := iceServers()
	if ok || len(servers) != 1 {
		t.Fatalf("unexpected iceServers: servers=%v ok=%v", servers, ok)
	}
	urls, _ := servers[0]["urls"].([]string)
	if len(urls) != 2 || urls[0] != "stun:stun.example.cn:3478" || urls[1] != "stuns:stuns.example.cn:5349" {
		t.Fatalf("unexpected STUN urls: %v", urls)
	}
}

func TestAnnotateOwnersSkipsStaleEntries(t *testing.T) {
	root := setupFilesTest(t)
	ownersPathFile := filepath.Join(root, ".owners.json")
	now := time.Now().Truncate(time.Second)
	owners := map[string]ownerRecord{
		"文档/a.txt": {Key: "m:1", Name: "爸爸", IsDir: false, Size: 10, ModUnixNano: now.UnixNano()},
		"文档/b.txt": {Key: "m:2", Name: "妈妈", IsDir: false, Size: 20, ModUnixNano: now.UnixNano()},
		"文档/c.txt": {Key: "m:3", Name: "爷爷", IsDir: false, Size: 30, ModUnixNano: now.UnixNano()},
	}
	b, err := json.Marshal(owners)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ownersPathFile, b, 0o600); err != nil {
		t.Fatal(err)
	}
	entries := []fileEntry{
		{Path: "文档/a.txt", Size: 10, Modified: now.Format(time.RFC3339)},
		{Path: "文档/b.txt", Size: 99, Modified: now.Format(time.RFC3339)},                      // size changed
		{Path: "文档/c.txt", Size: 30, Modified: now.Add(5 * time.Second).Format(time.RFC3339)}, // mtime changed
	}
	annotateOwners(entries)
	if entries[0].Owner != "爸爸" {
		t.Fatalf("fresh entry owner lost: %q", entries[0].Owner)
	}
	if entries[1].Owner != "" || entries[2].Owner != "" {
		t.Fatalf("stale entries must not keep old owner: b=%q c=%q", entries[1].Owner, entries[2].Owner)
	}
}

func TestFilesTrashListScrubsSubtreeOwners(t *testing.T) {
	root := setupFilesTest(t)
	tdir := filepath.Join(root, trashDirName)
	if err := os.MkdirAll(tdir, 0o700); err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("a", 32)
	meta := trashMeta{
		ID:            id,
		Name:          "dir",
		OriginalPath:  "文档/dir",
		IsDir:         true,
		DeletedAt:     time.Now().Format(time.RFC3339),
		DeletedByKey:  "pair",
		DeletedBy:     "admin",
		OwnerKey:      "pair",
		Owner:         "admin",
		SubtreeOwners: map[string]ownerRecord{"secret.txt": {Key: "m:secret", Name: "妈妈"}},
	}
	b, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tdir, id+".json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/files/trash", nil)
	req.Header.Set("X-Agent-Token", token)
	w := httptest.NewRecorder()
	handleFiles(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("trash list code=%d body=%s", w.Code, w.Body)
	}
	if strings.Contains(w.Body.String(), "m:secret") || strings.Contains(w.Body.String(), "subtree_owners") {
		t.Fatalf("trash list leaked internal subtree owners: %s", w.Body)
	}
}

func TestFilesUploadQuotaExceedReturns507(t *testing.T) {
	setupFilesTest(t)
	t.Setenv("FAMILY_NAS_FILES_QUOTA_MB", "1")
	t.Setenv("FAMILY_NAS_MIN_FREE_MB", "0")
	// 超过 1MB 配额（chunked/未知 ContentLength）应返回 507 而不是 400。
	body := strings.NewReader(strings.Repeat("z", (1<<20)+1024))
	req := httptest.NewRequest(http.MethodPost, "/api/files/upload?path="+url.QueryEscape("文档")+"&name=big.txt", body)
	req.ContentLength = -1
	req.Header.Set("X-Agent-Token", token)
	w := httptest.NewRecorder()
	handleFiles(w, req)
	if w.Code != http.StatusInsufficientStorage {
		t.Fatalf("quota overflow code=%d want=507 body=%s", w.Code, w.Body)
	}
}
