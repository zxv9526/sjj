package main

// 本地 tailnet 代理：tsnet 是用户态组网，手机系统流量不会自动走它。
// APK 连组网对端（100.x / *.ts.net）时把 HTTP 请求发到本机代理端口
// （UI 端口+1，APK 为 127.0.0.1:18091），由 agent 用 tsnet.Dial 转发。
// 只监听回环，局域网/外网碰不到。回环不等于可信：本机其他 App 也能
// 连这个端口借用本机组网身份，所以转发面收紧到 APK 实际需要的
// 对端 :8765 聊天/文件/成员/健康与双系统切换链路路径（APK 本就
// 把组网端口纠正为 8765），/exec 等远程控制路径与对端其他端口
// 一律不转发；暂停远程
// 控制时成员令牌的聊天/文件照常，配对令牌与管理写操作拒绝，与
// authz.go 的暂停语义一致。代理不新增令牌校验（APK 探活/加入前
// 无令牌也要能走），对端接口自身的鉴权不变。

import (
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

type peerInfo struct {
	Hostname string   `json:"hostname"`
	DNSName  string   `json:"dns_name"`
	IPs      []string `json:"ips"`
	Online   bool     `json:"online"`
}

var (
	peersMu sync.Mutex
	peers   []peerInfo
	selfIPs []string
)

func setPeers(p []peerInfo, self []string) {
	peersMu.Lock()
	peers, selfIPs = p, self
	peersMu.Unlock()
}

func getPeers() ([]peerInfo, []string) {
	peersMu.Lock()
	defer peersMu.Unlock()
	return peers, selfIPs
}

// refreshPeers 从 tsnet LocalClient 拉对端列表，供 APK 自动选小主机。
var lastPeerRefresh time.Time

func refreshPeers() {
	peersMu.Lock()
	if time.Since(lastPeerRefresh) < 5*time.Second {
		peersMu.Unlock()
		return
	}
	lastPeerRefresh = time.Now()
	peersMu.Unlock()
	tsSrvMu.Lock()
	srv := activeTsSrv
	tsSrvMu.Unlock()
	if srv == nil {
		return
	}
	lc, err := srv.LocalClient()
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := lc.Status(ctx)
	if err != nil {
		return
	}
	var list []peerInfo
	for _, p := range st.Peer {
		if p == nil {
			continue
		}
		ips := []string{}
		for _, ip := range p.TailscaleIPs {
			ips = append(ips, ip.String())
		}
		list = append(list, peerInfo{
			Hostname: p.HostName,
			DNSName:  strings.TrimSuffix(p.DNSName, "."),
			IPs:      ips,
			Online:   p.Online,
		})
	}
	self := []string{}
	if st.Self != nil {
		for _, ip := range st.Self.TailscaleIPs {
			self = append(self, ip.String())
		}
	}
	setPeers(list, self)
}

func proxyPort() string {
	n, err := strconv.Atoi(uiPort)
	if err != nil {
		return "18091"
	}
	return strconv.Itoa(n + 1)
}

func isTailnetHost(host string) bool {
	host = strings.ToLower(strings.Trim(host, "[]"))
	if host == "" || host == "localhost" {
		return false // 单标签不等于 MagicDNS：localhost 等本机名绝不转发
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			return ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127 // 100.64/10
		}
		_, ula, _ := net.ParseCIDR("fd7a:115c:a1e0::/48") // Tailscale IPv6 ULA
		return ula.Contains(ip)
	}
	if strings.HasSuffix(host, ".ts.net") {
		return validDNSName(host)
	}
	// MagicDNS 短名：单个合法 DNS 标签（字母/数字/连字符，不以连字符起止）。
	return !strings.Contains(host, ".") && validDNSName(host)
}

