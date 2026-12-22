package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// 组网配置保存：管理员选项里填的 auth key（机密）和可选控制面地址
// 保存在本机状态目录 tailscale.json（0600），不上传、不回显明文。
// 注意现行交付保留构建注入（buildAuthKey 写死）：注入存在时启动与
// 重连都以注入机密为准，保存配置不会覆盖它（见 main.go）；无注入
// 的构建才以这里保存的客户自配机密为准。文案/状态须按
// effectiveConfigSource 如实区分，不得一概宣称客户自配生效。
// currentConfig 只返回保存配置、不混入注入机密：否则暂停开关等
// 保存路径会把注入机密写进 tailscale.json 落盘。
type tailscaleConfig struct {
	AuthKey      string `json:"auth_key,omitempty"`
	ControlURL   string `json:"control_url,omitempty"`
	RemoteAssist *bool  `json:"remote_assist,omitempty"` // 客服远程协助开关，nil=开
	// 通话 TURN（自建 coturn 等）：地址如 turn:host:3478 / turns:host:5349，
	// 多个逗号分隔。账号/密码只经鉴权后的 /api/calls/ice 下发给家庭成员，
	// 不回显到本地 UI。环境变量 SJJ_TURN_URLS/USERNAME/CREDENTIAL 优先。
	TurnURLs       string `json:"turn_urls,omitempty"`
	TurnUsername   string `json:"turn_username,omitempty"`
	TurnCredential string `json:"turn_credential,omitempty"`
}

var (
	cfgMu      sync.Mutex
	cfgDir     string
	cfgCurrent tailscaleConfig
	cfgModTime time.Time
	cfgHash    string
	// cfgSeenFile：本进程已见过 tailscale.json（或已成功保存过）。
	// 区分“首次运行还没有配置文件”（客服远程默认开，客户才能连上客服
	// 求助配置）和“配置文件存在过却损坏/被删/读不了”（fail closed，
	// 远程默认暂停，绝不能因文件损坏把客户已暂停的状态洗成开启）。
	cfgSeenFile bool
	// cfgFailClosed：当前正因配置损坏/缺失/不可读而强制暂停。同一份
	// 损坏内容只暂停一次（不反复取消下载/操作），客户在本地界面点
	// 恢复时 currentConfig 重读同一损坏文件也不会把恢复又顶回去；
	// 文件被修复为合法内容或本地保存成功后清除。
	cfgFailClosed       bool
	configReloadPending int32
	wipeTsnetPending    int32
)

func consumeWipeTsnetState() bool { return atomic.SwapInt32(&wipeTsnetPending, 0) == 1 }
func consumeConfigReload() bool   { return atomic.SwapInt32(&configReloadPending, 0) == 1 }
func triggerConfigReload() {
	atomic.StoreInt32(&configReloadPending, 1)
	closeActiveTsnetForReload()
}

// watchConfigFile 外部改 tailscale.json 后自动重读并重连，不必重启进程。
func watchConfigFile() {
	for {
		time.Sleep(5 * time.Second)
		old := peekConfig() // 不能用 currentConfig：它会先重读，old 就变成新值，变更永远检测不到
		if reloadTailscaleConfig() {
			now := peekConfig()
			if now.AuthKey != old.AuthKey || now.ControlURL != old.ControlURL {
				if buildAuthKey != "" && !flagPassed("authkey") && os.Getenv("TS_AUTHKEY") == "" {
					continue
				}
				triggerConfigReload()
			}
		}
	}
}

// failClosedLocked 配置损坏/缺失/不可读时强制暂停远程（fail closed）。
// 调用方须持有 cfgMu。已在 fail-closed 状态时不重复暂停，避免每次
// currentConfig 重读都反复取消正在跑的操作。
func failClosedLocked(reason string) bool {
	if cfgFailClosed {
		return false
	}
	cfgFailClosed = true
	log.Printf("tailscale.json %s, remote assist paused (fail closed)", reason)
	setRemoteEnabled(false)
	return true
}

