package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"strings"
	"testing"
)

func TestCLIPasskey(t *testing.T) {
	_, _, cfg := startCLINode(t)
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	spki, _ := x509.MarshalPKIXPublicKey(&k.PublicKey)
	id := base64.RawURLEncoding.EncodeToString([]byte("0123456789abcdef"))
	line := id + "\t" + base64.RawURLEncoding.EncodeToString(spki) + "\t1Password"
	if code, out, _ := tether(t, "", "passkey", "list", "--config", cfg); code != 0 || !strings.Contains(out, "no passkeys") {
		t.Fatalf("empty: %d %s", code, out)
	}
	if code, out, errOut := tether(t, line, "passkey", "add", "-", "--config", cfg); code != 0 || !strings.Contains(out, "trusted") {
		t.Fatalf("add: %d %s%s", code, out, errOut)
	}
	if code, out, _ := tether(t, "", append([]string{"passkey", "add"}, append(strings.Split(line, "\t"), "--config", cfg)...)...); code != 0 || !strings.Contains(out, "already trusted") {
		t.Fatalf("add split by the shell: %d %s", code, out)
	}
	code, out, _ := tether(t, "", "passkey", "list", "--lines", "--config", cfg)
	if code != 0 || strings.TrimSpace(out) != line {
		t.Fatalf("lines: %d %q", code, out)
	}
	if code, out, _ := tether(t, "", "passkey", "revoke", id, "--config", cfg); code != 0 || !strings.Contains(out, "revoked") {
		t.Fatalf("revoke: %d %s", code, out)
	}
	for _, args := range [][]string{
		{"passkey"},
		{"passkey", "list", "--config", cfg, "--node", "https://127.0.0.1:1"},
		{"passkey", "add", "--config", cfg},
	} {
		if code, _, _ := tether(t, "", args...); code != 2 {
			t.Fatalf("%v: want 2, got %d", args, code)
		}
	}
	if code, _, _ := tether(t, "", "passkey", "add", "bad", "--config", cfg); code != 1 {
		t.Fatal("a bad line is refused by the node")
	}
}
