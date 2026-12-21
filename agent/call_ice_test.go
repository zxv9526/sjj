package main

import (
	"net/http"
	"strings"
	"testing"
)

func TestCallICEWithoutTurnHonestHint(t *testing.T) {
	h := setupCallTest(t)
	t.Setenv("SJJ_TURN_URLS", "")
	mom := joinMember(t, "妈妈")
	w := chatReq(h, "GET", "/api/calls/ice", "", mom, false)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"turn_configured":false`) ||
		!strings.Contains(w.Body.String(), "异地") {
		t.Fatalf("ice code=%d body=%s", w.Code, w.Body)
	}
	if w := chatReq(h, "GET", "/api/calls/ice", "", "", false); w.Code == http.StatusOK {
		t.Fatalf("unauthenticated ice must not leak config")
	}
	servers, ok := iceServers()
	if ok || len(servers) != 1 {
		t.Fatalf("no-turn servers=%v ok=%v", servers, ok)
	}
}

func TestCallICEWithTurnEnv(t *testing.T) {
	t.Setenv("SJJ_TURN_URLS", "turn:turn.example.com:3478, bogus, turns:turn.example.com:5349")
	t.Setenv("SJJ_TURN_USERNAME", "family")
	t.Setenv("SJJ_TURN_CREDENTIAL", "secret")
	servers, ok := iceServers()
	if !ok || len(servers) != 2 {
		t.Fatalf("turn servers=%v ok=%v", servers, ok)
	}
	urls, _ := servers[1]["urls"].([]string)
	if len(urls) != 2 || servers[1]["username"] != "family" {
		t.Fatalf("turn entry=%v", servers[1])
	}
}
