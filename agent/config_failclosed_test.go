package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// 配置相关全局状态恢复，避免污染其他测试。
func resetConfigState(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		cfgMu.Lock()
		cfgDir = ""
		cfgCurrent = tailscaleConfig{}
		cfgHash = ""
		cfgSeenFile = false
		cfgFailClosed = false
		cfgMu.Unlock()
		setRemoteEnabled(true)
	})
}

func writeConfig(t *testing.T, dir, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "tailscale.json"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// 首次无配置文件：保持可连客服（哪怕内存里此前是暂停）。
func TestLoadConfigFirstRunNoFileEnabled(t *testing.T) {
	resetConfigState(t)
	dir := t.TempDir()
	setRemoteEnabled(false)
	loadTailscaleConfig(dir)
	if !remoteIsEnabled() {
		t.Fatal("first run without config should stay reachable for support")
	}
	// 还没生成配置文件时 watch 重读也不能暂停。
	if reloadTailscaleConfig() {
		t.Fatal("reload with still no config reported change")
	}
	if !remoteIsEnabled() {
		t.Fatal("reload with still no config paused remote")
	}
}

// 配置文件存在但损坏：默认暂停，且不采用部分解析出的字段。
func TestLoadConfigCorruptFailsClosed(t *testing.T) {
	resetConfigState(t)
	for _, content := range []string{
		"{not json",
		"",
		`{"auth_key":"tskey-auth-0123456789abcdef","remote_assist":"false"}`,
		`{"remote_assist":false`, // 写一半断电的截断文件
		`[]`,
	} {
		dir := t.TempDir()
		writeConfig(t, dir, content)
		setRemoteEnabled(true)
		cfg := loadTailscaleConfig(dir)
		if remoteIsEnabled() {
			t.Fatalf("corrupt config %q left remote enabled", content)
		}
		if cfg.AuthKey != "" || cfg.RemoteAssist != nil {
			t.Fatalf("corrupt config %q partially applied: %+v", content, cfg)
		}
	}
}

// 配置路径读不了（这里用目录冒充文件）：同样暂停，不当首次运行。
func TestLoadConfigUnreadableFailsClosed(t *testing.T) {
	resetConfigState(t)
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "tailscale.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	setRemoteEnabled(true)
	loadTailscaleConfig(dir)
	if remoteIsEnabled() {
		t.Fatal("unreadable config left remote enabled")
	}
}

// 合法配置按 remote_assist 恢复：false 暂停，缺省开启。
func TestLoadConfigValidAppliesRemoteAssist(t *testing.T) {
	resetConfigState(t)
	dir := t.TempDir()
	writeConfig(t, dir, `{"remote_assist":false}`)
	setRemoteEnabled(true)
	loadTailscaleConfig(dir)
	if remoteIsEnabled() {
		t.Fatal("remote_assist=false not applied on load")
	}
	writeConfig(t, dir, `{}`)
	loadTailscaleConfig(dir)
	if !remoteIsEnabled() {
		t.Fatal("config without remote_assist should enable remote")
	}
}

// 运行中配置被改坏：立即暂停；同一损坏内容不重复触发；客户本地
// 恢复后保存合法配置能修好；外部修复文件也能恢复。
func TestReloadConfigCorruptPausesAndRecovers(t *testing.T) {
	resetConfigState(t)
	dir := t.TempDir()
	writeConfig(t, dir, `{"auth_key":"tskey-auth-0123456789abcdef"}`)
	loadTailscaleConfig(dir)
	if !remoteIsEnabled() {
		t.Fatal("valid config should start enabled")
	}
	writeConfig(t, dir, "{corrupt")
	if !reloadTailscaleConfig() {
		t.Fatal("reload of corrupt config reported no change")
	}
	if remoteIsEnabled() {
		t.Fatal("corrupt config did not pause remote")
	}
	if peekConfig().AuthKey == "" {
		t.Fatal("last good config lost on corruption; local recovery would drop auth key")
	}
	if reloadTailscaleConfig() {
		t.Fatal("same corrupt content re-triggered reload")
	}
	// 客户在本地界面点恢复：toggle 后 currentConfig 重读同一损坏
	// 文件不能把恢复顶回去，随后保存把文件修好。
	if !toggleRemote() {
		t.Fatal("toggle should resume")
	}
	cfg := currentConfig()
	if !remoteIsEnabled() {
		t.Fatal("re-reading same corrupt file undid local resume")
	}
	enabled := true
	cfg.RemoteAssist = &enabled
	if err := saveTailscaleConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if !remoteIsEnabled() {
		t.Fatal("saving repaired config did not keep remote enabled")
	}
	// 再次改坏后，外部修复为合法文件也不能恢复（防洗暂停），
	// 只能本地 UI 恢复。
	writeConfig(t, dir, "{corrupt again")
	if !reloadTailscaleConfig() || remoteIsEnabled() {
		t.Fatal("second corruption did not pause remote")
	}
	writeConfig(t, dir, `{"remote_assist":true}`)
	reloadTailscaleConfig()
	if remoteIsEnabled() {
		t.Fatal("external repair washed away fail-closed pause")
	}
	if !toggleRemote() {
		t.Fatal("local UI toggle should resume")
	}
}

// 配置存在过后被删：暂停（不能靠删文件绕过暂停）；原样恢复后按
// 文件内容恢复，不卡在 fail-closed。
func TestReloadConfigDeletedAfterSeenPauses(t *testing.T) {
	resetConfigState(t)
	dir := t.TempDir()
	writeConfig(t, dir, `{}`)
	loadTailscaleConfig(dir)
	if !remoteIsEnabled() {
		t.Fatal("valid config should start enabled")
	}
	if err := os.Remove(filepath.Join(dir, "tailscale.json")); err != nil {
		t.Fatal(err)
	}
	if !reloadTailscaleConfig() || remoteIsEnabled() {
		t.Fatal("deleting seen config did not pause remote")
	}
	if reloadTailscaleConfig() {
		t.Fatal("still-missing config re-triggered reload")
	}
	writeConfig(t, dir, `{}`)
	reloadTailscaleConfig()
	if remoteIsEnabled() {
		t.Fatal("restoring config file washed away pause; resume is local UI only")
	}
}

// 暂停保存落盘：文件内容为 remote_assist=false、无残留临时文件、
// 重启（重新 load）仍暂停；保存恢复后重启仍开启。fsync 本身无法在
// 单测里观测，这里验证保存路径完整走通且目录 fsync 可用。
func TestSaveConfigPausePersists(t *testing.T) {
	resetConfigState(t)
	dir := t.TempDir()
	loadTailscaleConfig(dir)
	paused := false
	if err := saveTailscaleConfig(tailscaleConfig{RemoteAssist: &paused}); err != nil {
		t.Fatal(err)
	}
	if remoteIsEnabled() {
		t.Fatal("saving remote_assist=false did not pause remote")
	}
	b, err := os.ReadFile(filepath.Join(dir, "tailscale.json"))
	if err != nil {
		t.Fatal(err)
	}
	var saved tailscaleConfig
	if err := json.Unmarshal(b, &saved); err != nil || saved.RemoteAssist == nil || *saved.RemoteAssist {
		t.Fatalf("saved config = %s err %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "tailscale.json.tmp")); !os.IsNotExist(err) {
		t.Fatalf("temp file left behind, stat err %v", err)
	}
	if runtime.GOOS != "windows" {
		if st, err := os.Stat(filepath.Join(dir, "tailscale.json")); err != nil || st.Mode().Perm() != 0o600 {
			t.Fatalf("config perm = %v err %v, want 0600", st.Mode().Perm(), err)
		}
		if err := syncConfigDir(dir); err != nil {
			t.Fatalf("syncConfigDir: %v", err)
		}
		if err := syncConfigDir(filepath.Join(dir, "no-such-dir")); err == nil {
			t.Fatal("syncConfigDir on missing dir should fail")
		}
	}
	// 模拟重启：内存先置开启，再从磁盘恢复暂停。
	setRemoteEnabled(true)
	loadTailscaleConfig(dir)
	if remoteIsEnabled() {
		t.Fatal("pause not restored after restart")
	}
	enabled := true
	if err := saveTailscaleConfigLocal(tailscaleConfig{RemoteAssist: &enabled}); err != nil {
		t.Fatal(err)
	}
	setRemoteEnabled(false)
	loadTailscaleConfig(dir)
	if !remoteIsEnabled() {
		t.Fatal("resume not restored after restart")
	}
}
