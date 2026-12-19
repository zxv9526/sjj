package main

import (
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// 防变砖第2项：download 防覆盖 + 磁盘 512MB 预留。

func stubDownloadFree(t *testing.T, free int64, ok bool) {
	t.Helper()
	old := downloadFreeBytes
	downloadFreeBytes = func(string) (int64, bool) { return free, ok }
	t.Cleanup(func() { downloadFreeBytes = old })
}

func TestEnsureDownloadDestAbsent(t *testing.T) {
	dir := t.TempDir()
	if err := ensureDownloadDestAbsent(filepath.Join(dir, "new.iso")); err != nil {
		t.Errorf("不存在应放行: %v", err)
	}
	if err := ensureDownloadDestAbsent(filepath.Join(dir, "sub", "new.iso")); err != nil {
		t.Errorf("父目录不存在应放行: %v", err)
	}
	existing := filepath.Join(dir, "firmware.img")
	if err := os.WriteFile(existing, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ensureDownloadDestAbsent(existing); err == nil {
		t.Error("已存在文件必须拒绝覆盖")
	}
	if err := os.Mkdir(filepath.Join(dir, "adir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := ensureDownloadDestAbsent(filepath.Join(dir, "adir")); err == nil {
		t.Error("已存在目录必须拒绝")
	}
	if runtime.GOOS != "windows" {
		link := filepath.Join(dir, "link.img")
		if err := os.Symlink(existing, link); err != nil {
			t.Fatal(err)
		}
		if err := ensureDownloadDestAbsent(link); err == nil {
			t.Error("已存在符号链接必须拒绝")
		}
		dangling := filepath.Join(dir, "dangling.img")
		if err := os.Symlink(filepath.Join(dir, "nope"), dangling); err == nil {
			if err := ensureDownloadDestAbsent(dangling); err == nil {
				t.Error("悬空符号链接也算已存在，必须拒绝")
			}
		}
	}
}

func TestRenameDownloadPartRefusesOverwrite(t *testing.T) {
	dir := t.TempDir()
	part := filepath.Join(dir, "x.img.part-abc")
	dest := filepath.Join(dir, "x.img")
	if err := os.WriteFile(part, []byte("downloaded"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 下载期间目标被创建（竞态）：rename 前复查必须拦下且原文件不动。
	if err := os.WriteFile(dest, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := renameDownloadPart(part, dest); err == nil {
		t.Fatal("目标已存在时 rename 必须拒绝")
	}
	if b, _ := os.ReadFile(dest); string(b) != "original" {
		t.Errorf("既有文件被覆盖: %q", b)
	}
	if err := os.Remove(dest); err != nil {
		t.Fatal(err)
	}
	if err := renameDownloadPart(part, dest); err != nil {
		t.Fatalf("目标不存在应正常落盘: %v", err)
	}
	if b, _ := os.ReadFile(dest); string(b) != "downloaded" {
		t.Errorf("落盘内容错误: %q", b)
	}
}

func TestCheckDownloadSpaceReserve(t *testing.T) {
	dir := t.TempDir()
	const reserve = int64(downloadReserveBytes)
	if reserve != 512<<20 {
		t.Fatalf("预留应为 512MB, got %d", reserve)
	}
	stubDownloadFree(t, reserve, true)
	if err := checkDownloadSpace(dir, 0); err != nil {
		t.Errorf("free==预留应放行: %v", err)
	}
	if err := checkDownloadSpace(dir, -1); err != nil {
		t.Errorf("大小未知(-1)只查预留应放行: %v", err)
	}
	stubDownloadFree(t, reserve-1, true)
	if err := checkDownloadSpace(dir, 0); err == nil {
		t.Error("free<预留必须拒绝")
	}
	stubDownloadFree(t, reserve+100<<20, true)
	if err := checkDownloadSpace(dir, 100<<20); err != nil {
		t.Errorf("free==文件+预留应放行: %v", err)
	}
	if err := checkDownloadSpace(dir, 100<<20+1); err == nil {
		t.Error("下载后预留不足必须拒绝")
	}
	stubDownloadFree(t, 0, false)
	if err := checkDownloadSpace(dir, 0); err == nil {
		t.Error("查不到磁盘空间必须拒绝")
	}
}

func TestCheckDownloadSpaceUsesNearestExistingDir(t *testing.T) {
	dir := t.TempDir()
	var gotDir string
	old := downloadFreeBytes
	downloadFreeBytes = func(d string) (int64, bool) { gotDir = d; return 1 << 40, true }
	t.Cleanup(func() { downloadFreeBytes = old })
	if err := checkDownloadSpace(filepath.Join(dir, "a", "b"), 0); err != nil {
		t.Fatal(err)
	}
	if gotDir != dir {
		t.Errorf("应落到最近已存在祖先 %q, got %q", dir, gotDir)
	}
}

func TestCountingWriterAbortsWhenReserveBreached(t *testing.T) {
	atomic.StoreInt32(&remoteEnabled, 1)
	stubDownloadFree(t, downloadReserveBytes-1, true)
	cw := &countingWriter{w: io.Discard, total: 0,
		dir: t.TempDir(), lastSpaceCheck: time.Now().Add(-time.Minute)}
	if _, err := cw.Write([]byte("data")); err == nil ||
		!strings.Contains(err.Error(), "insufficient disk space") {
		t.Errorf("下载中跌破预留应中止, got %v", err)
	}
	stubDownloadFree(t, downloadReserveBytes, true)
	cw2 := &countingWriter{w: io.Discard, total: 0,
		dir: t.TempDir(), lastSpaceCheck: time.Now().Add(-time.Minute)}
	if _, err := cw2.Write([]byte("data")); err != nil {
		t.Errorf("预留充足应放行: %v", err)
	}
}

func TestParseDfFreeBytes(t *testing.T) {
	out := "Filesystem     1024-blocks    Used Available Capacity Mounted on\n" +
		"/dev/sda1        100000000 40000000  60000000      40% /home/user\n"
	free, ok := parseDfFreeBytes(out)
	if !ok || free != 60000000*1024 {
		t.Errorf("df 解析错误: %d %v", free, ok)
	}
	for _, bad := range []string{"", "only header\n", "a b\nx y z\n", "h\n/dev/sda 1 2 notnum 3% /\n", "h\n/dev/sda 1 2 -5 3% /\n"} {
		if _, ok := parseDfFreeBytes(bad); ok {
			t.Errorf("坏 df 输出应拒绝: %q", bad)
		}
	}
}

func TestDiskFreeBytesExecRealDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("windows 走 PowerShell，本机 linux 只验 df 路径")
	}
	free, ok := diskFreeBytesExec(t.TempDir())
	if !ok || free <= 0 {
		t.Errorf("真实目录应查到可用空间: %d %v", free, ok)
	}
}

func TestValidateDownloadDestRootToolsAndBackup(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "phone-root-agent.exe")
	for _, rel := range []string{
		"adb.exe", "fastboot.exe", "ADB.EXE", "adb", "fastboot",
		"AdbWinApi.dll", "backup/boot.img", "backup/pixel_123/boot.img",
		"BACKUP/x.img",
	} {
		if err := validateDownloadDest(filepath.Join(dir, rel), dir, exe); err == nil {
			t.Errorf("should reject %s", rel)
		}
	}
	for _, rel := range []string{"boot.img", "downloads/boot.img", "downloads/adb.exe"} {
		if err := validateDownloadDest(filepath.Join(dir, rel), dir, exe); err != nil {
			t.Errorf("should allow %s: %v", rel, err)
		}
	}
}
