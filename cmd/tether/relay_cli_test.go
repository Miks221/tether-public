package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/node"
	"github.com/Miks221/tether-public/internal/relay"
)

const cliRelayHost = "relay.example.com"

// lockedBuffer is a bytes.Buffer a running command writes while the test
// reads it.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// relayCLINode is a node in this process connected to a relay on loopback,
// with a client config on its own computer.
type relayCLINode struct {
	n   *node.Node
	cfg string // config of the node's own computer
	id  string // the node's id
}

// startRelayCLINode runs a relay and a node with [relay] that reaches it,
// and points the CLI's dials through a relay at it.
func startRelayCLINode(t *testing.T) *relayCLINode {
	t.Helper()
	cfgPath, _ := writeTestConfig(t, "127.0.0.1:0")
	f, err := os.OpenFile(cfgPath, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString("\n[relay]\nurl = \"wss://" + cliRelayHost + "\"\nname = \"desk\"\n")
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	id, _, err := identity.LoadOrGenerate(cfg.IdentityPath())
	if err != nil {
		t.Fatal(err)
	}
	roster := filepath.Join(t.TempDir(), "relay-nodes")
	if err := os.WriteFile(roster, []byte(relay.RosterLine(id.ID(), id.Public(), "test")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := relay.New(config.Relay{Listen: "127.0.0.1:7430", Admin: "127.0.0.1:7431", Host: cliRelayHost, Nodes: roster}, relay.Options{})
	if err != nil {
		t.Fatal(err)
	}
	pub, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	adm, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- r.Serve(ctx, pub, adm) }()
	t.Cleanup(func() { cancel(); <-served })
	base := "ws://" + pub.Addr().String()
	prev := relayDialBase
	relayDialBase = func(host string) string {
		if host != cliRelayHost {
			t.Errorf("dial through relay %s", host)
		}
		return base
	}
	t.Cleanup(func() { relayDialBase = prev })

	n, err := node.New(cfg, node.Options{Version: "test", Logger: slog.New(slog.NewJSONHandler(io.Discard, nil)), RelayBase: base})
	if err != nil {
		t.Fatal(err)
	}
	n.SetCursor(&fakeCursor{running: true})
	n.SetHistory(sampleHistory())
	n.SetSender(&cliSender{})
	if err := n.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Close)
	client := filepath.Join(t.TempDir(), "client.toml")
	body := "[listen]\nlocal = \"" + n.LocalAddr().String() + "\"\n\n[paths]\nconfig = " + tomlString(cfg.Paths.Config) + "\nstate = " + tomlString(cfg.Paths.State) + "\n"
	if err := os.WriteFile(client, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	connected := regexp.MustCompile(`relay\s+connected`)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		_, out, _ := tether(t, "", "status", "--config", client)
		if connected.MatchString(out) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the node did not connect to the relay:\n%s", out)
		}
	}
	return &relayCLINode{n: n, cfg: client, id: id.ID()}
}

func tomlString(s string) string { return "'" + s + "'" }

var issuedLink = regexp.MustCompile(`https://relay\.example\.com/#pair=[A-Za-z0-9_-]+`)

// issueLink runs tether pair on the node's computer until it shows the
// link; the command keeps waiting for a device, and done gives its exit
// code once it stops.
func issueLink(t *testing.T, rc *relayCLINode, args ...string) (link string, out *lockedBuffer, done <-chan int) {
	t.Helper()
	out = &lockedBuffer{}
	codes := make(chan int, 1)
	go func() {
		codes <- run(append([]string{"pair", "--config", rc.cfg}, args...), strings.NewReader(""), out, out)
	}()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if m := issuedLink.FindString(out.String()); m != "" {
			return m, out, codes
		}
		select {
		case code := <-codes:
			t.Fatalf("tether pair ended with %d before a link:\n%s", code, out)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("no link:\n%s", out)
		}
	}
}

