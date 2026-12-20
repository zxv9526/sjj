package main

// 局域网发现 + 管理员下发的前置状态。
//
// 发现方式以 UDP 广播为主：管理员/家人手机向 255.255.255.255:8767
// （或子网广播地址）发魔数 "FAMILY_NAS_DISCOVER v1"（可带 nonce），
// agent 单播回复一份不含任何机密的 JSON（绝不含配对令牌 token、
// Tailscale auth key），手机据此拿到 hostname / chat_port / 是否已配置。
//
// 不引入新依赖、不用 mDNS：纯标准库手写 mDNS 应答要处理组播加入、
// DNS 报文编解码与多网卡应答，收益有限；广播在家庭路由器上足够。
// 若路由器开了 AP 隔离 / 广播被拦，广播与 mDNS 都会失效，此时靠
// 子网扫描兜底：对同网段逐个 IP 探测 TCP :8766 的 GET /api/discover
// （或 /health），返回同样的识别 JSON。两个入口共用 buildDiscoveryInfo。
//
// 管理员下发（chat.go 的 /api/admin/config）鉴权分两档：
//   - 带正确 X-Agent-Token：任意时候可改配置；
//   - 无令牌：仅当 agent 尚未配置 auth key、进程启动 2 小时内、
//     且来源为私有 IP（或本机回环）时，允许首次配置一次，
//     配置成功后窗口立即关闭。已配置过的机器永远不走无令牌通道。

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	discoveryServiceName = "family-nas"
	discoveryMagic       = "FAMILY_NAS_DISCOVER v1"
	chatLANPort          = 8766
	discoveryUDPPort     = 8767
	// 同机双 agent（如手机上 APK 内置 agent + Termux 后端）时后启动者
	// 抢不到标准端口，改用备用端口并在发现回复里如实广告实际端口，
	// 手机按广告端口连接即可连到选中的那台，不再互相顶掉/连错。
	chatLANFallbackPort      = 8768
	discoveryUDPFallbackPort = 8770

	// 请求包长上限：魔数 22 字节 + 可选 nonce，128 字节绰绰有余；
	// 超长包直接丢弃，避免被当放大/反射流量利用。
	maxDiscoveryRequestBytes = 128
	maxDiscoveryNonceLen     = 64

	// 限速防放大：回复（约 200+ 字节）比请求大，伪造源 IP 可被用来
	// 反射打第三方。只回单播 + 同 IP 每秒限次 + 全局限次三重限制。
	discoveryPerIPPerSec  = 5
	discoveryGlobalPerSec = 100

	// 无令牌首次配置窗口：进程启动后 2 小时内。
	firstConfigWindow = 2 * time.Hour
)

// agentStartTime 在包初始化时记录，近似进程启动时刻（main 之前毫秒级）。
var agentStartTime = time.Now()

var (
	discStateMu           sync.Mutex
	actualChatPort        int // 实际监听的聊天端口（8766 或备用 8768），0=尚未监听
	actualDiscoveryPort   int // 实际监听的发现端口（8767 或备用 8770），0=尚未监听
	discHostname          string
	discInitialConfigured bool // 启动时已有机密（文件/环境/激活文件/tsnet 状态）
	discFirstConfigUsed   bool // 无令牌首次配置已成功用过一次
	setupCode             string
	setupAttemptsByIP     = map[string]*setupAttempt{}
)

// initSetupCode 生成/读取首次配置码：只显示在小主机本地界面，局域网下发必须填写，防同网陌生人抢先配置。
func initSetupCode(stateDir string) string {
	discStateMu.Lock()
	defer discStateMu.Unlock()
	path := filepath.Join(stateDir, "setup-code.txt")
	if b, err := os.ReadFile(path); err == nil {
		if code := strings.TrimSpace(string(b)); len(code) == 8 && allDigits(code) {
			_ = os.Chmod(path, 0o600)
			setupCode = code
			return setupCode
		}
	}
	n, err := rand.Int(rand.Reader, big.NewInt(100000000))
	if err != nil {
		return ""
	}
	setupCode = fmt.Sprintf("%08d", n.Int64())
	_ = os.MkdirAll(stateDir, 0o700)
	_ = os.WriteFile(path, []byte(setupCode), 0o600)
	return setupCode
}
func currentSetupCode() string { discStateMu.Lock(); defer discStateMu.Unlock(); return setupCode }

