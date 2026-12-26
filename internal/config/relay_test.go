package config

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Miks221/tether-public/internal/identity"
)

// validRelay is a relay.toml that passes, for the cases to change.
func validRelay() Relay {
	r := DefaultRelay()
	r.Listen = "127.0.0.1:7430"
	r.Host = "relay.example.com"
	r.Nodes = filepath.Join(os.TempDir(), "relay-nodes")
	return r
}

// absSocket is an absolute socket path on this platform.
func absSocket() string {
	if runtime.GOOS == "windows" {
		return `C:\tether\relay.sock`
	}
	return "/run/tether/relay.sock"
}

func TestRelayConfigRefusesNonLoopbackListen(t *testing.T) {
	for _, listen := range []string{
		"0.0.0.0:7430", "203.0.113.5:7430", "[::]:7430", "100.64.0.9:7430", "10.0.0.1:7430", ":7430",
		"localhost:7430", "127.0.0.1", "127.0.0.1:http", "[::ffff:127.0.0.1]:7430", "",
		"unix:", "unix:relay.sock", "unix:./relay.sock", "tcp:127.0.0.1:7430", "http://127.0.0.1:7430",
	} {
		r := validRelay()
		r.Listen = listen
		err := r.Validate()
		if err == nil || !strings.Contains(err.Error(), "unix socket") || !strings.Contains(err.Error(), "loopback") {
			t.Fatalf("listen %q: the error must say only a unix socket or loopback is allowed, got %v", listen, err)
		}
	}
	for _, listen := range []string{"127.0.0.1:7430", "127.0.0.1:0", "127.8.9.10:7430", "[::1]:7430", "unix:" + absSocket()} {
		r := validRelay()
		r.Listen = listen
		if err := r.Validate(); err != nil {
			t.Fatalf("listen %q rejected: %v", listen, err)
		}
	}
	r := validRelay()
	r.Listen = "unix:" + absSocket()
	if path, ok := r.UnixSocket(); !ok || path != absSocket() {
		t.Fatalf("unix socket path: %q %v", path, ok)
	}
	if _, ok := validRelay().UnixSocket(); ok {
		t.Fatal("a loopback listen is not a unix socket")
	}
}

func TestRelayConfigAdminHostAndNodes(t *testing.T) {
	if DefaultRelay().Admin != "127.0.0.1:7431" {
		t.Fatalf("default admin: %q", DefaultRelay().Admin)
	}
	cases := map[string]func(*Relay){
		"public admin":   func(r *Relay) { r.Admin = "0.0.0.0:7431" },
		"unix admin":     func(r *Relay) { r.Admin = "unix:" + absSocket() },
		"named admin":    func(r *Relay) { r.Admin = "localhost:7431" },
		"no admin":       func(r *Relay) { r.Admin = "" },
		"no host":        func(r *Relay) { r.Host = "" },
		"ip host":        func(r *Relay) { r.Host = "203.0.113.5" },
		"host with port": func(r *Relay) { r.Host = "relay.example.com:443" },
		"url host":       func(r *Relay) { r.Host = "https://relay.example.com" },
		"numeric tld":    func(r *Relay) { r.Host = "relay.123" },
		"bad label":      func(r *Relay) { r.Host = "-relay.example.com" },
		"empty label":    func(r *Relay) { r.Host = "relay..example.com" },
		"trailing dot":   func(r *Relay) { r.Host = "relay.example.com." },
		"no nodes":       func(r *Relay) { r.Nodes = "" },
	}
	for name, mutate := range cases {
		r := validRelay()
		mutate(&r)
		if err := r.Validate(); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
	r := validRelay()
	r.Admin = "[::1]:7431"
	r.Host = "Relay-1.Example.com"
	if err := r.Validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
}

func TestLoadRelay(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "relay.toml")
	body := "listen = \"127.0.0.1:7430\"\nhost = \"relay.example.com\"\nnodes = " + quote(filepath.Join(dir, "relay-nodes")) + "\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := LoadRelay(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if r.Admin != "127.0.0.1:7431" || r.Listen != "127.0.0.1:7430" || r.Host != "relay.example.com" || r.Nodes != filepath.Join(dir, "relay-nodes") {
		t.Fatalf("loaded %+v", r)
	}
	if _, err := LoadRelay(filepath.Join(dir, "absent.toml")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a missing relay.toml is an error, got %v", err)
	}
	if err := os.WriteFile(path, []byte("listen = \"0.0.0.0:7430\"\nhost = \"relay.example.com\"\nnodes = \"x\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadRelay(path); err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Fatalf("a public listen must not load: %v", err)
	}
}

