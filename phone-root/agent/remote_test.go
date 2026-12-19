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
