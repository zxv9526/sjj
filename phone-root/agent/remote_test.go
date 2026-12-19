package main

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

// 暂停远程控制后重启（重新 initRemoteState）仍保持暂停。
func TestRemotePausePersists(t *testing.T) {
	dir := t.TempDir()
	atomic.StoreInt32(&remoteEnabled, 1)
	initRemoteState(dir)
	if !remoteIsEnabled() {
		t.Fatal("should start enabled with no state file")
	}
	if toggleRemote() {
		t.Fatal("toggle should pause")
	}
	if b, err := os.ReadFile(filepath.Join(dir, "remote-paused")); err != nil || string(b) != "1" {
		t.Fatalf("state file = %q err %v", b, err)
	}
	// 模拟重启：内存状态重置后从状态目录恢复
	atomic.StoreInt32(&remoteEnabled, 1)
	initRemoteState(dir)
	if remoteIsEnabled() {
		t.Fatal("pause not restored after restart")
	}
	if !toggleRemote() {
		t.Fatal("toggle should resume")
	}
	atomic.StoreInt32(&remoteEnabled, 1)
	initRemoteState(dir)
	if !remoteIsEnabled() {
		t.Fatal("resume not restored after restart")
	}
}

// 首次无暂停状态文件：保持可连客服（哪怕内存里此前是暂停），
// 与“文件存在但损坏则暂停”明确区分。
func TestInitRemoteStateFirstRunNoFileEnabled(t *testing.T) {
	dir := t.TempDir()
	atomic.StoreInt32(&remoteEnabled, 0)
	defer atomic.StoreInt32(&remoteEnabled, 1)
	initRemoteState(dir)
	if !remoteIsEnabled() {
		t.Fatal("first run without state file should stay reachable for support")
	}
}

// 暂停状态文件存在但内容损坏/为空/读不了：一律暂停（fail closed）。
func TestInitRemoteStateCorruptFailsClosedVariants(t *testing.T) {
	defer atomic.StoreInt32(&remoteEnabled, 1)
	for _, content := range []string{"", "garbage", "2", "true"} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "remote-paused"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		atomic.StoreInt32(&remoteEnabled, 1)
		initRemoteState(dir)
		if remoteIsEnabled() {
			t.Fatalf("state file content %q left remote enabled", content)
		}
	}
	// 读不了（用目录冒充文件）同样暂停，不当首次运行。
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "remote-paused"), 0o700); err != nil {
		t.Fatal(err)
	}
	atomic.StoreInt32(&remoteEnabled, 1)
	initRemoteState(dir)
	if remoteIsEnabled() {
		t.Fatal("unreadable state file left remote enabled")
	}
}

// writeFileAtomic 落盘路径完整走通：内容正确、无残留临时文件、
// 目录 fsync 可用（fsync 本身无法在单测里直接观测）。
func TestWriteFileAtomicSyncsAndLeavesNoTemp(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "remote-paused")
	if err := writeFileAtomic(path, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "1" {
		t.Fatalf("file = %q err %v", b, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("temp files left behind: %v", entries)
	}
	if err := syncDir(dir); err != nil {
		t.Fatalf("syncDir: %v", err)
	}
}
