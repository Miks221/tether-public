package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoginSyncConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		enabled    bool
		interval   time.Duration
		bad        bool
	}{
		{name: "default", interval: time.Minute},
		{name: "kiro", text: `[login_sync.kiro]
enabled = true`, enabled: true, interval: time.Minute},
		{name: "interval", text: `[login_sync]
interval = '10s'`, interval: 10 * time.Second},
		{name: "too short", text: `[login_sync]
interval = '9s'`, bad: true},
		{name: "invalid", text: `[login_sync]
interval = 'bad'`, bad: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "node.toml")
			if err := os.WriteFile(p, []byte(tc.text), 0600); err != nil {
				t.Fatal(err)
			}
			c, err := Load(p)
			if (err != nil) != tc.bad {
				t.Fatalf("unexpected load error: %v", err)
			}
			if tc.bad {
				return
			}
			if c.LoginSync.Cursor.Enabled || c.LoginSync.Kiro.Enabled != tc.enabled || c.LoginSync.Every() != tc.interval {
				t.Fatalf("incorrect login defaults: %+v", c.LoginSync)
			}
		})
	}
}

func TestLoginSyncPathExpansion(t *testing.T) {
	t.Setenv("TETHER_TEST_LOGIN", "login-fixture")
	p := filepath.Join(t.TempDir(), "node.toml")
	raw := `[login_sync.cursor]
desktop_store = '~/fixture.db'
cli_store = '$TETHER_TEST_LOGIN/auth.json'
[login_sync.kiro]
desktop_store = '~/kiro-fixture.json'
cli_store = '$TETHER_TEST_LOGIN/data.sqlite3'`
	if err := os.WriteFile(p, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.LoginSync.Cursor.DesktopStore != filepath.Join(home(), "fixture.db") || c.LoginSync.Kiro.DesktopStore != filepath.Join(home(), "kiro-fixture.json") {
		t.Fatal("home not expanded")
	}
	for _, p := range []string{c.LoginSync.Cursor.CLIStore, c.LoginSync.Kiro.CLIStore} {
		if !filepath.IsAbs(p) || !strings.Contains(p, "login-fixture") {
			t.Fatal("environment path not expanded")
		}
	}
}
