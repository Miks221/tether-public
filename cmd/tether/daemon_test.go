package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/daemon"
)

// TestMain lets the test binary run as the tether CLI itself, so the daemon
// can start real `tether node` processes from it.
func TestMain(m *testing.M) {
	if os.Getenv("TETHER_AS_CLI") == "1" {
		os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
	}
	if os.Getenv("TETHER_AS_KIRO") == "1" {
		os.Exit(fakeKiroMain())
	}
	os.Exit(runIsolated(m))
}

// runIsolated keeps the tests away from this computer's own node: a verb run
// without a usable --config reads a throwaway node.toml (a missing file
// would mean the defaults, i.e. the real state directory and token), and a
// TETHER_NODE from the shell is dropped.
func runIsolated(m *testing.M) int {
	dir, err := os.MkdirTemp("", "tether-cli-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer os.RemoveAll(dir)
	body := fmt.Sprintf("[listen]\nlocal = \"127.0.0.1:1\"\n\n[paths]\nconfig = %q\nstate = %q\n\n[cursor]\nwatch = false\ndebug_port = 0\nstate_db = %q\nexecutable = %q\n",
		filepath.Join(dir, "config"), filepath.Join(dir, "state"), filepath.Join(dir, "none", "state.vscdb"), filepath.Join(dir, "none", "Cursor.exe"))
	cfg := filepath.Join(dir, "node.toml")
	if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	os.Setenv("TETHER_CONFIG", cfg)
	os.Unsetenv("TETHER_NODE")
	for _, k := range originEnv {
		os.Unsetenv(k.name) // the agent running the tests has its own
	}
	os.Setenv("CODEX_HOME", filepath.Join(dir, "no-codex"))
	// A node whose Cursor version cannot be read looks for Molten sessions
	// under the home directory.
	os.Setenv("HOME", filepath.Join(dir, "home"))
	os.Setenv("USERPROFILE", filepath.Join(dir, "home"))
	return m.Run()
}

func heartbeatPID(path string) int {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	var b struct {
		PID int `json:"pid"`
	}
	_ = json.Unmarshal(raw, &b)
	return b.PID
}

func healthy(addr string) bool {
	c := &http.Client{Timeout: 500 * time.Millisecond, Transport: &http.Transport{Proxy: nil}}
	resp, err := c.Get("http://" + addr + "/healthz")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func waitUntil(t *testing.T, limit time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("condition not met within %v", limit)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestDaemonRestartsAKilledNode is the spec scenario "node 被杀": the daemon
// runs a real node built from this binary; the node is force-killed; a new
// node is up well within 30 s and the event stream holds node.restarted.
func TestDaemonRestartsAKilledNode(t *testing.T) {
	addr := freeAddr(t)
	cfgPath, state := writeTestConfig(t, addr)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TETHER_AS_CLI", "1")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	var logs bytes.Buffer
	d := daemon.New(daemon.Options{
		Command:   []string{self, "node", "--config", cfgPath},
		Heartbeat: cfg.HeartbeatPath(),
		Logger:    slog.New(slog.NewJSONHandler(&logs, nil)),
	})
	go func() { done <- d.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("daemon did not stop")
		}
	})

	waitUntil(t, 20*time.Second, func() bool { return heartbeatPID(cfg.HeartbeatPath()) != 0 && healthy(addr) })
	first := heartbeatPID(cfg.HeartbeatPath())
	p, err := os.FindProcess(first)
	if err != nil {
		t.Fatal(err)
	}
	killedAt := time.Now()
	if err := p.Kill(); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 30*time.Second, func() bool {
		pid := heartbeatPID(cfg.HeartbeatPath())
		return pid != 0 && pid != first && healthy(addr)
	})
	t.Logf("node back after %v", time.Since(killedAt).Round(10*time.Millisecond))
	raw, err := os.ReadFile(filepath.Join(state, "events", "_node.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"event":"node.restarted"`) || !strings.Contains(string(raw), `"reason":"exit"`) {
		t.Fatalf("node.restarted not in the event stream:\n%s\ndaemon log:\n%s", raw, logs.String())
	}
}

func TestDaemonInstallPrint(t *testing.T) {
	cfgPath, _ := writeTestConfig(t, freeAddr(t))
	var stdout, stderr bytes.Buffer
	if code := run([]string{"daemon", "install", "--print", "--os", "all", "--config", cfgPath}, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{"schtasks /Create", "<LogonTrigger>", "<RestartOnFailure>", "<key>KeepAlive</key>", "launchctl bootstrap", "daemon --background --config"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
	// A pipe is not a terminal, so install must stop before it plans or
	// loads a service. The reader run() is given is not what daemon sees.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	oldIn := os.Stdin
	os.Stdin = r
	defer func() { os.Stdin = oldIn }()
	if code := run([]string{"daemon", "install", "--config", cfgPath}, strings.NewReader(""), io.Discard, io.Discard); code == 0 {
		t.Fatal("install without --print must refuse")
	}
}
