package main

import (
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
	cfgMu      sync.Mutex
	cfgDir     string
	cfgCurrent tailscaleConfig
)

func configPath() string { return filepath.Join(cfgDir, "tailscale.json") }

func loadTailscaleConfig(stateDir string) tailscaleConfig {
	cfgMu.Lock()
	defer cfgMu.Unlock()
	cfgDir = stateDir
	cfgCurrent = tailscaleConfig{}
	if b, err := os.ReadFile(configPath()); err == nil {
		json.Unmarshal(b, &cfgCurrent)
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
	return nil
}

func currentConfig() tailscaleConfig {
	cfgMu.Lock()
	defer cfgMu.Unlock()
	return cfgCurrent
}

// validateAuthKey 接受客户自己的 Tailscale auth key（tskey-auth-...）
// 或旧 HC2 激活码（兼容已发客户）。不接受空/明显乱填。
func validateAuthKey(k string) bool {
	k = strings.TrimSpace(k)
	if strings.HasPrefix(k, "tskey-") && len(k) >= 20 {
		return true
	}
	return parseHC2(k) != ""
}

// normalizeAuthInput 把输入统一成 (authKey, controlURL)。
func normalizeAuthInput(input, control string) (string, string) {
	input = strings.TrimSpace(input)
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