// Another computer pairs with the link tether pair shows on the node's
// computer, which reports the device; the client verbs then run on the
// node through the relay by its id alone, or with the relay named, from
// flags or the environment.
func TestCLIListOverRelay(t *testing.T) {
	rc := startRelayCLINode(t)
	mac, dev := secondComputer(t)
	link, shown, done := issueLink(t, rc)
	fp := regexp.MustCompile(`[A-Z2-7]{4}-[A-Z2-7]{4}-[A-Z2-7]{4}-[A-Z2-7]{4}`).FindString(shown.String())
	if fp == "" || !strings.Contains(shown.String(), "█") {
		t.Fatalf("tether pair shows no fingerprint or QR code:\n%s", shown)
	}
	code, out, errOut := tether(t, link+"\n", "pair", "--config", mac, "--link", "-", "--name", "test mac")
	if code != 0 || !strings.Contains(out, "paired with desk") || !strings.Contains(out, rc.id) || !strings.Contains(out, fp) {
		t.Fatalf("pair --link: %d\n%s%s", code, out, errOut)
	}
	select {
	case code := <-done:
		s := shown.String()
		if code != 0 || !strings.Contains(s, dev.ID()) || !strings.Contains(s, "test mac") || !strings.Contains(s, "with the link through the relay") || !strings.Contains(s, "exportable") {
			t.Fatalf("tether pair after the device paired: %d\n%s", code, s)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("tether pair kept waiting after the device paired")
	}
	if code, out, _ := tether(t, "", "devices", "list", "--config", rc.cfg); code != 0 || !strings.Contains(out, dev.ID()) || !strings.Contains(out, "exportable") {
		t.Fatalf("devices list: %d\n%s", code, out)
	}
	_, nodes := knownNodes(t, mac)
	if len(nodes) != 1 || nodes[0].Via != viaRelay || nodes[0].ID != rc.id || nodes[0].URL != "https://"+cliRelayHost || nodes[0].Key == "" || nodes[0].Name != "desk" {
		t.Fatalf("nodes.json: %+v", nodes)
	}

	for _, args := range [][]string{
		{"--node-id", rc.id},
		{"--relay", "https://" + cliRelayHost, "--node-id", rc.id},
		{"--relay", cliRelayHost},
		{"--node-id", rc.id, "--json"},
	} {
		code, out, errOut := tether(t, "", append([]string{"list", "--config", mac}, args...)...)
		if code != 0 || !strings.Contains(out, "Sample chat") {
			t.Fatalf("list %v: %d\n%s%s", args, code, out, errOut)
		}
		localArgs := []string{"list", "--config", rc.cfg}
		if args[len(args)-1] == "--json" {
			localArgs = append(localArgs, "--json")
		}
		if _, local, _ := tether(t, "", localArgs...); local != out {
			t.Fatalf("list %v through the relay:\n%s\non the node's computer:\n%s", args, out, local)
		}
	}
	t.Setenv("TETHER_NODE_ID", rc.id)
	if code, out, errOut := tether(t, "", "list", "--config", mac); code != 0 || !strings.Contains(out, "Sample chat") {
		t.Fatalf("list with TETHER_NODE_ID: %d\n%s%s", code, out, errOut)
	}
	t.Setenv("TETHER_NODE_ID", "")
	t.Setenv("TETHER_RELAY", cliRelayHost)
	if code, out, errOut := tether(t, "", "status", "--config", mac); code != 0 || !strings.Contains(out, "running, pid 4242") {
		t.Fatalf("status with TETHER_RELAY: %d\n%s%s", code, out, errOut)
	}
	t.Setenv("TETHER_RELAY", "")

	other := "dev_AAAAAAAAAAAAAAAAAAAAAAAA"
	if code, _, errOut := tether(t, "", "list", "--config", mac, "--node-id", other); code != 1 || !strings.Contains(errOut, "has not paired with "+other) {
		t.Fatalf("an unknown node id: %d %s", code, errOut)
	}
	if code, _, errOut := tether(t, "", "list", "--config", mac, "--node-id", "nope"); code != 2 || !strings.Contains(errOut, "--node-id") {
		t.Fatalf("a malformed node id: %d %s", code, errOut)
	}
	if code, _, errOut := tether(t, "", "list", "--config", mac, "--relay", "https://"+cliRelayHost+":8443"); code != 2 || !strings.Contains(errOut, "relay address") {
		t.Fatalf("a relay with a port: %d %s", code, errOut)
	}
	if code, _, errOut := tether(t, "", "list", "--config", mac, "--node", "http://127.0.0.1:1", "--node-id", rc.id); code != 2 || !strings.Contains(errOut, "either") {
		t.Fatalf("--node with --node-id: %d %s", code, errOut)
	}
}

// A link pairs once, and the CLI refuses links that are damaged or
// expired before it dials.
func TestCLIPairLinkOnceAndRefusesBadLinks(t *testing.T) {
	rc := startRelayCLINode(t)
	mac, _ := secondComputer(t)
	link, _, done := issueLink(t, rc, "--no-wait")
	if code := <-done; code != 0 {
		t.Fatalf("pair --no-wait: %d", code)
	}
	third, _ := secondComputer(t)
	if code, out, errOut := tether(t, "", "pair", "--config", third, "--link", link); code != 2 || !strings.Contains(errOut, "--link -") || out != "" {
		t.Fatalf("a link on the command line: %d %s%s", code, out, errOut)
	}
	// the link is the first line that is not blank: what follows is not read
	if code, out, errOut := tether(t, "\r\n  \n"+link+"\r\nnot a link\n", "pair", "--config", mac, "--link", "-"); code != 0 {
		t.Fatalf("pair --link: %d %s%s", code, out, errOut)
	}
	if code, _, errOut := tether(t, link, "pair", "--config", third, "--link", "-"); code != 1 || !strings.Contains(errOut, "was used") {
		t.Fatalf("a used link: %d %s", code, errOut)
	}
	if code, _, errOut := tether(t, "https://"+cliRelayHost+"/#pair=AAAA", "pair", "--config", third, "--link", "-"); code != 1 || !strings.Contains(errOut, "not a tether pairing link") {
		t.Fatalf("a damaged link: %d %s", code, errOut)
	}
	id, _ := identity.Generate()
	expired := identity.PairLink{Node: id.ID(), Key: id.Public(), Secret: make([]byte, 16), Expiry: time.Now().Add(-time.Minute).Truncate(time.Second), Name: "old"}.URL(cliRelayHost)
	if code, _, errOut := tether(t, expired, "pair", "--config", third, "--link", "-"); code != 1 || !strings.Contains(errOut, "expired") {
		t.Fatalf("an expired link: %d %s", code, errOut)
	}
	for _, args := range [][]string{
		{"--link", "-", "--code", "12345678"},
		{"--link", "-", "--node", "http://127.0.0.1:1"},
		{"--link", "-", "--node-id", rc.id},
		{"--code", "12345678", "--node-id", rc.id},
	} {
		if code, _, errOut := tether(t, "", append([]string{"pair", "--config", third}, args...)...); code != 2 {
			t.Fatalf("pair %v: %d %s", args, code, errOut)
		}
	}
}
