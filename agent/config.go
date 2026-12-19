package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// 客户自配组网：我们不提供 Tailscale 账号/网络。客户自己注册
// Tailscale（或自建 Headscale），在管理员选项里填自己的 auth key
// （机密）和可选控制面地址，保存在本机状态目录 tailscale.json（0600），
// 不上传、不回显明文。
type tailscaleConfig struct {
	AuthKey      string `json:"auth_key,omitempty"`
	ControlURL   string `json:"control_url,omitempty"`
	RemoteAssist *bool  `json:"remote_assist,omitempty"` // 客服远程协助开关，nil=开
}

var (
	cfgMu               sync.Mutex
	cfgDir              string
	cfgCurrent          tailscaleConfig
	cfgModTime          time.Time
	cfgHash             string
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
				triggerConfigReload()
			}
		}
	}
}
func reloadTailscaleConfig() bool {
	cfgMu.Lock()
	defer cfgMu.Unlock()
	if cfgDir == "" {
		return false
	}
	b, err := os.ReadFile(configPath())
	if err != nil {
		return false
	}
	sum := sha256.Sum256(b)
	h := hex.EncodeToString(sum[:])
	if h == cfgHash {
		return false
	}
	var c tailscaleConfig
	if json.Unmarshal(b, &c) != nil {
		return false
	}
	cfgCurrent = c
	cfgHash = h
	if st, err := os.Stat(configPath()); err == nil {
		cfgModTime = st.ModTime()
	}
	// 外部改 tailscale.json 里的 remote_assist 也要立即生效，
	// 不能只在启动 loadTailscaleConfig 时恢复一次。
	setRemoteEnabled(c.RemoteAssist == nil || *c.RemoteAssist)
	return true
}

func configPath() string { return filepath.Join(cfgDir, "tailscale.json") }

func loadTailscaleConfig(stateDir string) tailscaleConfig {
	cfgMu.Lock()
	defer cfgMu.Unlock()
	cfgDir = stateDir
	cfgCurrent = tailscaleConfig{}
	cfgHash = ""
	if b, err := os.ReadFile(configPath()); err == nil {
		sum := sha256.Sum256(b)
		cfgHash = hex.EncodeToString(sum[:])
		json.Unmarshal(b, &cfgCurrent)
		if st, err := os.Stat(configPath()); err == nil {
			cfgModTime = st.ModTime()
		}
	}
	if cfgCurrent.RemoteAssist != nil && !*cfgCurrent.RemoteAssist {
		setRemoteEnabled(false)
	}
	return cfgCurrent
}

func saveTailscaleConfig(c tailscaleConfig) error {
	cfgMu.Lock()
	defer cfgMu.Unlock()
	if cfgDir == "" {
		return errors.New("config dir not ready")
	}
	os.MkdirAll(cfgDir, 0o700)
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp := configPath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, configPath()); err != nil {
		return err
	}
	cfgCurrent = c
	sum := sha256.Sum256(b)
	cfgHash = hex.EncodeToString(sum[:])
	if st, err := os.Stat(configPath()); err == nil {
		cfgModTime = st.ModTime()
	}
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

// validateAuthKey 接受客户自己的 Tailscale auth key（tskey-auth-...）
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
