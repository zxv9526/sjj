package main

// 小主机身份密钥（ECDSA P-256，旧 Android 也能验签）：双地址同机
// 验证不能只靠 hostname 字符串（局域网里任何机器都能仿冒同名
// hostname 骗手机把令牌发过去）。agent 在状态目录持久化身份私钥
// （0600，PKCS8 base64），/api/discover 回公钥（未压缩点）与指纹；
// 手机带随机 nonce 请求时回签名，手机验签通过才认同一台。
// 仿冒者能抄 hostname/公钥，但没有私钥签不出新 nonce 的签名。
// 私钥只进状态目录与备份（agent-state），绝不进发现回复/日志。
//
// fail-closed：identity.key 已存在但损坏/不可读/非 P-256 时绝不
// 静默生成新钥（那等于换身份，手机要么误认新钥、要么把真机器
// 当仿冒者，且损坏原因被掩盖）。此时身份整体不可用：发现回复
// 不带公钥/指纹/签名，手机验签无从通过、拒绝认机；本地界面/
// 状态接口报 identity_ok=false，须人工检查/移除损坏文件后重启
// 才生成新钥（换钥是显式人工动作，不是静默发生）。

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

var (
	identityMu     sync.Mutex
	identityKey    *ecdsa.PrivateKey
	identityBroken bool   // identity.key 存在但不可用：fail-closed，不换钥
	identityErrMsg string // 本地诊断用（不含密钥材料）
)

// parseIdentityKey 解析持久化身份私钥并校验曲线：只认 P-256，
// 其它曲线/损坏编码一律视为损坏（fail-closed）。
func parseIdentityKey(b []byte) (*ecdsa.PrivateKey, error) {
	der, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(b)))
	if err != nil {
		return nil, fmt.Errorf("identity.key 不是合法 base64")
	}
	k, err := x509.ParseECPrivateKey(der)
	if err != nil {
		return nil, fmt.Errorf("identity.key 解析失败")
	}
	if k.Curve != elliptic.P256() || k.D == nil || k.X == nil || k.Y == nil ||
		!elliptic.P256().IsOnCurve(k.X, k.Y) {
		return nil, fmt.Errorf("identity.key 不是合法 P-256 密钥")
	}
	return k, nil
}

// identityPrivateKey 懒加载/生成身份私钥。返回 nil 表示身份不可用
// （损坏 fail-closed），调用方不得回退到无签名认机。
// 状态目录未知时生成临时密钥（进程内稳定、重启变化）：手机会因
// 指纹变化拒绝备用地址，fail-closed，不会误认；生产路径 cfgDir
// 就绪后走持久化文件。cfgDir 已知但落盘失败同样 fail-closed，
// 不用临时钥冒充持久身份（重启即换指纹且无从察觉）。
func identityPrivateKey() *ecdsa.PrivateKey {
	identityMu.Lock()
	defer identityMu.Unlock()
	if identityKey != nil {
		return identityKey
	}
	if identityBroken {
		return nil
	}
	breakIdentity := func(msg string) *ecdsa.PrivateKey {
		identityBroken = true
		identityErrMsg = msg
		log.Printf("identity key unavailable (fail closed, not generating a new key): %s", msg)
		return nil
	}
	if cfgDir != "" {
		path := filepath.Join(cfgDir, "identity.key")
		b, err := os.ReadFile(path)
		switch {
		case err == nil:
			k, perr := parseIdentityKey(b)
			if perr != nil {
				return breakIdentity(perr.Error() + "；请人工检查状态目录 identity.key，确认后移除该文件并重启才会生成新身份")
			}
			_ = os.Chmod(path, 0o600)
			identityKey = k
			return k
		case !os.IsNotExist(err):
			return breakIdentity("identity.key 存在但不可读；请人工检查状态目录权限")
		}
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return breakIdentity("身份密钥生成失败")
		}
		der, derr := x509.MarshalECPrivateKey(key)
		if derr != nil {
			return breakIdentity("身份密钥编码失败")
		}
		if err := os.MkdirAll(cfgDir, 0o700); err != nil {
			return breakIdentity("状态目录不可写，身份密钥无法持久化")
		}
		// O_EXCL 防并发/预置：已存在则读回，避免两把钥匙打架；
		// 读回损坏同样 fail-closed，不覆盖、不换钥。
		f, ferr := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if ferr != nil {
			if b, rerr := os.ReadFile(path); rerr == nil {
				if k, perr := parseIdentityKey(b); perr == nil {
					_ = os.Chmod(path, 0o600)
					identityKey = k
					return k
				}
			}
			return breakIdentity("identity.key 已存在但不可用；请人工检查状态目录")
		}
		if _, werr := f.WriteString(base64.StdEncoding.EncodeToString(der)); werr != nil {
			_ = f.Close()
			_ = os.Remove(path) // 半截文件不能留：下次启动会被判损坏锁死
			return breakIdentity("identity.key 写入失败")
		}
		_ = f.Sync()
		_ = f.Close()
		identityKey = key
		return key
	}
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	identityKey = key
	return key
}

// identityOK 身份是否可用（本地状态接口诊断用）。
func identityOK() bool { return identityPrivateKey() != nil }

func identityPublicKeyBytes() []byte {
	k := identityPrivateKey()
	if k == nil {
		return nil
	}
	pub := &k.PublicKey
	return elliptic.Marshal(elliptic.P256(), pub.X, pub.Y)
}

func identityPublicKeyB64() string {
	b := identityPublicKeyBytes()
	if len(b) == 0 {
		return ""
	}
	return base64.StdEncoding.EncodeToString(b)
}

func identityFingerprint() string {
	b := identityPublicKeyBytes()
	if len(b) == 0 {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// signIdentity 对手机随机 nonce 签名，payload 固定格式：
// nonce|hostname|chat_port|configured|current_system
// （configured 为 true/false）。把发现回复里手机据以决策的字段
// 全绑进签名：仿冒者抄公钥/hostname 也改不了 chat_port（骗手机
// 连错端口）、configured（骗走首次配置）与 current_system
// （双系统切换判错当前系统），改任一字段验签即失败。APK 端按
// 同一格式拼 payload 验签，两端必须同步改。
// 身份损坏时返回空签名：手机必须把无签名当验签失败拒绝认机，
// 后端绝不用新钥/空钥签出能通过的签名。
func signIdentity(nonce, hostname string, chatPort int, configured bool, currentSystem string) string {
	if nonce == "" || len(nonce) > 128 {
		return ""
	}
	k := identityPrivateKey()
	if k == nil {
		return ""
	}
	msg := []byte(fmt.Sprintf("%s|%s|%d|%t|%s",
		nonce, hostname, chatPort, configured, currentSystem))
	digest := sha256.Sum256(msg)
	sig, err := ecdsa.SignASN1(rand.Reader, k, digest[:])
	if err != nil {
		return ""
	}
	return base64.StdEncoding.EncodeToString(sig)
}
