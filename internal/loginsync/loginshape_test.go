package loginsync

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/adapters"
	_ "github.com/Miks221/tether-public/internal/cursor/adapters/v3_32_24"
)

func TestLoginSyncSourceEncrypted(t *testing.T) {
	a, ok := adapters.For("3.32.25")
	if !ok || a.LoginShape == nil || a.LoginMapping == nil {
		t.Fatal("3.32.25 login shape")
	}
	sh := a.LoginShape()
	m := a.LoginMapping()
	root := t.TempDir()
	c := config.Default()
	c.Paths.State = filepath.Join(root, "state")
	c.Cursor.Version = "3.32.25"
	c.LoginSync.Cursor = config.LoginSyncApp{
		Enabled:      true,
		DesktopStore: filepath.Join(root, "desktop.db"),
		CLIStore:     filepath.Join(root, "auth.json"),
	}
	blob := sh.EncryptedPrefix + "sync-blob"
	writeLoginDB(t, c.LoginSync.Cursor.DesktopStore, map[string]string{
		m.AuthAccessTokenKey: blob, m.AuthRefreshTokenKey: sh.EncryptedPrefix + "sync-refresh", m.AuthEmailKey: "enc@example.com",
	})
	mgr := New(c, nil)
	mgr.now = func() time.Time { return testNow }
	assertSkipped(t, mgr, SourceEncrypted, "sync-blob")
	if _, err := os.Stat(c.LoginSync.Cursor.CLIStore); !os.IsNotExist(err) {
		t.Fatal("cli store was written")
	}

	bound := sh.DeviceBoundRefreshPrefix + "sync-bound"
	access := fakeJWT("account-FAKE-123456", testNow.Add(2*time.Hour), "access")
	writeLoginDB(t, c.LoginSync.Cursor.DesktopStore, map[string]string{
		m.AuthAccessTokenKey: access, m.AuthRefreshTokenKey: bound, m.AuthEmailKey: "bound@example.com",
	})
	assertSkipped(t, mgr, SourceDeviceBound, "sync-bound")
	if _, err := os.Stat(c.LoginSync.Cursor.CLIStore); !os.IsNotExist(err) {
		t.Fatal("cli store was written for a device-bound source")
	}
}

func assertSkipped(t *testing.T, m *Manager, reason, secret string) {
	t.Helper()
	st := m.Status(context.Background())
	var desk string
	for _, s := range st {
		if s.App == "cursor" {
			desk = s.Desktop.Reason
		}
	}
	if desk != reason {
		t.Fatalf("status reason %q", desk)
	}
	raw, _ := json.Marshal(st)
	if strings.Contains(string(raw), secret) {
		t.Fatal("status contains the token")
	}
	r := m.Sync(context.Background(), Options{App: "cursor"})
	if len(r) != 1 || r[0].Action != Skipped || r[0].Reason != reason {
		t.Fatalf("sync %+v", r)
	}
	raw, _ = json.Marshal(r)
	if strings.Contains(string(raw), secret) {
		t.Fatal("sync result contains the token")
	}
}

func writeLoginDB(t *testing.T, path string, rows map[string]string) {
	t.Helper()
	h, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if _, err = h.Exec(`CREATE TABLE IF NOT EXISTS ItemTable(key TEXT PRIMARY KEY, value BLOB)`); err != nil {
		t.Fatal(err)
	}
	if _, err = h.Exec(`DELETE FROM ItemTable`); err != nil {
		t.Fatal(err)
	}
	for k, v := range rows {
		if _, err = h.Exec(`INSERT INTO ItemTable VALUES (?, ?)`, k, v); err != nil {
			t.Fatal(err)
		}
	}
}
