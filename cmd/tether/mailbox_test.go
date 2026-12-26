package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/mail"
)

func runCLI(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := run(args, strings.NewReader(""), &out, &errb)
	return code, out.String(), errb.String()
}

func TestMailKeyNew(t *testing.T) {
	p := filepath.Join(t.TempDir(), "mail", "grok.key")
	code, out, errs := runCLI(t, "mail", "key", "new", "--out", p)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errs)
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	key := strings.TrimSpace(string(raw))
	if !mail.ValidKey(mail.KeyPrefix, key) {
		t.Fatalf("the file does not hold a key: %q", key)
	}
	if runtime.GOOS != "windows" {
		if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o600 {
			t.Fatalf("mode %v", fi.Mode())
		}
	}
	if !strings.Contains(out, mail.KeyHash(key)) || strings.Contains(out+errs, key) {
		t.Fatalf("output: %q", out)
	}
	if code, _, _ := runCLI(t, "mail", "key", "new", "--out", p); code == 0 {
		t.Fatal("an existing key file was overwritten")
	}
	w := filepath.Join(t.TempDir(), "watch.token")
	if code, _, _ := runCLI(t, "mail", "key", "new", "--watch", "--out", w); code != 0 {
		t.Fatal("watch token")
	}
	raw, _ = os.ReadFile(w)
	if !mail.ValidKey(mail.WatchPrefix, strings.TrimSpace(string(raw))) {
		t.Fatalf("not a watch token: %q", raw)
	}
}

// nodeMailConfig writes a node.toml with [mail] and returns its path and
// the config directory.
func nodeMailConfig(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	cfgDir := filepath.Join(root, "config")
	body := fmt.Sprintf("[paths]\nconfig = %q\nstate = %q\n[mail]\nurl = \"https://mail.example.com\"\n", cfgDir, filepath.Join(root, "state"))
	p := filepath.Join(root, "node.toml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p, cfgDir
}

func TestMailSeatCommands(t *testing.T) {
	cfg, cfgDir := nodeMailConfig(t)
	key := filepath.Join(cfgDir, "mail", "kiro-mac.key")
	if code, _, errs := runCLI(t, "mail", "seat", "add", "kiro-mac", "--host", "kiro", "--config", cfg); code == 0 {
		t.Fatalf("a seat without its key file was added: %s", errs)
	}
	if code, _, errs := runCLI(t, "mail", "key", "new", "--out", key); code != 0 {
		t.Fatal(errs)
	}
	if code, _, errs := runCLI(t, "mail", "seat", "add", "kiro-mac", "--host", "kiro", "--config", cfg); code != 0 {
		t.Fatalf("seat add: %s", errs)
	}
	if code, _, errs := runCLI(t, "mail", "seat", "bind", "kiro-mac", "--conversation", "sess_1", "--config", cfg); code != 0 {
		t.Fatalf("seat bind: %s", errs)
	}
	code, out, _ := runCLI(t, "mail", "seat", "list", "--config", cfg)
	if code != 0 || !strings.Contains(out, "kiro-mac\tkiro\tsess_1") {
		t.Fatalf("seat list: %q", out)
	}
	if runtime.GOOS != "windows" {
		if fi, _ := os.Stat(filepath.Join(cfgDir, "mail", "seats.json")); fi.Mode().Perm() != 0o600 {
			t.Fatalf("seats.json mode %v", fi.Mode())
		}
	}
	if code, _, _ := runCLI(t, "mail", "seat", "remove", "kiro-mac", "--config", cfg); code != 0 {
		t.Fatal("seat remove")
	}
	if _, out, _ := runCLI(t, "mail", "seat", "list", "--config", cfg); strings.Contains(out, "kiro-mac") {
		t.Fatalf("still listed: %q", out)
	}
}

func TestMailMCPKeyFilePermission(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no file modes to check (a known limit)")
	}
	cfg, cfgDir := nodeMailConfig(t)
	key := filepath.Join(cfgDir, "mail", "kiro-mac.key")
	runCLI(t, "mail", "key", "new", "--out", key)
	runCLI(t, "mail", "seat", "add", "kiro-mac", "--host", "kiro", "--config", cfg)
	raw, _ := os.ReadFile(key)
	if err := os.Chmod(key, 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, errs := runCLI(t, "mail", "mcp", "--seat", "kiro-mac", "--config", cfg)
	if code == 0 || !strings.Contains(errs, "0600") {
		t.Fatalf("a 0644 key file: %d %s", code, errs)
	}
	if strings.Contains(out+errs, strings.TrimSpace(string(raw))) {
		t.Fatal("the key shows in the output")
	}
}

func TestMailMCPPrintConfig(t *testing.T) {
	code, out, _ := runCLI(t, "mail", "mcp", "--seat", "kiro-mac", "--print-config", "kiro")
	if code != 0 || !strings.Contains(out, `"autoApprove"`) || strings.Contains(out, `"send"`) || !strings.Contains(out, `"kiro-mac"`) {
		t.Fatalf("kiro entry: %d %s", code, out)
	}
	for _, host := range []string{"cursor", "codex"} {
		if code, out, _ := runCLI(t, "mail", "mcp", "--seat", "kiro-mac", "--print-config", host); code != 0 || !strings.Contains(out, "tether-mail") {
			t.Fatalf("%s entry: %d %s", host, code, out)
		}
	}
}

// mailboxConfig writes a mailbox.toml with sockets in a short directory.
func mailboxConfig(t *testing.T) (string, config.Mailbox) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the mailbox and its mailbox.toml (unix socket paths) are for Linux and macOS")
	}
	dir, err := os.MkdirTemp("", "mb")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	body := fmt.Sprintf("[listen]\nsocket = %q\nadmin_socket = %q\n[store]\npath = %q\n",
		filepath.Join(dir, "mail.sock"), filepath.Join(dir, "admin.sock"), filepath.Join(dir, "data", "mail.db"))
	p := filepath.Join(dir, "mailbox.toml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadMailbox(p)
	if err != nil {
		t.Fatal(err)
	}
	return p, cfg
}

