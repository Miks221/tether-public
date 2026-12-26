package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func loginFixture(t *testing.T, enabled bool) (string, string, string) {
	t.Helper()
	root := t.TempDir()
	cfg := filepath.Join(root, "node.toml")
	source := filepath.Join(root, "desktop.json")
	target := filepath.Join(root, "data.sqlite3")
	for _, k := range []string{"TETHER_NODE", "TETHER_NODE_ID", "TETHER_RELAY", "TETHER_CONFIG"} {
		t.Setenv(k, "")
	}
	text := fmt.Sprintf(`[paths]
state = %q
[login_sync.cursor]
desktop_store = %q
cli_store = %q
[login_sync.kiro]
enabled = %t
desktop_store = %q
cli_store = %q
`, filepath.Join(root, "state"), filepath.Join(root, "desktop.db"), filepath.Join(root, "auth.json"), enabled, source, target)
	if err := os.WriteFile(cfg, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]string{"accessToken": "access-FAKE-cli", "refreshToken": "refresh-FAKE-cli", "authMethod": "social", "provider": "Github", "profileArn": "arn:FAKE:profile:cli-test", "expiresAt": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
	if err := os.WriteFile(source, raw, 0600); err != nil {
		t.Fatal(err)
	}
	h, err := sql.Open("sqlite", target)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = h.Exec("CREATE TABLE auth_kv(key TEXT PRIMARY KEY,value TEXT)"); err != nil {
		t.Fatal(err)
	}
	h.Close()
	return cfg, source, target
}
func callLogin(args ...string) (int, string, string) {
	var out, err bytes.Buffer
	code := run(args, strings.NewReader(""), &out, &err)
	return code, out.String(), err.String()
}
func TestLoginCLIFlowAndRedaction(t *testing.T) {
	cfg, _, target := loginFixture(t, true)
	for _, args := range [][]string{{"login", "status", "--json"}, {"login", "status"}, {"login", "sync", "--app", "kiro", "--dry-run", "--json"}} {
		code, out, err := callLogin(append(args, "--config", cfg)...)
		if code != 0 {
			t.Fatalf("%v: %d %s", args, code, err)
		}
		for _, secret := range []string{"access-FAKE-cli", "refresh-FAKE-cli", "arn:FAKE:profile:cli-test"} {
			if strings.Contains(out+err, secret) {
				t.Fatal("CLI leaked secret")
			}
		}
	}
	h, err := sql.Open("sqlite", target)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	var n int
	if err = h.QueryRow("SELECT count(*) FROM auth_kv").Scan(&n); err != nil || n != 0 {
		t.Fatal("status or dry run wrote")
	}
	code, out, errOut := callLogin("login", "sync", "--app", "kiro", "--config", cfg, "--json")
	if code != 0 || !strings.Contains(out, `"action":"written"`) {
		t.Fatalf("sync: %d %s %s", code, out, errOut)
	}
	if err = h.QueryRow("SELECT count(*) FROM auth_kv").Scan(&n); err != nil || n != 1 {
		t.Fatal("sync did not write")
	}
	for _, secret := range []string{"access-FAKE-cli", "refresh-FAKE-cli"} {
		if strings.Contains(out+errOut, secret) {
			t.Fatal("sync leaked secret")
		}
	}
	code, out, errOut = callLogin("login", "status", "--config", cfg, "--json")
	if code != 0 || !strings.Contains(out, `"in_sync":true`) {
		t.Fatalf("status: %d %s %s", code, out, errOut)
	}
}
func TestLoginCLIRefusesRemoteBeforeConfigRead(t *testing.T) {
	cfg, _, _ := loginFixture(t, false)
	if err := os.WriteFile(cfg, []byte("invalid TOML"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, target := range []struct{ flag, env, value string }{{"--node", "TETHER_NODE", "http://invalid"}, {"--node-id", "TETHER_NODE_ID", "dev_FAKE"}, {"--relay", "TETHER_RELAY", "https://invalid"}} {
		for _, verb := range []string{"sync", "status"} {
			code, _, out := callLogin("login", verb, "--config", cfg, target.flag, target.value)
			if code != 2 || !strings.Contains(out, "own computer") {
				t.Fatalf("flag guard: %d %s", code, out)
			}
		}
		t.Setenv(target.env, target.value)
		for _, verb := range []string{"sync", "status"} {
			code, _, out := callLogin("login", verb, "--config", cfg)
			if code != 2 || !strings.Contains(out, target.env+" is set") {
				t.Fatalf("env guard: %d %s", code, out)
			}
		}
		t.Setenv(target.env, "")
	}
}
func TestLoginCLIDisabledErrorsAndUsage(t *testing.T) {
	cfg, _, target := loginFixture(t, false)
	code, out, err := callLogin("login", "sync", "--config", cfg, "--force", "--json")
	if code != 0 || strings.Count(out, `"reason":"disabled"`) != 2 {
		t.Fatalf("disabled %d %s %s", code, out, err)
	}
	for _, args := range [][]string{{"login"}, {"login", "bad"}, {"login", "sync", "--app", "bad"}, {"login", "status", "--force"}, {"login", "sync", "unexpected"}} {
		code, _, _ := callLogin(append(args, "--config", cfg)...)
		if code != 2 {
			t.Fatalf("usage %v: %d", args, code)
		}
	}
	cfg, _, target = loginFixture(t, true)
	if e := os.Remove(target); e != nil {
		t.Fatal(e)
	}
	code, out, err = callLogin("login", "sync", "--app", "kiro", "--config", cfg)
	if code != 1 || !strings.Contains(out, "cli_store_uninitialized") || !strings.Contains(out, "run kiro-cli once") {
		t.Fatalf("uninitialized %d %s %s", code, out, err)
	}
	if _, e := os.Stat(target); !os.IsNotExist(e) {
		t.Fatal("created missing database")
	}
}

func TestLoginCLIReportsConfigError(t *testing.T) {
	cfg, _, _ := loginFixture(t, false)
	original, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	original = append(original, []byte("\n[login_sync]\ninterval = \"5s\"\n")...)
	if err = os.WriteFile(cfg, original, 0600); err != nil {
		t.Fatal(err)
	}
	_, _, _, loadErr := loadConfig(cfg)
	if loadErr == nil {
		t.Fatal("expected validation failure")
	}
	code, _, stderr := callLogin("login", "sync", "--config", cfg)
	if code != 1 || !strings.Contains(stderr, loadErr.Error()) {
		t.Fatalf("configuration detail lost: %d %s", code, stderr)
	}
}

func TestLoginCLIOnlyKiroWithoutApp(t *testing.T) {
	cfg, _, _ := loginFixture(t, true)
	cursor := filepath.Join(filepath.Dir(cfg), "auth.json")
	before := []byte("FAKE Cursor exact bytes")
	if err := os.WriteFile(cursor, before, 0600); err != nil {
		t.Fatal(err)
	}
	code, out, stderr := callLogin("login", "sync", "--config", cfg, "--json")
	if code != 0 || !strings.Contains(out, `"reason":"disabled"`) || !strings.Contains(out, `"action":"written"`) {
		t.Fatalf("one-shot %d %s %s", code, out, stderr)
	}
	after, err := os.ReadFile(cursor)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("disabled Cursor changed")
	}
}