// setupAttempt 按来源 IP 记首次配置码失败次数：同网陌生人乱试只能锁自己，
// 不能把管理员一起锁死（旧版全局计数错 5 次全员锁定）。
type setupAttempt struct {
	count       int
	lockedUntil time.Time
	lastSeen    time.Time
}

const (
	setupMaxAttempts = 5
	setupLockout     = 5 * time.Minute
)

func verifySetupCode(code, srcIP string) bool {
	discStateMu.Lock()
	defer discStateMu.Unlock()
	if setupCode == "" {
		return false
	}
	now := time.Now()
	att := setupAttemptsByIP[srcIP]
	if att != nil && !att.lockedUntil.IsZero() {
		if now.Before(att.lockedUntil) {
			return false // 锁定期内即使填对也拒绝，防在线爆破
		}
		delete(setupAttemptsByIP, srcIP) // 锁定过期，清零重新计
		att = nil
	}
	if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(code)), []byte(setupCode)) == 1 {
		delete(setupAttemptsByIP, srcIP)
		return true
	}
	if att == nil {
		// 防多源 IP 撑爆内存：先清过期锁定与久未尝试项，仍超上限
		// 就淘汰最旧的未锁定项。绝不因表满拒绝新来源的校验，
		// 否则攻击者刷满表即可把管理员锁在门外。
		if len(setupAttemptsByIP) >= 1024 {
			for ip, a := range setupAttemptsByIP {
				if (!a.lockedUntil.IsZero() && now.After(a.lockedUntil)) ||
					now.Sub(a.lastSeen) > setupLockout {
					delete(setupAttemptsByIP, ip)
				}
			}
		}
		for len(setupAttemptsByIP) >= 1024 {
			oldestIP, oldest := "", time.Time{}
			for ip, a := range setupAttemptsByIP {
				if !a.lockedUntil.IsZero() && now.Before(a.lockedUntil) {
					continue // 锁定中的不淘汰，防借淘汰绕过锁定
				}
				if oldestIP == "" || a.lastSeen.Before(oldest) {
					oldestIP, oldest = ip, a.lastSeen
				}
			}
			if oldestIP == "" {
				break
			}
			delete(setupAttemptsByIP, oldestIP)
		}
		att = &setupAttempt{}
		setupAttemptsByIP[srcIP] = att
	}
	att.lastSeen = now
	att.count++
	if att.count >= setupMaxAttempts {
		att.lockedUntil = now.Add(setupLockout)
	}
	return false
}

// noteInitialConfigured 由 main 在暴露局域网接口前调用：auth key 可能来自
// 环境变量/命令行/激活文件而不落在 tailscale.json 里，只看配置文件会把
// 已配置的机器误判为可无令牌首次配置，必须把启动时的真实状态记下来。
func noteInitialConfigured(configured bool) {
	discStateMu.Lock()
	discInitialConfigured = configured
	discStateMu.Unlock()
}

// agentConfigured 判断 agent 是否已经有组网机密（任一来源）。
func agentConfigured() bool {
	if currentConfig().AuthKey != "" {
		return true
	}
	discStateMu.Lock()
	defer discStateMu.Unlock()
	return discInitialConfigured || discFirstConfigUsed
}

func markFirstConfigUsed() {
	discStateMu.Lock()
	discFirstConfigUsed = true
	discStateMu.Unlock()
}

func firstConfigUsed() bool {
	discStateMu.Lock()
	defer discStateMu.Unlock()
	return discFirstConfigUsed
}

func discoveryHostname() string {
	discStateMu.Lock()
	h := discHostname
	discStateMu.Unlock()
	if h != "" {
		return h
	}
	if h = snapshotUI().Hostname; h != "" {
		return h
	}
	h, _ = os.Hostname()
	return h
}

