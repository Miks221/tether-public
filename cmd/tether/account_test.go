package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/acctpool"
	"github.com/Miks221/tether-public/internal/identity"
)

func accountCfg(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	cfg := filepath.Join(root, "node.toml")
	text := fmt.Sprintf("[paths]\nconfig = %s\nstate = %s\n", quoteTOML(filepath.Join(root, "cfg")), quoteTOML(filepath.Join(root, "state")))
	if err := os.WriteFile(cfg, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"TETHER_NODE", "TETHER_NODE_ID", "TETHER_RELAY", "TETHER_CONFIG"} {
		t.Setenv(k, "")
	}
	return cfg
}

func quoteTOML(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func callAccount(args ...string) (int, string, string) {
	var out, err bytes.Buffer
	return run(args, strings.NewReader(""), &out, &err), out.String(), err.String()
}

func TestShowLoginLinkNamesRoute(t *testing.T) {
	until := time.Date(2026, 12, 4, 15, 4, 0, 0, time.Local)
	var out, err bytes.Buffer
	showLoginLink(&out, &err, "https://cursor.example/loginDeepControl?x=1", until, false, "tether", "restart")
	text := err.String()
	if !strings.Contains(text, "via tether") || !strings.Contains(text, "switch restart") || !strings.Contains(text, "关掉这台电脑上的 Cursor") || strings.Contains(text, "直接换号") {
		t.Fatalf("restart wording: %s", text)
	}
	if strings.Contains(text, "loginDeepControl") {
		t.Fatal("the link was written next to the route")
	}
	err.Reset()
	showLoginLink(&out, &err, "https://cursor.example/loginDeepControl?x=2", until, false, "tether", "cold")
	text = err.String()
	if !strings.Contains(text, "via tether") || !strings.Contains(text, "switch cold") || !strings.Contains(text, "不重启 Cursor") || strings.Contains(text, "直接换号") {
		t.Fatalf("cold wording: %s", text)
	}
	err.Reset()
	showLoginLink(&out, &err, "https://cursor.example/loginDeepControl?x=3", until, false, "cursor", "self")
	text = err.String()
	if !strings.Contains(text, "via cursor") || !strings.Contains(text, "switch self") || !strings.Contains(text, "不重启 Cursor") {
		t.Fatalf("self wording: %s", text)
	}
}

func TestAccountUsageAndLocalOnly(t *testing.T) {
	code, _, err := callAccount("account")
	if code != 2 || !strings.Contains(err, "tether account init") {
		t.Fatalf("bare account: %d %s", code, err)
	}
	cfg := accountCfg(t)
	code, _, err = callAccount("account", "init", "--node", "https://example.invalid", "--config", cfg)
	if code != 2 || !strings.Contains(err, "own computer") {
		t.Fatalf("init remote: %d %s", code, err)
	}
}

func TestAccountInitListKey(t *testing.T) {
	_, _, cfg := startCLINode(t)
	code, out, err := callAccount("account", "init", "--config", cfg)
	if code != 0 {
		t.Fatalf("init: %d %s %s", code, out, err)
	}
	code, out, err = callAccount("account", "list", "--json", "--config", cfg)
	if code != 0 || !strings.Contains(out, `"entries"`) {
		t.Fatalf("list: %d %s %s", code, out, err)
	}
	file := filepath.Join(t.TempDir(), "code.txt")
	code, out, err = callAccount("account", "key", "--file", file, "--config", cfg)
	if code != 0 {
		t.Fatalf("key: %d %s %s", code, out, err)
	}
	raw, _ := os.ReadFile(file)
	if _, perr := acctpool.ParseKeyCode(string(raw)); perr != nil {
		if _, _, jerr := acctpool.ParseJoinCode(string(raw)); jerr != nil {
			t.Fatalf("code file: %v %v %s", perr, jerr, raw)
		}
	}
	if strings.Contains(out, "tpk1.") || strings.Contains(out, "tpk2.") {
		t.Fatal("the join code was printed as well as written")
	}
	cfg2 := accountCfg(t)
	code, out, err = callAccount("account", "join", "--file", file, "--config", cfg2)
	if code != 0 {
		t.Fatalf("join: %d %s %s", code, out, err)
	}
}

// TestAccountKeyNamesThisComputer: with a node identity, account key gives a
// tpk2 code whose nonce waits in the trust file, and join trusts the issuer.
func TestAccountKeyNamesThisComputer(t *testing.T) {
	_, _, cfg := startCLINode(t)
	loaded, _, _, err := loadConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	id, _, ierr := identity.LoadOrGenerate(filepath.Join(loaded.Paths.Config, "identity.json"))
	if ierr != nil {
		t.Fatal(ierr)
	}
	if code, out, err := callAccount("account", "init", "--config", cfg); code != 0 {
		t.Fatalf("init: %d %s %s", code, out, err)
	}
	file := filepath.Join(t.TempDir(), "code.txt")
	if code, out, err := callAccount("account", "key", "--file", file, "--config", cfg); code != 0 {
		t.Fatalf("key: %d %s %s", code, out, err)
	}
	raw, _ := os.ReadFile(file)
	_, iss, perr := acctpool.ParseJoinCode(string(raw))
	if perr != nil || iss == nil || iss.ID != id.ID() {
		t.Fatalf("code: %v %+v", perr, iss)
	}
	tf, _ := acctpool.LoadTrust(filepath.Join(loaded.Paths.Config, acctpool.TrustFileName))
	if len(tf.Pending) != 1 {
		t.Fatalf("pending nonces: %d", len(tf.Pending))
	}

	cfg2 := accountCfg(t)
	code, out, errOut := callAccount("account", "join", "--file", file, "--config", cfg2)
	if code != 0 || !strings.Contains(out, id.ID()) {
		t.Fatalf("join: %d %s %s", code, out, errOut)
	}
	tf2, lerr := acctpool.LoadTrust(filepath.Join(filepath.Dir(cfg2), "cfg", acctpool.TrustFileName))
	if lerr != nil || !tf2.Has(id.ID()) || tf2.Joined == nil || tf2.Joined.Issuer != id.ID() {
		t.Fatalf("joiner's trust file: %v %+v", lerr, tf2)
	}

	if code, out, err := callAccount("account", "roster", "status", "--config", cfg); code != 0 || !strings.Contains(out, "off") {
		t.Fatalf("roster status: %d %s %s", code, out, err)
	}
	if code, out, err := callAccount("account", "roster", "on", "--config", cfg); code != 0 || !strings.Contains(out, "is on") {
		t.Fatalf("roster on: %d %s %s", code, out, err)
	}
	if code, _, err := callAccount("account", "roster", "sideways", "--config", cfg); code != 2 {
		t.Fatalf("roster sideways: %d %s", code, err)
	}
}
