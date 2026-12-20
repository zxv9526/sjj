package main

// 小主机身份密钥（ECDSA P-256，旧 Android 也能验签）：双地址同机
// 验证不能只靠 hostname 字符串（局域网里任何机器都能仿冒同名
// hostname 骗手机把令牌发过去）。agent 在状态目录持久化身份私钥
// （0600，PKCS8 base64），/api/discover 回公钥（未压缩点）与指纹；
// 手机带随机 nonce 请求时回签名，手机验签通过才认同一台。
// 仿冒者能抄 hostname/公钥，但没有私钥签不出新 nonce 的签名。
// 私钥只进状态目录与备份（agent-state），绝不进发现回复/日志。

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

var (
	identityMu  sync.Mutex
	identityKey *ecdsa.PrivateKey
)

// identityPrivateKey 懒加载/生成身份私钥。状态目录未知时生成临时
// 密钥（进程内稳定、重启变化）：手机会因指纹变化拒绝备用地址，
// fail-closed，不会误认；生产路径 cfgDir 就绪后走持久化文件。
func identityPrivateKey() *ecdsa.PrivateKey {
	identityMu.Lock()
	defer identityMu.Unlock()
	if identityKey != nil {
		return identityKey
	}
	load := func(path string) *ecdsa.PrivateKey {
		b, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		der, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(b)))
		if err != nil {
			return nil
		}
		k, err := x509.ParseECPrivateKey(der)
		if err != nil {
			return nil
		}
		_ = os.Chmod(path, 0o600)
		return k
	}
	if cfgDir != "" {
		path := filepath.Join(cfgDir, "identity.key")
		if k := load(path); k != nil {
			identityKey = k
			return k
		}
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err == nil {
			if der, derr := x509.MarshalECPrivateKey(key); derr == nil {
				_ = os.MkdirAll(cfgDir, 0o700)
				// O_EXCL 防并发/预置：已存在则读回，避免两把钥匙打架。
				f, ferr := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
				if ferr == nil {
					_, _ = f.WriteString(base64.StdEncoding.EncodeToString(der))
					_ = f.Sync()
					_ = f.Close()
					identityKey = key
					return key
				}
				if k := load(path); k != nil {
					identityKey = k
					return k
				}
			}
			identityKey = key
			return key
		}
	}
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	identityKey = key
	return key
}

func identityPublicKeyBytes() []byte {
	pub := &identityPrivateKey().PublicKey
	return elliptic.Marshal(elliptic.P256(), pub.X, pub.Y)
}

func identityPublicKeyB64() string {
	return base64.StdEncoding.EncodeToString(identityPublicKeyBytes())
}

func identityFingerprint() string {
	sum := sha256.Sum256(identityPublicKeyBytes())
	return hex.EncodeToString(sum[:])
}

// signIdentity 对手机随机 nonce 签名，payload 固定格式：
// nonce|hostname|chat_port|configured|current_system
// （configured 为 true/false）。把发现回复里手机据以决策的字段
// 全绑进签名：仿冒者抄公钥/hostname 也改不了 chat_port（骗手机
// 连错端口）、configured（骗走首次配置）与 current_system
// （双系统切换判错当前系统），改任一字段验签即失败。APK 端按
// 同一格式拼 payload 验签，两端必须同步改。
func signIdentity(nonce, hostname string, chatPort int, configured bool, currentSystem string) string {
	if nonce == "" || len(nonce) > 128 {
		return ""
	}
	msg := []byte(fmt.Sprintf("%s|%s|%d|%t|%s",
		nonce, hostname, chatPort, configured, currentSystem))
	digest := sha256.Sum256(msg)
	sig, err := ecdsa.SignASN1(rand.Reader, identityPrivateKey(), digest[:])
	if err != nil {
		return ""
	}
	return base64.StdEncoding.EncodeToString(sig)
}