// discoveryInfo 是发现回复的全部字段：只有识别信息，绝不含 token/authkey。
// 无鉴权接口最小化：UDP 发现与 /api/discover 只回 Android 实际需要的
// service/hostname/chat_port/configured/need_activation/nonce；
// version/os/arch/discovery_port/lan_ips 不进发现 JSON（版本与系统
// 信息是给攻击者的指纹、lan_ips 泄露全部网卡地址），字段保留仅供
// chat.go 的局域网 /health 显式组装（该口收紧需 chat.go 配合）。
type discoveryInfo struct {
	Service        string   `json:"service"`
	Version        string   `json:"-"`
	Hostname       string   `json:"hostname"`
	OS             string   `json:"-"`
	Arch           string   `json:"-"`
	ChatPort       int      `json:"chat_port"`
	DiscoveryPort  int      `json:"-"`
	Configured     bool     `json:"configured"`
	NeedActivation bool     `json:"need_activation"`
	LANIPs         []string `json:"-"`
	Nonce          string   `json:"nonce,omitempty"`
	// 身份公钥/指纹/签名：手机验签认同一台，不只看 hostname。
	IdentityPubkey      string `json:"identity_pubkey,omitempty"`
	IdentityFingerprint string `json:"identity_fingerprint,omitempty"`
	IdentitySig         string `json:"identity_sig,omitempty"`
	CurrentSystem       string `json:"current_system,omitempty"`
}

func setActualChatPort(p int) {
	discStateMu.Lock()
	actualChatPort = p
	discStateMu.Unlock()
}

func setActualDiscoveryPort(p int) {
	discStateMu.Lock()
	actualDiscoveryPort = p
	discStateMu.Unlock()
}

// currentChatPort 返回实际监听端口；尚未监听成功时报标准端口，
// 手机连不上会重试发现，不会把备用端口误报成标准端口连错同机另一台。
func currentChatPort() int {
	discStateMu.Lock()
	defer discStateMu.Unlock()
	if actualChatPort != 0 {
		return actualChatPort
	}
	return chatLANPort
}

func currentDiscoveryPort() int {
	discStateMu.Lock()
	defer discStateMu.Unlock()
	if actualDiscoveryPort != 0 {
		return actualDiscoveryPort
	}
	return discoveryUDPPort
}

func buildDiscoveryInfo(nonce string) discoveryInfo {
	configured := agentConfigured()
	// 签名字段先取定再组装：签名 payload 与回复字段必须同源，
	// 不能签一套、回另一套（hostname/端口在两次调用间变化时
	// 手机验签必失败）。
	hostname := discoveryHostname()
	chatPort := currentChatPort()
	curSys := currentSystem()
	return discoveryInfo{
		Service:             discoveryServiceName,
		Version:             displayVersion(),
		Hostname:            hostname,
		OS:                  runtime.GOOS,
		Arch:                runtime.GOARCH,
		ChatPort:            chatPort,
		DiscoveryPort:       currentDiscoveryPort(),
		Configured:          configured,
		NeedActivation:      !configured,
		LANIPs:              cachedLANIPs(),
		Nonce:               nonce,
		IdentityPubkey:      identityPublicKeyB64(),
		IdentityFingerprint: identityFingerprint(),
		IdentitySig:         signIdentity(nonce, hostname, chatPort, configured, curSys),
		CurrentSystem:       curSys,
	}
}

// lanIPs 列本机私有 IPv4（10/8、172.16/12、192.168/16）。
// 不含回环、链路本地与 100.64/10（Tailscale CGNAT 段不是局域网地址，
// IsPrivate 本就不含它），避免把组网地址当局域网地址报出去。
func lanIPs() []string {
	out := []string{}
	seen := map[string]bool{}
	ifaces, err := net.Interfaces()
	if err != nil {
		return out
	}
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			var ip net.IP
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			ip4 := ip.To4()
			if ip4 == nil || !isPrivateSourceIP(ip4) {
				continue
			}
			s := ip4.String()
			if !seen[s] {
				seen[s] = true
				out = append(out, s)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return string(net.ParseIP(out[i]).To4()) < string(net.ParseIP(out[j]).To4())
	})
	return out
}