func reloadTailscaleConfig() bool {
	cfgMu.Lock()
	defer cfgMu.Unlock()
	if cfgDir == "" {
		return false
	}
	b, err := os.ReadFile(configPath())
	if err != nil {
		if os.IsNotExist(err) && !cfgSeenFile {
			return false // 首次运行还没配置文件：保持可连客服，不暂停
		}
		// 配置存在过却被删/读不了：不能当首次运行放行，暂停。
		// 保留内存中最后一份合法配置，客户本地恢复/保存时不丢 auth key。
		return failClosedLocked("missing or unreadable")
	}
	cfgSeenFile = true
	sum := sha256.Sum256(b)
	h := hex.EncodeToString(sum[:])
	if h == cfgHash && !cfgFailClosed {
		return false // 内容没变（含同一份损坏内容，不重复暂停）
	}
	// 内容与上次相同但正处于 fail-closed（如文件被删/读不了后又原样
	// 恢复）：仍要重新解析并按文件内容恢复，不能卡在暂停里出不来。
	var c tailscaleConfig
	if json.Unmarshal(b, &c) != nil {
		cfgHash = h // 记住损坏内容哈希，去重；不采用部分解析出的字段
		return failClosedLocked("corrupt")
	}
	cfgCurrent = c
	cfgHash = h
	cfgFailClosed = false
	if st, err := os.Stat(configPath()); err == nil {
		cfgModTime = st.ModTime()
	}
	// 外部改 tailscale.json：暂停立即生效；但已暂停（含损坏
	// fail-closed）时外部把文件改成开启不恢复——恢复只能客户在
	// 本地 UI 明确操作，防客服/恶意程序靠改文件或重存配置洗掉暂停。
	if c.RemoteAssist != nil && !*c.RemoteAssist {
		setRemoteEnabled(false)
	} else if remoteIsEnabled() {
		setRemoteEnabled(true)
	} else {
		log.Printf("tailscale.json wants remote enabled but customer pause stands; resume only via local UI")
		// 文件与内存保持一致：把暂停写回内存配置，下次保存不洗掉。
		paused := false
		cfgCurrent.RemoteAssist = &paused
	}
	return true
}

func configPath() string { return filepath.Join(cfgDir, "tailscale.json") }

func loadTailscaleConfig(stateDir string) tailscaleConfig {
	cfgMu.Lock()
	defer cfgMu.Unlock()
	cfgDir = stateDir
	cfgCurrent = tailscaleConfig{}
	cfgHash = ""
	cfgSeenFile = false
	cfgFailClosed = false
	b, err := os.ReadFile(configPath())
	switch {
	case os.IsNotExist(err):
		// 首次无配置文件：保持可连客服（客户还没配组网，正需要客服）。
		setRemoteEnabled(true)
		return cfgCurrent
	case err != nil:
		cfgSeenFile = true
		failClosedLocked("unreadable")
		return cfgCurrent
	}
	cfgSeenFile = true
	sum := sha256.Sum256(b)
	cfgHash = hex.EncodeToString(sum[:])
	// 先解析到临时变量：损坏文件不能把部分字段（尤其 auth key）
	// 塞进当前配置，更不能因 RemoteAssist 解析不出来就默认开启。
	var c tailscaleConfig
	if json.Unmarshal(b, &c) != nil {
		failClosedLocked("corrupt")
		return cfgCurrent
	}
	cfgCurrent = c
	if st, err := os.Stat(configPath()); err == nil {
		cfgModTime = st.ModTime()
	}
	setRemoteEnabled(c.RemoteAssist == nil || *c.RemoteAssist)
	return cfgCurrent
}

// syncConfigDir fsync 目录本身，让 rename 产生的目录项落盘；只 fsync
// 文件不 fsync 目录，断电后 rename 仍可能丢失，暂停状态会回滚成旧的
// “开启”。Windows 不支持对目录句柄 FlushFileBuffers，跳过（文件本身
// 仍 fsync）。与 chat.go 的 syncDir 区别：这里错误要上报调用方，
// 暂停落盘失败不能假装成功。
func syncConfigDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	if err := d.Sync(); err != nil {
		d.Close()
		return err
	}
	return d.Close()
}

// saveTailscaleConfig 普通配置保存入口（管理员组网配置等）：当前
// 已暂停时拒绝恢复 remote——保存内容想开启也强制保持暂停落盘，
// 恢复只能走本地 UI 明确开关（saveTailscaleConfigLocal）。
func saveTailscaleConfig(c tailscaleConfig) error {
	if !remoteIsEnabled() && (c.RemoteAssist == nil || *c.RemoteAssist) {
		paused := false
		c.RemoteAssist = &paused
	}
	return saveTailscaleConfigLocal(c)
}

