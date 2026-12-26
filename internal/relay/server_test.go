package relay

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/identity"
)

func TestHealthzOnlyOnTheAdminListener(t *testing.T) {
	h := newHarness(t, []*identity.Identity{newIdentity(t)}, nil)
	public := "http" + strings.TrimPrefix(h.base, "ws")
	for _, path := range []string{"/healthz", "/counts"} {
		if code, _ := get(t, h.admin+path); code != http.StatusOK {
			t.Fatalf("admin %s: %d", path, code)
		}
		if code, _ := get(t, public+path); code != http.StatusNotFound {
			t.Fatalf("the public endpoints must answer %s with 404, got %d", path, code)
		}
	}
	for _, path := range []string{"/relay/v1", "/relay/v2/node", "/healthz/", "/relay/v1/c", "/relay/v1/c/", "/counts/", "/nope"} {
		if code, _ := get(t, public+path); code != http.StatusNotFound {
			t.Fatalf("public %s: %d, want 404", path, code)
		}
	}
	// the page is the public endpoints' only other content (design D9)
	for _, path := range []string{"/", "/config.json", "/app/app.js", "/sw.js", "/manifest.webmanifest"} {
		if code, _ := get(t, public+path); code != http.StatusOK {
			t.Fatalf("public %s: %d, want 200", path, code)
		}
	}
	if _, body := get(t, public+"/config.json"); !strings.Contains(body, `"relay":true`) {
		t.Fatalf("config.json: %s", body)
	}
	for _, path := range []string{"/", "/relay/v1/node", "/relay/v1/c/x"} {
		if code, _ := get(t, h.admin+path); code != http.StatusNotFound {
			t.Fatalf("admin %s: %d, want 404", path, code)
		}
	}
	_, body := get(t, h.admin+"/counts")
	var counts map[string]any
	if err := json.Unmarshal([]byte(body), &counts); err != nil || len(counts) == 0 {
		t.Fatalf("counts: %v %q", err, body)
	}
	for k, v := range counts {
		if _, ok := v.(float64); !ok {
			t.Fatalf("counts carry numbers only: %s = %v", k, v)
		}
	}
}

func TestCountsFollowTheSessions(t *testing.T) {
	id := newIdentity(t)
	h := newHarness(t, []*identity.Identity{id}, nil)
	counts := func() map[string]float64 {
		_, body := get(t, h.admin+"/counts")
		var c map[string]float64
		if err := json.Unmarshal([]byte(body), &c); err != nil {
			t.Fatalf("counts %q: %v", body, err)
		}
		return c
	}
	if c := counts(); c["nodes_listed"] != 1 || c["nodes_connected"] != 0 || c["sessions"] != 0 {
		t.Fatalf("idle counts: %v", c)
	}
	n := h.node(id)
	p := h.splice(n, "203.0.113.1")
	eventually(t, "the counts show the node and its session", func() bool {
		c := counts()
		return c["nodes_connected"] == 1 && c["sessions"] == 1 && c["sessions_unauthenticated"] == 1
	})
	n.send(map[string]any{"v": 1, "authed": p.open.Open})
	eventually(t, "an authed session counts as authenticated", func() bool {
		c := counts()
		return c["sessions_authenticated"] == 1 && c["sessions_unauthenticated"] == 0
	})
}

func TestUnixSocketListener(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the relay runs on Linux; on Windows os.Lstat does not report AF_UNIX socket files as sockets and file modes do not apply")
	}
	dir := t.TempDir()
	sock := filepath.Join(dir, "relay.sock")
	roster := filepath.Join(dir, "relay-nodes")
	writeRoster(t, roster)
	run := func() (context.CancelFunc, chan error) {
		cfg := config.Relay{Listen: "unix:" + sock, Admin: "127.0.0.1:0", Host: testHost, Nodes: roster}
		r, err := New(cfg, Options{Logger: slog.New(slog.NewJSONHandler(io.Discard, nil))})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- r.Run(ctx) }()
		return cancel, done
	}
	// a socket left behind by a relay that died is replaced
	stale, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	stale.(*net.UnixListener).SetUnlinkOnClose(false)
	stale.Close()
	cancel, done := run()
	defer cancel()
	eventually(t, "the relay listens on the socket", func() bool {
		c, err := net.Dial("unix", sock)
		if err == nil {
			c.Close()
		}
		return err == nil
	})
	fi, err := os.Lstat(sock)
	if err != nil || fi.Mode()&os.ModeSocket == 0 || fi.Mode().Perm() != 0o660 {
		t.Fatalf("socket mode: %v %v", fi.Mode(), err)
	}
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}}}
	resp, err := client.Get("http://relay/healthz")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("public /healthz over the socket: %d", resp.StatusCode)
	}
	// a second relay does not take over a socket that is in use
	cancel2, done2 := run()
	defer cancel2()
	select {
	case err := <-done2:
		if err == nil || !strings.Contains(err.Error(), "in use") {
			t.Fatalf("a socket in use: %v", err)
		}
	case <-time.After(within):
		t.Fatal("the second relay did not refuse the socket in use")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("relay: %v", err)
	}
	if _, err := os.Lstat(sock); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the socket must be gone after the relay stops: %v", err)
	}
	// a file that is not a socket is left alone
	if err := os.WriteFile(sock, []byte("not a socket"), 0o600); err != nil {
		t.Fatal(err)
	}
	cancel3, done3 := run()
	defer cancel3()
	select {
	case err := <-done3:
		if err == nil || !strings.Contains(err.Error(), "not a socket") {
			t.Fatalf("a file in the way: %v", err)
		}
	case <-time.After(within):
		t.Fatal("the relay did not refuse a file in the way")
	}
	if b, err := os.ReadFile(sock); err != nil || string(b) != "not a socket" {
		t.Fatalf("the file in the way was touched: %q %v", b, err)
	}
}
