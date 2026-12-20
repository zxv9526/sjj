package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"testing"
)

func TestIdentitySignVerify(t *testing.T) {
	info := buildDiscoveryInfo("nonce-123")
	if info.IdentityPubkey == "" || info.IdentityFingerprint == "" || info.IdentitySig == "" {
		t.Fatalf("discovery must carry identity: %+v", info)
	}
	raw, err := base64.StdEncoding.DecodeString(info.IdentityPubkey)
	if err != nil {
		t.Fatalf("bad pubkey: %v", err)
	}
	x, y := elliptic.Unmarshal(elliptic.P256(), raw)
	if x == nil {
		t.Fatal("pubkey not a P-256 point")
	}
	pub := &ecdsa.PublicKey{Curve: elliptic.P256(), X: x, Y: y}
	sig, _ := base64.StdEncoding.DecodeString(info.IdentitySig)
	payload := fmt.Sprintf("nonce-123|%s|%d|%t|%s", info.Hostname, info.ChatPort, info.Configured, info.CurrentSystem)
	digest := sha256.Sum256([]byte(payload))
	if !ecdsa.VerifyASN1(pub, digest[:], sig) {
		t.Error("identity signature must verify")
	}
	other := sha256.Sum256([]byte(fmt.Sprintf("other|%s|%d|%t|%s", info.Hostname, info.ChatPort, info.Configured, info.CurrentSystem)))
	if ecdsa.VerifyASN1(pub, other[:], sig) {
		t.Error("signature must not verify for another nonce")
	}
	if signIdentity("", info.Hostname, info.ChatPort, info.Configured, info.CurrentSystem) != "" {
		t.Error("empty nonce must not be signed")
	}
}
