package main

import (
	"context"
	"path/filepath"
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