var (
	lanIPsMu    sync.Mutex
	lanIPsCache []string
	lanIPsAt    time.Time
)

// cachedLANIPs 缓存网卡枚举结果 15 秒：发现请求可达每秒上百次，
// 每次枚举网卡既慢又无必要；IP 变化后最多 15 秒刷新。
func cachedLANIPs() []string {
	lanIPsMu.Lock()
	defer lanIPsMu.Unlock()
	if lanIPsCache == nil || time.Since(lanIPsAt) > 15*time.Second {
		lanIPsCache = lanIPs()
		lanIPsAt = time.Now()
	}
	// 返回副本，调用方改动不污染缓存。
	return append([]string{}, lanIPsCache...)
}

// parseDiscoveryRequest 解析发现请求：魔数本身，或魔数 + 空格 + nonce
// （nonce 也可写成 nonce=xxx）。nonce 只允许 [A-Za-z0-9_-]{1,64}，
// 会原样回显在回复里供发送方对号，其余格式一律丢弃。
func parseDiscoveryRequest(b []byte) (nonce string, ok bool) {
	if len(b) == 0 || len(b) > maxDiscoveryRequestBytes {
		return "", false
	}
	s := strings.TrimSpace(string(b))
	if s == discoveryMagic {
		return "", true
	}
	rest, found := strings.CutPrefix(s, discoveryMagic+" ")
	if !found {
		return "", false
	}
	nonce = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(rest), "nonce="))
	if nonce == "" || len(nonce) > maxDiscoveryNonceLen {
		return "", false
	}
	for _, c := range nonce {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' ||
			c >= '0' && c <= '9' || c == '-' || c == '_') {
			return "", false
		}
	}
	return nonce, true
}

// ---------- 限速（固定 1 秒窗口） ----------

type rateWindow struct {
	start time.Time
	count int
}

func (w *rateWindow) allow(now time.Time, limit int) bool {
	if now.Sub(w.start) >= time.Second {
		w.start, w.count = now, 0
	}
	if w.count >= limit {
		return false
	}
	w.count++
	return true
}

type discoveryRateLimiter struct {
	mu     sync.Mutex
	perIP  map[string]*rateWindow
	global rateWindow
}

func newDiscoveryRateLimiter() *discoveryRateLimiter {
	return &discoveryRateLimiter{perIP: map[string]*rateWindow{}}
}

func (l *discoveryRateLimiter) allow(ip string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	// 防伪造源 IP 把 map 撑爆：过大时先清过期窗口，仍过大则拒绝新 IP。
	if len(l.perIP) > 4096 {
		for k, w := range l.perIP {
			if now.Sub(w.start) >= time.Second {
				delete(l.perIP, k)
			}
		}
	}
	w, exists := l.perIP[ip]
	if !exists {
		if len(l.perIP) > 8192 {
			return false
		}
		w = &rateWindow{}
		l.perIP[ip] = w
	}
	if !w.allow(now, discoveryPerIPPerSec) {
		return false
	}
	return l.global.allow(now, discoveryGlobalPerSec)
}

// HTTP 发现/健康限速：/api/discover、局域网 /health、tailnet
// /health 都是无鉴权或弱鉴权识别口，与 UDP 发现共用同一套
// 固定窗口限速逻辑（同 IP 每秒 discoveryPerIPPerSec、全局每秒
// discoveryGlobalPerSec），独立实例互不挤占：UDP 洪泛不锁死
// HTTP 探活，反之亦然。超限回 429，不回识别信息。
var httpDiscoveryLimiter = newDiscoveryRateLimiter()

func httpDiscoveryRateOK(r *http.Request) bool {
	ip := remoteAddrIP(r.RemoteAddr)
	key := r.RemoteAddr
	if ip != nil {
		key = ip.String()
	}
	return httpDiscoveryLimiter.allow(key, time.Now())
}

// ---------- UDP 广播发现服务 ----------

var discoveryOnce sync.Once