func TestMailboxCLIRejectsRemoteFlags(t *testing.T) {
	cfgPath, cfg := mailboxConfig(t)
	h := mail.KeyHash("tmb_" + strings.Repeat("0", 64))
	for _, extra := range [][]string{{"--node", "https://example.invalid"}, {"--relay", "https://relay.example"}, {"--node-id", "n1"}} {
		args := append([]string{"mailbox", "add", "x1", "--kind", "cloud", "--key-sha256", h, "--config", cfgPath}, extra...)
		if code, _, _ := runCLI(t, args...); code != 2 {
			t.Fatalf("%v: exit %d", extra, code)
		}
	}
	t.Setenv("TETHER_RELAY", "https://relay.example")
	if code, _, _ := runCLI(t, "mailbox", "list", "--config", cfgPath); code != 2 {
		t.Fatalf("$TETHER_RELAY: exit %d", code)
	}
	if _, err := os.Stat(cfg.Store.Path); err == nil {
		t.Fatal("a refused command touched the database")
	}
}

func TestMailboxCLINeedsServer(t *testing.T) {
	cfgPath, cfg := mailboxConfig(t)
	code, _, errs := runCLI(t, "mailbox", "status", "--config", cfgPath)
	if code != 1 || !strings.Contains(errs, "not running") {
		t.Fatalf("exit %d: %s", code, errs)
	}
	if _, err := os.Stat(cfg.Store.Path); err == nil {
		t.Fatal("the command opened the database itself")
	}
}

func TestMailboxServeAndAdmin(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("the mailbox serves on Linux and macOS")
	}
	cfgPath, cfg := mailboxConfig(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mail.Serve(ctx, cfg, "test", nil) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		c, err := net.Dial("unix", cfg.Listen.AdminSocket)
		if err == nil {
			c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the mailbox did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
	for _, fi := range []struct {
		path string
		mode os.FileMode
	}{{cfg.Listen.Socket, 0o660}, {cfg.Listen.AdminSocket, 0o600}, {cfg.Store.Path, 0o600}} {
		st, err := os.Stat(fi.path)
		if err != nil || st.Mode().Perm() != fi.mode {
			t.Fatalf("%s: %v %v", fi.path, st.Mode(), err)
		}
	}
	keyFile := filepath.Join(t.TempDir(), "grok.key")
	_, out, _ := runCLI(t, "mail", "key", "new", "--out", keyFile)
	sum := strings.Fields(out)[1]
	for _, args := range [][]string{
		{"mailbox", "add", "grok", "--kind", "cloud", "--intro", "Grok Bot", "--key-sha256", sum},
		{"mailbox", "add", "kiro-mac", "--kind", "seat", "--host", "kiro", "--intro", "Mac 上的 Kiro", "--key-sha256", strings.Repeat("ab", 32)},
		{"mailbox", "grant", "kiro-mac", "grok", "--both"},
	} {
		if code, _, errs := runCLI(t, append(args, "--config", cfgPath)...); code != 0 {
			t.Fatalf("%v: exit %d %s", args, code, errs)
		}
	}
	code, out, errs := runCLI(t, "mailbox", "list", "--config", cfgPath)
	if code != 0 || !strings.Contains(out, "grok") || !strings.Contains(out, "kiro-mac → grok") {
		t.Fatalf("list: %d %s %s", code, out, errs)
	}
	key, _ := os.ReadFile(keyFile)
	if strings.Contains(out, strings.TrimSpace(string(key))) {
		t.Fatal("the key shows in the list")
	}
	// the participants' socket answers healthz and refuses a bad key
	c, err := net.Dial("unix", cfg.Listen.Socket)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	io.WriteString(c, "GET /healthz HTTP/1.1\r\nHost: mail\r\nConnection: close\r\n\r\n")
	resp, _ := io.ReadAll(c)
	if !strings.Contains(string(resp), "200 OK") || !strings.HasSuffix(strings.TrimSpace(string(resp)), "ok") {
		t.Fatalf("healthz: %s", resp)
	}
	if code, out, _ := runCLI(t, "mailbox", "status", "--json", "--config", cfgPath); code != 0 || !strings.Contains(out, `"participants":2`) {
		t.Fatalf("status: %d %s", code, out)
	}
}