// saveTailscaleConfigLocal 本地 UI 明确暂停/恢复开关专用，可恢复。
func saveTailscaleConfigLocal(c tailscaleConfig) error {
	cfgMu.Lock()
	defer cfgMu.Unlock()
	if cfgDir == "" {
		return errors.New("config dir not ready")
	}
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	// 原子写 + 双 fsync：临时文件写完 fsync 再 rename，rename 后
	// fsync 目录。客户点暂停后立刻断电，重启读到的也必须是暂停。
	tmp := configPath() + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	// 临时文件若残留自旧版本且权限更宽，OpenFile 不会收紧，显式收紧
	// （里面有 auth key 机密）。
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, configPath()); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := syncConfigDir(cfgDir); err != nil {
		// rename 已生效但目录项未确认落盘：上报失败让调用方回滚/提示。
		// 不更新 cfgHash，下一次 reload 会读到新文件并按文件内容
		// 自愈内存状态，不会长期与磁盘不一致。
		return err
	}
	cfgCurrent = c
	cfgSeenFile = true
	cfgFailClosed = false
	sum := sha256.Sum256(b)
	cfgHash = hex.EncodeToString(sum[:])
	if st, err := os.Stat(configPath()); err == nil {
		cfgModTime = st.ModTime()
	}
	// 保存成功即以文件内容为准同步开关：修复损坏配置后保存的
	// remote_assist 立即生效，不留“文件已开启、内存还暂停”的不一致。
	setRemoteEnabled(c.RemoteAssist == nil || *c.RemoteAssist)
	return nil
}

// peekConfig 只读内存中的配置，不触发文件重读（watch 比较新旧时用）。
func peekConfig() tailscaleConfig {
	cfgMu.Lock()
	defer cfgMu.Unlock()
	return cfgCurrent
}

func currentConfig() tailscaleConfig {
	reloadTailscaleConfig()
	cfgMu.Lock()
	defer cfgMu.Unlock()
	return cfgCurrent
}

// configSourceOf 生效组网机密来源（纯函数）：构建注入优先于保存配置，
// 与 main 启动/重连的现行优先级一致（命令行/环境变量启动指定除外，
// UI 层无从得知，不在此宣称）。
func configSourceOf(buildKey, savedKey string) string {
	if buildKey != "" {
		return "build"
	}
	if savedKey != "" {
		return "saved"
	}
	return "none"
}

// effectiveConfigSource 当前生效来源："build"=构建内置机密，
// "saved"=管理员保存的机密，"none"=尚未配置。
func effectiveConfigSource() string {
	return configSourceOf(buildAuthKey, currentConfig().AuthKey)
}

// validateAuthKey 接受 Tailscale auth key（tskey-auth-...）
// 或旧 HC2 激活码（兼容已发客户）。不接受空/明显乱填。
func validateAuthKey(k string) bool {
	k = strings.Join(strings.Fields(strings.TrimSpace(k)), "")
	if strings.HasPrefix(k, "tskey-") {
		return len(k) >= 20
	}
	return parseHC2(k) != ""
}

// normalizeAuthInput 把手动输入统一成 (authKey, controlURL)：
// 接受 tskey- 机密原文或 HC2: 授权码（码里可带 controlURL，手填控制面优先）。
func normalizeAuthInput(input, control string) (string, string) {
	input = strings.Join(strings.Fields(strings.TrimSpace(input)), "")
	control = strings.TrimSpace(control)
	if strings.HasPrefix(input, "tskey-") {
		return input, control
	}
	k, cu := parseHC2Full(input)
	if control == "" {
		control = cu
	}
	return k, control
}

func validateControlURL(s string) bool {
	if s == "" {
		return true // 空 = Tailscale 官方控制面
	}
	u, err := url.Parse(s)
	return err == nil && u.Scheme == "https" && u.Host != ""
}

func maskKey(k string) string {
	if k == "" {
		return ""
	}
	if len(k) <= 12 {
		return "已保存"
	}
	return k[:10] + "…" + k[len(k)-4:]
}