func validDNSName(host string) bool {
	if len(host) == 0 || len(host) > 253 {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 ||
			label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

// proxyPathAllowed 代理只转发 APK 实际走组网的路径：健康探活、
// 聊天/成员/媒体/文件/通话信令，以及 APK 组网长按切换链路（查当前系统
// /system/status、推 danger 确认 /phone/instruct、查确认
// /phone/instruct/status、执行切换 /system/switch；这些路径在
// 对端 tailnet :8765 与局域网 :8766 均已注册）。/exec、/detect、
// /install、/download 等远程控制路径不经本机代理（客服直连
// 对端 8765 并带配对令牌，不受影响）。
// /api/admin/config 已移除：它只注册在局域网 :8766，tailnet
// :8765 根本没有该路由，经代理转发到对端 8765 是死路径（404）；
// 管理员下发只走局域网直连，不走组网代理。
func proxyPathAllowed(path string) bool {
	switch path {
	case "/health", "/api/discover", "/api/messages", "/api/members",
		"/api/media", "/api/files", "/api/calls",
		"/system/status", "/system/switch",
		"/system/windows/optimize", "/system/windows/optimize/rollback",
		"/system/windows/optimize/status",
		"/phone/instruct", "/phone/instruct/status":
		return true
	}
	return strings.HasPrefix(path, "/api/media/") ||
		strings.HasPrefix(path, "/api/files/") ||
		strings.HasPrefix(path, "/api/calls/")
}

// proxyRequestAllowed 判定一次代理请求是否转发。返回 0 表示放行，
// 否则为应回的 HTTP 状态码与说明。暂停语义与 authz.go 对齐：
// 成员令牌（X-Family-Token）聊天/文件不受暂停影响；配对令牌、
// 无令牌与管理写操作（成员增删）在暂停时拒绝；切换/推确认
// （/system/switch、/phone/instruct 写操作）暂停时一律拒绝，
// 不因带成员令牌放行。暂停的最终把关在对端后端接口
// （guardRemote/remoteContext），代理这层只是提前收紧转发面，
// 两层都拦、任一层都不能绕过暂停。这里只看令牌是否存在、
// 不验真伪：真伪由对端接口校验，代理不改变任何令牌的效力。
func proxyRequestAllowed(r *http.Request) (int, string) {
	if r.URL == nil || r.URL.Host == "" {
		return http.StatusBadRequest, "proxy: absolute URI required"
	}
	if r.URL.Scheme != "http" {
		return http.StatusForbidden, "proxy: only http targets"
	}
	if r.URL.User != nil {
		return http.StatusForbidden, "proxy: userinfo not allowed"
	}
	if !isTailnetHost(r.URL.Hostname()) {
		return http.StatusForbidden, "proxy: only tailnet targets"
	}
	if r.URL.Port() != "8765" {
		return http.StatusForbidden, "proxy: only tailnet agent port 8765"
	}
	if !proxyPathAllowed(r.URL.Path) {
		return http.StatusForbidden, "proxy: path not allowed"
	}
	if remoteIsEnabled() {
		return 0, ""
	}
	// 已暂停远程控制。
	if r.URL.Path == "/health" &&
		(r.Method == http.MethodGet || r.Method == http.MethodHead) {
		return 0, "" // 只读探活，暂停时仍可查（与对端 /health 一致）
	}
	memberWrite := r.URL.Path == "/api/members" &&
		r.Method != http.MethodGet && r.Method != http.MethodHead
	// 切换与推 danger 确认是远程控制写操作：暂停时无论带什么
	// 令牌都不转发（对端 guardRemote 还会再拦一层）。
	switchWrite := (r.URL.Path == "/system/switch" || r.URL.Path == "/phone/instruct" ||
		r.URL.Path == "/system/windows/optimize" ||
		r.URL.Path == "/system/windows/optimize/rollback") &&
		r.Method != http.MethodGet && r.Method != http.MethodHead
	if memberWrite || switchWrite {
		return http.StatusForbidden, "remote control paused by customer"
	}
	if r.Header.Get("X-Family-Token") != "" {
		return 0, "" // 家人成员聊天/文件不受暂停影响
	}
	return http.StatusForbidden, "remote control paused by customer"
}

func startTailnetProxy() {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if code, msg := proxyRequestAllowed(r); code != 0 {
			http.Error(w, msg, code)
			return
		}
		tsSrvMu.Lock()
		srv := activeTsSrv
		tsSrvMu.Unlock()
		if srv == nil {
			http.Error(w, "proxy: not connected", http.StatusServiceUnavailable)
			return
		}
		tr := &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return srv.Dial(ctx, network, addr)
			},
			DisableKeepAlives: true,
		}
		out := r.Clone(r.Context())
		out.RequestURI = ""
		// 本机专用凭证绝不转发给对端：UI 令牌/Cookie 只对本机界面
		// 有效，带去对端只会泄露；代理鉴权头同理剥离。
		for _, h := range []string{"Proxy-Connection", "Proxy-Authorization",
			"X-UI-Token", "Cookie"} {
			out.Header.Del(h)
		}
		resp, err := tr.RoundTrip(out)
		if err != nil {
			http.Error(w, "proxy dial: "+err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, vs := range resp.Header {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		io.Copy(w, resp.Body)
	})
	for {
		ln, err := net.Listen("tcp", "127.0.0.1:"+proxyPort())
		if err != nil {
			log.Printf("tailnet proxy listen 127.0.0.1:%s failed: %v (retry in 10s)", proxyPort(), err)
			time.Sleep(10 * time.Second)
			continue
		}
		log.Printf("tailnet proxy listening on 127.0.0.1:%s", proxyPort())
		// 只限请求头阶段超时，媒体大文件传输不设总时限。
		(&http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout: 120 * time.Second, MaxHeaderBytes: 64 << 10}).Serve(ln)
		time.Sleep(2 * time.Second)
	}
}