func quote(s string) string { return "'" + s + "'" }

func TestNodeRelaySection(t *testing.T) {
	for _, u := range []string{"wss://relay.example.com", "wss://relay.example.com/", "wss://Relay.Example.com"} {
		n := Default()
		n.Relay.URL = u
		if err := n.Validate(); err != nil {
			t.Fatalf("url %q rejected: %v", u, err)
		}
		if n.Relay.Host() != "relay.example.com" {
			t.Fatalf("url %q: host %q", u, n.Relay.Host())
		}
	}
	for _, u := range []string{
		"ws://relay.example.com", "https://relay.example.com", "wss://203.0.113.5", "wss://[2001:db8::1]", "wss://relay.example.com:443",
		"wss://relay.example.com:", "wss://relay.example.com/relay/v1/node", "wss://relay.example.com?x=1", "wss://relay.example.com#x",
		"wss://user@relay.example.com", "wss://", "wss:relay.example.com", "relay.example.com", "wss://relay_1.example.com", "wss://relay.123",
	} {
		n := Default()
		n.Relay.URL = u
		err := n.Validate()
		if err == nil || !strings.Contains(err.Error(), "wss://") {
			t.Fatalf("url %q: %v", u, err)
		}
		if n.Relay.Host() != "" {
			t.Fatalf("url %q has no host to sign, got %q", u, n.Relay.Host())
		}
	}
	n := Default()
	if n.Relay.Host() != "" || n.Validate() != nil {
		t.Fatal("no [relay] is valid and has no host")
	}
	// every name a node takes goes into its pairing links, which devices
	// parse
	id, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"", "laptop", "书房的电脑 · 2", "  desk  ", strings.Repeat("名", MaxNodeName)} {
		n := Default()
		n.Relay = NodeRelay{URL: "wss://relay.example.com", Name: name}
		if err := n.Validate(); err != nil {
			t.Fatalf("name %q rejected: %v", name, err)
		}
		link := identity.PairLink{Node: id.ID(), Key: id.Public(), Secret: make([]byte, 16), Expiry: time.Unix(1800000000, 0), Name: n.Relay.DisplayName()}.URL(n.Relay.Host())
		if _, l, err := identity.ParsePairLink(link); err != nil || l.Name != n.Relay.DisplayName() {
			t.Fatalf("name %q: the pairing link does not parse: %v", name, err)
		}
	}
	for _, name := range []string{strings.Repeat("a", MaxNodeName+1), "a\nb", "a\x00", string([]byte{0xff}),
		"书房\u3000电脑", "a\u00a0b", "👩\u200d💻", "soft\u00adhyphen", "a\u2028b", "a\u202eb"} {
		n := Default()
		n.Relay = NodeRelay{URL: "wss://relay.example.com", Name: name}
		if err := n.Validate(); err == nil {
			t.Fatalf("name %q accepted", name)
		}
	}
	if got := (NodeRelay{Name: "  desk  "}).DisplayName(); got != "desk" {
		t.Fatalf("display name: %q", got)
	}
	host := (NodeRelay{}).DisplayName()
	if host == "" || utf8.RuneCountInString(host) > MaxNodeName {
		t.Fatalf("the default display name is the host name, at most %d characters: %q", MaxNodeName, host)
	}
	if h, err := os.Hostname(); err == nil && len(h) <= MaxNodeName && strings.TrimSpace(h) != "" && host != strings.TrimSpace(h) {
		t.Fatalf("the default display name is the host name: %q, want %q", host, h)
	}
}

func TestLoadParsesTheRelaySection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "node.toml")
	if err := os.WriteFile(path, []byte("[relay]\nurl = \"wss://relay.example.com\"\nname = \"desk\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	n, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if n.Relay.URL != "wss://relay.example.com" || n.Relay.DisplayName() != "desk" {
		t.Fatalf("relay section: %+v", n.Relay)
	}
	if err := os.WriteFile(path, []byte("[relay]\nurl = \"ws://relay.example.com\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "wss://") {
		t.Fatalf("a plain ws:// relay must not load: %v", err)
	}
}
