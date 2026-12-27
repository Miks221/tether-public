// Command fakeplugin is the plugin the tests compile and install. It is not
// a real plugin: it echoes, sleeps, and calls the host so the supervisor can
// be exercised without a Cursor install.
package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Miks221/tether-public/pkg/pluginsdk"
)

// These values are fixtures. Tests assert they never show up in the node log.
const (
	testAccess  = "access-TEST-token-value"
	testRefresh = "refresh-TEST-token-value"
)

func main() {
	p := pluginsdk.New()
	p.OnCodexFailure(func(failure pluginsdk.CodexFailure) time.Duration {
		note("codex.failure " + failure.Kind)
		return time.Duration(failure.Attempt) * 5 * time.Second
	})
	p.OnActivity(func(_ context.Context, a pluginsdk.Activity) {
		note(a.Conversation + " " + a.Kind + " " + a.Tool)
	})
	p.AfterInitialize(func(context.Context) {
		if _, err := os.Stat("exit-after-hello"); err == nil {
			// The supervisor must have read the initialize reply before the
			// exit: dying first fails the handshake (broken), not a crash.
			time.AfterFunc(time.Second, func() { os.Exit(0) })
		}
	})
	p.Handle("echo", func(_ context.Context, c pluginsdk.Call) (any, error) {
		note("echo")
		text, _ := c.Args["text"].(string)
		return pluginsdk.Fields("echo", map[string]any{"text": text}), nil
	})
	p.Handle("slow", func(ctx context.Context, c pluginsdk.Call) (any, error) {
		note("slow")
		d := time.Second
		if s, ok := c.Args["for"].(string); ok {
			if v, err := time.ParseDuration(s); err == nil {
				d = v
			}
		}
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-t.C:
			return pluginsdk.Message("done"), nil
		}
	})
	p.Handle("log", func(ctx context.Context, c pluginsdk.Call) (any, error) {
		note("log")
		err := c.Host.Log(ctx, "info", strings.Repeat("m", 200), map[string]any{
			"api_key": "super-secret-value",
			"n":       1,
			"ok":      true,
			"big":     strings.Repeat("z", 80),
			"nested":  map[string]any{"a": 1},
		})
		if err != nil {
			return nil, err
		}
		return pluginsdk.Message("logged"), nil
	})
	p.Handle("info", func(ctx context.Context, c pluginsdk.Call) (any, error) {
		note("info")
		info, err := c.Host.CursorInfo(ctx)
		if err != nil {
			return nil, err
		}
		fields := map[string]any{"install_dir": info.InstallDir, "version": info.Version, "running": info.Running, "state_db": info.StateDB}
		if info.Account != nil {
			fields["sub"] = info.Account.Sub
			fields["email"] = info.Account.Email
		}
		return pluginsdk.Fields("info", fields), nil
	})
	p.Handle("session", func(ctx context.Context, c pluginsdk.Call) (any, error) {
		note("session")
		if _, err := c.Host.SessionApply(ctx, pluginsdk.Session{AccessToken: testAccess, RefreshToken: testRefresh, Email: "person@example.com", Targets: []string{"desktop"}}); err != nil {
			return nil, err
		}
		return pluginsdk.Message("applied"), nil
	})
	p.Handle("denied", func(ctx context.Context, c pluginsdk.Call) (any, error) {
		note("denied")
		_, err := c.Host.SessionApply(ctx, pluginsdk.Session{AccessToken: testAccess, RefreshToken: testRefresh, Email: "person@example.com", Targets: []string{"desktop"}})
		if err != nil {
			return nil, err
		}
		return pluginsdk.Message("applied"), nil
	})
	p.Handle("spendy", func(context.Context, pluginsdk.Call) (any, error) {
		note("spendy")
		return pluginsdk.Message("spent"), nil
	})
	p.Handle("patch", func(ctx context.Context, c pluginsdk.Call) (any, error) {
		note("patch")
		on, _ := c.Args["enabled"].(bool)
		return c.Host.PatchSet(ctx, "mark", on)
	})
	p.Handle("patchstatus", func(ctx context.Context, c pluginsdk.Call) (any, error) {
		note("patchstatus")
		return c.Host.PatchStatus(ctx)
	})
	p.Transform("mark", func(_ context.Context, files []pluginsdk.TransformFile) error {
		for _, f := range files {
			b, err := os.ReadFile(f.In)
			if err != nil {
				return err
			}
			if len(b) == 0 || b[len(b)-1] != '\n' {
				b = append(b, '\n')
			}
			b = append(b, []byte("/* fake-unit */\n")...)
			if err := os.WriteFile(f.Out, b, 0o644); err != nil {
				return err
			}
		}
		return nil
	})
	if err := p.Run(); err != nil {
		os.Exit(1)
	}
}

func note(action string) {
	dir := os.Getenv("TETHER_PLUGIN_STATE")
	if dir == "" {
		return
	}
	f, err := os.OpenFile(filepath.Join(dir, "invoked.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	_, _ = f.WriteString(action + "\n")
	_ = f.Close()
}
