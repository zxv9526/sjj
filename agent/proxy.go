package main

// 本地 tailnet 代理：tsnet 是用户态组网，手机系统流量不会自动走它。
// APK 连组网对端（100.x / *.ts.net）时把 HTTP 请求发到本机代理端口
// （UI 端口+1，APK 为 127.0.0.1:18091），由 agent 用 tsnet.Dial 转发。
// 只监听回环，局域网/外网碰不到；目标只允许 tailnet 地址，防被当开放代理。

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
	if strings.HasSuffix(host, ".ts.net") || !strings.Contains(host, ".") {
		return true // MagicDNS 名
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	ip4 := ip.To4()
	if ip4 != nil {
		return ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127 // 100.64/10
	}
	return strings.HasPrefix(host, "fd7a:115c:a1e0:") // Tailscale IPv6 ULA
}

func startTailnetProxy() {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL == nil || r.URL.Host == "" {
			http.Error(w, "proxy: absolute URI required", http.StatusBadRequest)
			return
		}
		host := r.URL.Hostname()
		if !isTailnetHost(host) {
			http.Error(w, "proxy: only tailnet targets", http.StatusForbidden)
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
		out.Header.Del("Proxy-Connection")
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
		http.Serve(ln, mux)
		time.Sleep(2 * time.Second)
	}
}
