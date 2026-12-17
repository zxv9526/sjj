// family-nas agent: joins the operator's tailnet via tsnet and exposes a
// token-protected remote-exec HTTP endpoint so Muse can inspect hardware
// and (later) drive deployment. Runs on Windows (pre-flash) and Linux.
package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"tailscale.com/tsnet"
)

var token string

func main() {
	hostname := flag.String("hostname", "", "tailnet hostname (default: family-nas-<random>)")
	authKey := flag.String("authkey", "", "Tailscale auth key (or set TS_AUTHKEY)")
	hc2 := flag.String("hc2", "", "HC2 pairing code (or set HC2_CODE)")
	controlURL := flag.String("control", "", "Headscale control URL (empty = Tailscale SaaS)")
	stateDir := flag.String("state", "", "state directory")
	flag.Parse()

	if *authKey == "" {
		*authKey = os.Getenv("TS_AUTHKEY")
	}
	if *hc2 == "" {
		*hc2 = os.Getenv("HC2_CODE")
	}
	if *authKey == "" && *hc2 != "" {
		*authKey = parseHC2(*hc2)
	}
	if *hostname == "" {
		*hostname = "family-nas-" + randHex(3)
	}
	if *stateDir == "" {
		home, _ := os.UserHomeDir()
		*stateDir = filepath.Join(home, ".family-nas-agent")
	}
	token = loadOrCreateToken(*stateDir)
	uiHostname, uiToken = *hostname, token
	if runtime.GOOS == "windows" {
		startUI()
	}

	srv := &tsnet.Server{
		Hostname:   *hostname,
		AuthKey:    *authKey,
		ControlURL: *controlURL,
		Dir:        filepath.Join(*stateDir, "tsnet"),
	}
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	st, err := srv.Up(ctx)
	if err != nil {
		log.Fatalf("tsnet up failed: %v", err)
	}
	ips := []string{}
	for _, ip := range st.TailscaleIPs {
		ips = append(ips, ip.String())
	}
	fmt.Println("=== family-nas agent online ===")
	fmt.Println("hostname:", *hostname)
	fmt.Println("tailnet IPs:", strings.Join(ips, ", "))
	fmt.Println("pairing token:", token)
	fmt.Println("Give the hostname and token to your operator. Keep this window open.")
	uiIPs = strings.Join(ips, ", ")
	uiStatus = "已连接成功！"

	ln, err := srv.Listen("tcp", ":8765")
	if err != nil {
		log.Fatalf("listen: %v", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"ok": true, "hostname": *hostname, "os": runtime.GOOS, "arch": runtime.GOARCH})
	})
	mux.HandleFunc("/exec", handleExec)
	mux.HandleFunc("/detect", handleDetect)
	log.Fatal(http.Serve(ln, mux))
}

type execReq struct {
	Cmd     string `json:"cmd"`
	Timeout int    `json:"timeout_sec"`
}

func handleExec(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Agent-Token") != token {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var req execReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Cmd == "" {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	timeout := time.Duration(req.Timeout) * time.Second
	if timeout <= 0 || timeout > 10*time.Minute {
		timeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-Command", req.Cmd)
	} else if runtime.GOOS == "android" {
		cmd = exec.CommandContext(ctx, "sh", "-c", req.Cmd)
	} else {
		cmd = exec.CommandContext(ctx, "bash", "-lc", req.Cmd)
	}
	out, err := cmd.CombinedOutput()
	resp := map[string]any{"output": string(out)}
	if err != nil {
		resp["error"] = err.Error()
	}
	log.Printf("exec: %s -> %d bytes", req.Cmd, len(out))
	writeJSON(w, resp)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func parseHC2(code string) string {
	s := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(code), "HC2:"))
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		raw, err = base64.URLEncoding.DecodeString(s)
		if err != nil {
			log.Fatalf("bad HC2 code: %v", err)
		}
	}
	var v struct {
		AuthKey string `json:"authKey"`
	}
	if err := json.Unmarshal(raw, &v); err != nil || v.AuthKey == "" {
		log.Fatalf("bad HC2 payload")
	}
	return v.AuthKey
}

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func loadOrCreateToken(dir string) string {
	os.MkdirAll(dir, 0o700)
	p := filepath.Join(dir, "token")
	if b, err := os.ReadFile(p); err == nil && len(strings.TrimSpace(string(b))) >= 16 {
		return strings.TrimSpace(string(b))
	}
	t := randHex(16)
	os.WriteFile(p, []byte(t), 0o600)
	return t
}
