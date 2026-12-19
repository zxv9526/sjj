package main

// 第二轮 agent 核心修复测试：Debian 单飞与 binding、exec 进程树、
// 单实例真锁、局域网明文口收紧、下载落盘面与 SSRF 拨号。

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestDebianBindingCoversCarryOverURLsAndPreseed(t *testing.T) {
	sha := strings.Repeat("a", 64)
	base := debianBinding("/dev/sda", "mirrors.example.com",
		"https://mirrors.example.com/linux", sha,
		"https://mirrors.example.com/initrd.gz", sha,
		"https://example.com/agent", sha,
		true, false, "/tmp/debian-install", "masked-preseed", "carryhash")
	variants := map[string]string{
		"carry_over": debianBinding("/dev/sda", "mirrors.example.com",
			"https://mirrors.example.com/linux", sha,
			"https://mirrors.example.com/initrd.gz", sha,
			"https://example.com/agent", sha,
			false, false, "/tmp/debian-install", "masked-preseed", "carryhash"),
		"kernel_url": debianBinding("/dev/sda", "mirrors.example.com",
			"https://evil.example.com/linux", sha,
			"https://mirrors.example.com/initrd.gz", sha,
			"https://example.com/agent", sha,
			true, false, "/tmp/debian-install", "masked-preseed", "carryhash"),
		"initrd_url": debianBinding("/dev/sda", "mirrors.example.com",
			"https://mirrors.example.com/linux", sha,
			"https://evil.example.com/initrd.gz", sha,
			"https://example.com/agent", sha,
			true, false, "/tmp/debian-install", "masked-preseed", "carryhash"),
		"agent_url": debianBinding("/dev/sda", "mirrors.example.com",
			"https://mirrors.example.com/linux", sha,
			"https://mirrors.example.com/initrd.gz", sha,
			"https://evil.example.com/agent", sha,
			true, false, "/tmp/debian-install", "masked-preseed", "carryhash"),
		"work_dir": debianBinding("/dev/sda", "mirrors.example.com",
			"https://mirrors.example.com/linux", sha,
			"https://mirrors.example.com/initrd.gz", sha,
			"https://example.com/agent", sha,
			true, false, "/other/debian-install", "masked-preseed", "carryhash"),
		"preseed": debianBinding("/dev/sda", "mirrors.example.com",
			"https://mirrors.example.com/linux", sha,
			"https://mirrors.example.com/initrd.gz", sha,
			"https://example.com/agent", sha,
			true, false, "/tmp/debian-install", "other-preseed", "carryhash"),
		"dry_run": debianBinding("/dev/sda", "mirrors.example.com",
			"https://mirrors.example.com/linux", sha,
			"https://mirrors.example.com/initrd.gz", sha,
			"https://example.com/agent", sha,
			true, true, "/tmp/debian-install", "masked-preseed", "carryhash"),
	}
	for name, v := range variants {
		if v == base {
			t.Errorf("binding 未覆盖 %s 变化", name)
		}
	}
	// 签名 URL 原文不进 binding（只进哈希）。
	if strings.Contains(base, "mirrors.example.com/linux") {
		t.Error("binding 泄露下载 URL 原文")
	}
}

func TestDebianBindingStableAcrossRandomPassword(t *testing.T) {
	// 同参数两次请求随机密码不同，但打码 preseed 哈希必须一致，
	// 否则客服按上次返回的 binding 推送确认永远对不上。
	opts := debianAgentOptions{CarryOver: true, Hostname: "family-nas-x", Token: "tok123"}
	p1 := maskPreseedPreview(buildDebianPreseed("mirrors.example.com", "nas", "PasswordAAAA1111", "/dev/sda", opts), "PasswordAAAA1111", "tok123")
	p2 := maskPreseedPreview(buildDebianPreseed("mirrors.example.com", "nas", "PasswordBBBB2222", "/dev/sda", opts), "PasswordBBBB2222", "tok123")
	if p1 != p2 {
		t.Error("打码 preseed 应与随机密码无关、保持稳定")
	}
}

func TestDebianInstallSingleFlightRejectsConcurrent(t *testing.T) {
	oldToken := token
	token = "0123456789abcdef0123456789abcdef"
	defer func() { token = oldToken }()
	setRemoteEnabled(true)

	// 预置一个已确认的 danger，验证被拒的并发请求不消费它。
	instructMu.Lock()
	instructID, instructDanger, instructBinding = 7, true, "debian|whatever"
	instructAcked, instructConsumed = true, false
	instructCreatedAt, instructAckedAt = time.Now(), time.Now()
	instructMu.Unlock()

	debianInstallMu.Lock()
	defer debianInstallMu.Unlock()
	req := httptest.NewRequest(http.MethodPost, "/install/debian", strings.NewReader(`{}`))
	req.Header.Set("X-Agent-Token", token)
	rec := httptest.NewRecorder()
	handleDebianInstall(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("并发安装应 409 拒绝，got %d body=%s", rec.Code, rec.Body.String())
	}
	instructMu.Lock()
	consumed := instructConsumed
	instructMu.Unlock()
	if consumed {
		t.Error("被单飞拒绝的请求不得消费 danger 确认")
	}
}

