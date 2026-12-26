package node

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/config"
)

func TestLoginSyncWorkerLifecycle(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(map[bool]string{false: "disabled", true: "enabled"}[enabled], func(t *testing.T) {
			root := t.TempDir()
			cfg := config.Default()
			cfg.Paths.State = filepath.Join(root, "state")
			cfg.LoginSync.Kiro.Enabled = enabled
			cfg.LoginSync.Cursor.DesktopStore = filepath.Join(root, "absent.db")
			cfg.LoginSync.Cursor.CLIStore = filepath.Join(root, "absent.json")
			cfg.LoginSync.Kiro.DesktopStore = filepath.Join(root, "source.json")
			cfg.LoginSync.Kiro.CLIStore = filepath.Join(root, "absent.sqlite3")
			raw, _ := json.Marshal(map[string]string{"accessToken": "access-FAKE-node", "refreshToken": "refresh-FAKE-node", "expiresAt": time.Now().Add(time.Hour).Format(time.RFC3339), "authMethod": "social", "provider": "Github", "profileArn": "arn:FAKE-node"})
			if err := os.WriteFile(cfg.LoginSync.Kiro.DesktopStore, raw, 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			n := &Node{cfg: cfg, ctx: ctx, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
			n.startLoginSync()
			cancel()
			done := make(chan struct{})
			go func() { n.bg.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("worker did not stop")
			}
			if _, err := os.Stat(cfg.LoginSync.Kiro.CLIStore); !os.IsNotExist(err) {
				t.Fatal("worker created CLI database")
			}
		})
	}
}