// startDiscovery 启动 UDP :8767 广播发现。监听失败只记日志不阻塞主流程
// （端口被占时仍可靠子网扫描 /api/discover 兜底）。
func startDiscovery(hostname string) {
	discoveryOnce.Do(func() {
		discStateMu.Lock()
		discHostname = hostname
		discStateMu.Unlock()
		var conn *net.UDPConn
		port := discoveryUDPPort
		for {
			var err error
			// 先标准端口，被同机另一台 agent 占了就用备用端口，
			// 两台都能被广播发现（手机向两个端口都发广播）。
			for _, p := range []int{discoveryUDPPort, discoveryUDPFallbackPort} {
				conn, err = net.ListenUDP("udp4", &net.UDPAddr{Port: p})
				if err == nil {
					port = p
					break
				}
			}
			if err == nil {
				break
			}
			log.Printf("discovery listen udp :%d/:%d failed: %v (retry in 10s)",
				discoveryUDPPort, discoveryUDPFallbackPort, err)
			time.Sleep(10 * time.Second)
		}
		setActualDiscoveryPort(port)
		_ = conn.SetReadBuffer(64 << 10)
		log.Printf("discovery listening on udp :%d", port)
		go serveDiscovery(conn)
	})
}

func serveDiscovery(conn *net.UDPConn) {
	limiter := newDiscoveryRateLimiter()
	buf := make([]byte, 512) // 大于请求上限，用于识别并丢弃超长包
	consecutiveErrs := 0
	for {
		n, src, err := conn.ReadFromUDP(buf)
		if err != nil {
			// Windows 上向已关闭端口回包后，下一次读可能报
			// WSAECONNRESET，这类瞬时错误不能让发现服务退出。
			consecutiveErrs++
			if consecutiveErrs > 100 {
				log.Printf("discovery serve stopped: %v", err)
				return
			}
			time.Sleep(10 * time.Millisecond)
			continue
		}
		consecutiveErrs = 0
		if src == nil || src.IP == nil || src.Port == 0 ||
			src.IP.IsMulticast() || src.IP.IsUnspecified() ||
			src.IP.Equal(net.IPv4bcast) {
			continue
		}
		// 只回局域网私有/回环来源：发现口若被端口转发或主机有公网
		// IP，不向公网来源回识别信息，也不做反射放大跳板。
		// Android 局域网广播与同机回环都是私有/回环，不受影响。
		if !isPrivateSourceIP(src.IP) {
			continue
		}
		nonce, ok := parseDiscoveryRequest(buf[:n])
		if !ok {
			continue
		}
		if !limiter.allow(src.IP.String(), time.Now()) {
			continue
		}
		reply, err := json.Marshal(buildDiscoveryInfo(nonce))
		if err != nil {
			continue
		}
		// 只单播回请求方，绝不广播回复（防放大、也避免全网段收到）。
		_, _ = conn.WriteToUDP(reply, src)
	}
}

// ---------- 无令牌首次配置窗口 ----------

// isPrivateSourceIP 判断来源是否为局域网私有 IP；本机回环一并放行
// （本机进程本就能访问 127.0.0.1:18080 本地管理员页，不构成新增暴露）。
// 100.64/10（Tailscale）不算私有，组网对端无令牌不能首次配置。
func isPrivateSourceIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	// 显式 RFC1918 + IPv6 ULA；net.IP.IsPrivate 含 100.64/10 CGNAT（Tailscale），必须排除。
	for _, cidr := range []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "fc00::/7"} {
		_, n, _ := net.ParseCIDR(cidr)
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// remoteAddrIP 从 RemoteAddr 取来源 IP。只认 TCP 连接的真实对端，
// 不看 X-Forwarded-For 等转发头，防伪造私有来源。
func remoteAddrIP(remoteAddr string) net.IP {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	return net.ParseIP(strings.Trim(host, "[]"))
}

// firstConfigAllowed 是无令牌首次配置的全部条件（纯函数，便于测试）：
// 未配置、未用过、进程启动 2 小时内、来源为私有 IP，缺一不可。
func firstConfigAllowed(now, start time.Time, configured, used bool, ip net.IP) bool {
	if configured || used {
		return false
	}
	if now.Before(start) || !now.Before(start.Add(firstConfigWindow)) {
		return false
	}
	return isPrivateSourceIP(ip)
}
