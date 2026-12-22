package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"
)

func TestInvalidatePendingUnackedDangerOnPause(t *testing.T) {
	instructMu.Lock()
	instructID = 77
	instructDanger = true
	instructAcked = false
	instructConsumed = false
	instructRejectedID = 0
	instructRejectedAt = time.Time{}
	instructCreatedAt = time.Now()
	instructMu.Unlock()

	invalidateDangerAckOnPause()

	if _, ok := ackInstruct(77); ok {
		t.Fatal("pending unacked danger popup must not be confirmable after pause")
	}
	if !instructIsRejected(77) {
		t.Fatal("pending danger popup should be marked rejected on pause")
	}
}

func TestValidControlURLRequiresHTTPS(t *testing.T) {
	if !validControlURL("https://headscale.example.com") {
		t.Fatal("https control URL should be accepted")
	}
	for _, bad := range []string{
		"http://headscale.example.com",
		"https://user:pass@headscale.example.com",
		"ftp://headscale.example.com",
		"",
	} {
		if validControlURL(bad) {
			t.Fatalf("invalid control URL should be rejected: %q", bad)
		}
	}
}

func TestParseHC2FullExpiryAndTrimming(t *testing.T) {
	enc := func(v any) string {
		b, _ := json.Marshal(v)
		return "HC2:" + base64.RawURLEncoding.EncodeToString(b)
	}
	future := time.Now().Add(time.Hour).Format(time.RFC3339)
	k, cu := parseHC2Full(`  "` + enc(map[string]string{
		"authKey":    " tskey-auth-1234567890 ",
		"controlURL": " https://hs.example.com ",
		"expiresAt":  future,
	}) + `"  `)
	if k != "tskey-auth-1234567890" || cu != "https://hs.example.com" {
		t.Fatalf("expected trimmed valid HC2, got key=%q cu=%q", k, cu)
	}
	past := time.Now().Add(-time.Minute).Format(time.RFC3339)
	if k, _ := parseHC2Full(enc(map[string]string{
		"authKey":   "tskey-auth-1234567890",
		"expiresAt": past,
	})); k != "" {
		t.Fatalf("expired HC2 must be rejected, got %q", k)
	}
	if k, _ := parseHC2Full(enc(map[string]string{
		"authKey":   "tskey-auth-1234567890",
		"expiresAt": "not-a-timestamp",
	})); k != "" {
		t.Fatalf("invalid expiresAt HC2 must be rejected, got %q", k)
	}
}

func TestWriteJSONSecurityHeaders(t *testing.T) {
	w := httptest.NewRecorder()
	writeJSON(w, map[string]any{"ok": true})
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control=%q want no-store", got)
	}
	if got := w.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options=%q want nosniff", got)
	}
}