func TestExecKillsWholeProcessTree(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("windows Job Object 路径需实机验证")
	}
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", "-c",
		fmt.Sprintf("sleep 30 & echo $! > %s; wait", pidFile))
	cmd.WaitDelay = 5 * time.Second
	tree, err := startCmdTree(cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer tree.closeTree()
	var childPid int
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		if b, err := os.ReadFile(pidFile); err == nil {
			childPid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
			if childPid > 0 {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if childPid == 0 {
		t.Fatal("未拿到孙进程 pid")
	}
	cancel() // 模拟超时/暂停：应整树杀，不只杀 bash
	_ = cmd.Wait()
	child, _ := os.FindProcess(childPid)
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		if child == nil || child.Signal(syscall.Signal(0)) != nil {
			return // 孙进程已死
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Errorf("孙进程 %d 在取消后仍存活，进程树未杀干净", childPid)
}

func TestSingleInstanceFileLockExcludesSecond(t *testing.T) {
	p := filepath.Join(t.TempDir(), "agent.lock")
	f1, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f1.Close()
	locked, err := tryLockFile(f1)
	if err != nil || !locked {
		t.Fatalf("首个实例应拿到锁 locked=%v err=%v", locked, err)
	}
	f2, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f2.Close()
	locked, err = tryLockFile(f2)
	if err != nil || locked {
		t.Fatalf("第二个实例应被真锁拒绝 locked=%v err=%v", locked, err)
	}
	unlockFile(f1)
	locked, err = tryLockFile(f2)
	if err != nil || !locked {
		t.Fatalf("释放后应能拿到锁 locked=%v err=%v", locked, err)
	}
	unlockFile(f2)
}

func TestTokenOKLANRestriction(t *testing.T) {
	oldToken := token
	token = "0123456789abcdef0123456789abcdef"
	defer func() { token = oldToken }()

	mk := func(local, remote string, header bool, query bool) *http.Request {
		url := "/api/admin/config"
		if query {
			url += "?token=" + token
		}
		r := httptest.NewRequest(http.MethodPost, url, nil)
		r.RemoteAddr = remote
		if header {
			r.Header.Set("X-Agent-Token", token)
		}
		ctx := context.WithValue(r.Context(), http.LocalAddrContextKey,
			&net.TCPAddr{IP: net.ParseIP("192.168.1.2"), Port: mustPort(local)})
		return r.WithContext(ctx)
	}
	cases := []struct {
		name string
		req  *http.Request
		want bool
	}{
		{"LAN口私有来源", mk("8766", "192.168.1.9:5000", true, false), true},
		{"LAN口回环来源", mk("8766", "127.0.0.1:5000", true, false), true},
		{"LAN口公网来源拒绝", mk("8766", "8.8.8.8:5000", true, false), false},
		{"LAN备用口公网来源拒绝", mk("8768", "8.8.8.8:5000", true, false), false},
		{"tailnet口不受LAN限制", mk("8765", "100.64.0.9:5000", true, false), true},
		{"query令牌不认", mk("8766", "192.168.1.9:5000", false, true), false},
	}
	for _, c := range cases {
		if got := tokenOK(c.req); got != c.want {
			t.Errorf("%s: tokenOK=%v want %v", c.name, got, c.want)
		}
	}
}

func mustPort(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

func TestDiscoveryInfoMinimized(t *testing.T) {
	b, err := json.Marshal(buildDiscoveryInfo("nonce1"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, banned := range []string{`"version"`, `"os"`, `"arch"`, `"lan_ips"`, `"discovery_port"`} {
		if strings.Contains(s, banned) {
			t.Errorf("发现回复不应含 %s: %s", banned, s)
		}
	}
	for _, want := range []string{`"hostname"`, `"chat_port"`, `"configured"`, `"need_activation"`, `"nonce":"nonce1"`} {
		if !strings.Contains(s, want) {
			t.Errorf("发现回复应含 %s: %s", want, s)
		}
	}
}

func TestSafeDialRefusesNonPublic(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:8766", "192.168.1.1:80", "100.64.0.1:8765", "localhost:80"} {
		conn, err := safeDialContext(context.Background(), "tcp", addr)
		if err == nil {
			conn.Close()
			t.Errorf("safeDialContext 应拒绝拨 %s", addr)
		}
	}
}

func TestValidateDebianDownloadURL(t *testing.T) {
	for _, bad := range []string{
		"https://192.168.1.1/linux", "https://user:pass@example.com/linux",
		"https://example.com/linux#frag", "ftp://example.com/linux",
		"https://localhost/linux",
	} {
		if validateDebianDownloadURL(bad) == nil {
			t.Errorf("应拒绝 %s", bad)
		}
	}
	for _, ok := range []string{"https://mirrors.example.com/linux", "http://mirrors.example.com/linux"} {
		if err := validateDebianDownloadURL(ok); err != nil {
			t.Errorf("应放行 %s: %v", ok, err)
		}
	}
	if validateDownloadURL("https://user:pass@example.com/x.iso") == nil {
		t.Error("download URL 内嵌凭据应拒绝")
	}
}

func TestValidateDownloadDestSymlinkEscape(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("windows 建符号链接需特权")
	}
	exeDir := t.TempDir()
	outside := t.TempDir()
	exe := filepath.Join(exeDir, "agent")
	if err := os.Symlink(outside, filepath.Join(exeDir, "linkdir")); err != nil {
		t.Fatal(err)
	}
	if err := validateDownloadDest(filepath.Join(exeDir, "linkdir", "evil.iso"), exeDir, exe); err == nil {
		t.Error("经符号链接目录逃逸 exe 目录应拒绝")
	}
	victim := filepath.Join(outside, "victim")
	os.WriteFile(victim, []byte("x"), 0o600)
	if err := os.Symlink(victim, filepath.Join(exeDir, "evil.iso")); err != nil {
		t.Fatal(err)
	}
	if err := validateDownloadDest(filepath.Join(exeDir, "evil.iso"), exeDir, exe); err == nil {
		t.Error("dest 本身是符号链接应拒绝")
	}
	if err := validateDownloadDest(filepath.Join(exeDir, "sub", "ok.iso"), exeDir, exe); err != nil {
		t.Errorf("目录内正常路径应放行: %v", err)
	}
}

func TestCreatePartFileDoesNotFollowSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("windows 建符号链接需特权")
	}
	dir := t.TempDir()
	victim := filepath.Join(dir, "victim")
	os.WriteFile(victim, []byte("original"), 0o600)
	part := filepath.Join(dir, "x.iso.part")
	if err := os.Symlink(victim, part); err != nil {
		t.Fatal(err)
	}
	f, err := createPartFile(part)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("downloaded")
	f.Close()
	if b, _ := os.ReadFile(victim); string(b) != "original" {
		t.Errorf(".part 符号链接目标被跟随写入: %q", b)
	}
}

func TestSetupAttemptsTableBounded(t *testing.T) {
	discStateMu.Lock()
	oldCode, oldMap := setupCode, setupAttemptsByIP
	setupCode = "12345678"
	setupAttemptsByIP = map[string]*setupAttempt{}
	discStateMu.Unlock()
	defer func() {
		discStateMu.Lock()
		setupCode, setupAttemptsByIP = oldCode, oldMap
		discStateMu.Unlock()
	}()
	for i := 0; i < 1500; i++ {
		verifySetupCode("00000000", fmt.Sprintf("10.0.%d.%d", i/256, i%256))
	}
	discStateMu.Lock()
	n := len(setupAttemptsByIP)
	discStateMu.Unlock()
	if n > 1024 {
		t.Errorf("配置码尝试表应有界，got %d", n)
	}
	// 表满后管理员从新 IP 填对仍应通过（不因表满被拒）。
	if !verifySetupCode("12345678", "192.168.1.50") {
		t.Error("表满不应锁死管理员正确配置码")
	}
}

func TestRemoteContextAlreadyPaused(t *testing.T) {
	setRemoteEnabled(false)
	defer setRemoteEnabled(true)
	ctx, cancel := remoteContext(context.Background())
	defer cancel()
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("已暂停时 remoteContext 应立即取消")
	}
}

func TestCountingWriterGenGuard(t *testing.T) {
	setRemoteEnabled(true)
	downloadMu.Lock()
	oldSt, oldGen := downloadSt, downloadGen
	downloadSt = downloadState{State: "running", Downloaded: 111}
	downloadGen = 42
	downloadMu.Unlock()
	defer func() {
		downloadMu.Lock()
		downloadSt, downloadGen = oldSt, oldGen
		downloadMu.Unlock()
	}()
	cw := &countingWriter{w: &strings.Builder{}, total: 1000, gen: 41} // 旧代际
	cw.last = time.Now().Add(-time.Second)
	if _, err := cw.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	if st := downloadStatus(); st.Downloaded != 111 {
		t.Errorf("旧代际进度串写了新状态: %+v", st)
	}
}

func TestExecEnvStripsSecrets(t *testing.T) {
	t.Setenv("TS_AUTHKEY", "tskey-secret")
	t.Setenv("HC2_CODE", "HC2:secret")
	for _, kv := range execEnv() {
		if strings.HasPrefix(kv, "TS_AUTHKEY=") || strings.HasPrefix(kv, "HC2_CODE=") {
			t.Errorf("exec 环境不应含机密: %s", kv)
		}
	}
}

func TestDebianStateCopyIsolation(t *testing.T) {
	setDebianState(debianInstallState{State: "checking", Checks: map[string]bool{"uefi": true}})
	st := getDebianState()
	st.Checks["uefi"] = false
	if !getDebianState().Checks["uefi"] {
		t.Error("getDebianState 应返回副本，外部改动不得污染内部状态")
	}
	setDebianState(debianInstallState{State: "idle"})
}
