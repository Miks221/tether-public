package main

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/node"
	"github.com/Miks221/tether-public/internal/protocol"
)

// cliHistory is a made-up conversation history (nothing from a real Cursor).
type cliHistory struct {
	mu      sync.Mutex
	list    []db.Conversation
	page    db.Page
	gotID   string
	gotRead db.ReadOptions
}

func (h *cliHistory) List(context.Context, db.ListOptions) ([]db.Conversation, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]db.Conversation(nil), h.list...), nil
}

func (h *cliHistory) Read(_ context.Context, id string, opt db.ReadOptions) (db.Page, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.gotID, h.gotRead = id, opt
	return h.page, nil
}

func (h *cliHistory) lastRead() (string, db.ReadOptions) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.gotID, h.gotRead
}

func sampleHistory() *cliHistory {
	return &cliHistory{
		list: []db.Conversation{{ID: "c1", Title: "Sample chat", UpdatedAt: 1_700_000_000_000, Status: "completed"}},
		page: db.Page{Bubbles: []db.Bubble{
			{ID: "b1", RowID: 7, Role: "user", Text: "draft the README", CreatedAt: 1_700_000_000_000},
			{ID: "b2", RowID: 8, Role: "assistant", Text: "Here is a draft.\nSecond line", CreatedAt: 1_700_000_060_000},
			{ID: "b3", RowID: 9, Role: "tool", CreatedAt: 1_700_000_061_000, Tool: &db.ToolCall{Name: "read_file", Summary: "README.md", Status: "completed"}},
		}, NextAfterRowID: 9},
	}
}

// cliSender stands in for the patch bridge: every message is sent at once.
type cliSender struct {
	mu   sync.Mutex
	sent []string
}

func (s *cliSender) Connected() bool { return true }

func (s *cliSender) Send(_ context.Context, conv, text, _, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, conv+": "+text)
	return nil
}

func (s *cliSender) texts() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.sent...)
}

// remoteNode is a node in this process whose tailnet entry is served on a
// loopback test listener (listen.tailnet only admits Tailscale addresses).
type remoteNode struct {
	n      *node.Node
	cursor *fakeCursor
	hist   *cliHistory
	sender *cliSender
	cfg    string // config of the node's own computer
	url    string // what another computer passes to --node
}

func startRemoteCLINode(t *testing.T) *remoteNode {
	t.Helper()
	n, fc, cfg := startCLINode(t)
	rn := &remoteNode{n: n, cursor: fc, hist: sampleHistory(), sender: &cliSender{}, cfg: cfg}
	n.SetHistory(rn.hist)
	n.SetSender(rn.sender)
	srv := httptest.NewServer(n.RemoteHandler())
	t.Cleanup(srv.Close)
	rn.url = srv.URL
	return rn
}

// secondComputer is the config of another computer: no node runs there
// (listen.local is a free port) and tether init gave it an identity.
func secondComputer(t *testing.T) (string, *identity.Identity) {
	t.Helper()
	path, _ := writeTestConfig(t, freeAddr(t))
	if code, out, errOut := tether(t, "", "init", "--config", path); code != 0 {
		t.Fatalf("init: %d %s%s", code, out, errOut)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	id, err := identity.Load(cfg.IdentityPath())
	if err != nil {
		t.Fatal(err)
	}
	return path, id
}

var issuedCode = regexp.MustCompile(`pairing code ([0-9]{8}) `)

// issueCode runs tether pair on the node's own computer.
func issueCode(t *testing.T, nodeCfg string) string {
	t.Helper()
	code, out, errOut := tether(t, "", "pair", "--config", nodeCfg)
	m := issuedCode.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("pair: %d %s%s", code, out, errOut)
	}
	return m[1]
}

// pairWith enrols the computer of cfg with rn through tether pair --node.
func pairWith(t *testing.T, rn *remoteNode, cfg string) {
	t.Helper()
	if code, out, errOut := tether(t, "", "pair", "--config", cfg, "--node", rn.url, "--code", issueCode(t, rn.cfg)); code != 0 {
		t.Fatalf("pair --node: %d %s%s", code, out, errOut)
	}
}

// Another computer pairs with a code the node issued, then runs the client
// verbs on the node through --node; --json prints what the local path prints.
func TestRemoteCLIPairsThenRunsVerbsOnTheNode(t *testing.T) {
	rn := startRemoteCLINode(t)
	mac, id := secondComputer(t)
	code, out, errOut := tether(t, "", "pair", "--config", mac, "--node", rn.url, "--code", issueCode(t, rn.cfg), "--name", "test mac")
	if code != 0 || !strings.Contains(out, "paired with "+rn.url+" as "+id.ID()) {
		t.Fatalf("pair --node: %d\n%s%s", code, out, errOut)
	}
	if code, out, _ = tether(t, "", "devices", "list", "--config", rn.cfg); code != 0 || !strings.Contains(out, id.ID()) || !strings.Contains(out, "test mac") {
		t.Fatalf("the node does not list the device: %d\n%s", code, out)
	}

	code, out, errOut = tether(t, "", "status", "--config", mac, "--node", rn.url)
	if code != 0 || !strings.Contains(out, "running, pid 4242, version 3.23.12") || !strings.Contains(out, "c1 (db-latest)") {
		t.Fatalf("status: %d\n%s%s", code, out, errOut)
	}
	code, out, errOut = tether(t, "", "list", "--config", mac, "--node", rn.url)
	if code != 0 || !regexp.MustCompile(`completed\s+c1\s+Sample chat`).MatchString(out) {
		t.Fatalf("list: %d\n%s%s", code, out, errOut)
	}
	code, out, errOut = tether(t, "", "send", "--config", mac, "--node", rn.url, "--conversation", "c1", "hello", "from", "the", "mac")
	if code != 0 || out != "sent\n" {
		t.Fatalf("send: %d\n%s%s", code, out, errOut)
	}
	code, out, errOut = tether(t, "", "continue", "--config", mac, "--node", rn.url, "--conversation", "c1")
	if code != 0 || out != "sent\n" {
		t.Fatalf("continue: %d\n%s%s", code, out, errOut)
	}
	if got := rn.sender.texts(); len(got) != 2 || got[0] != "c1: hello from the mac" || got[1] != "c1: 继续" {
		t.Fatalf("the bridge got %q", got)
	}

	code, out, errOut = tether(t, "", "read", "--config", mac, "--node", rn.url, "--conversation", "c1")
	for _, want := range []string{"[user] ", "draft the README", "[assistant] ", "Here is a draft.\nSecond line", "[tool] ", "read_file · README.md (completed)", "--after 9"} {
		if code != 0 || !strings.Contains(out, want) {
			t.Fatalf("read lacks %q: %d\n%s%s", want, code, out, errOut)
		}
	}
	if code, _, errOut = tether(t, "", "read", "--config", mac, "--node", rn.url, "--conversation", "c1", "--after", "8", "--limit", "3"); code != 0 {
		t.Fatalf("read --after: %d %s", code, errOut)
	}
	if conv, opt := rn.hist.lastRead(); conv != "c1" || opt.AfterRowID != 8 || opt.Limit != 3 {
		t.Fatalf("read args reached the node as %q %+v", conv, opt)
	}

	// the same output as on the node's own computer; --json is the node's answer
	for _, verb := range [][]string{{"status"}, {"list"}, {"read", "--conversation", "c1"}, {"queue", "list", "--conversation", "c1"}} {
		for _, asJSON := range []bool{false, true} {
			args := append([]string{}, verb...)
			if asJSON {
				args = append(args, "--json")
			}
			_, local, _ := tether(t, "", slices.Concat(args, []string{"--config", rn.cfg})...)
			code, remote, errOut := tether(t, "", slices.Concat(args, []string{"--config", mac, "--node", rn.url})...)
			if asJSON && verb[0] == "status" {
				// grants are the caller's own by-name grants: the paired
				// computer and the node's own CLI differ there by design.
				remote, local = withoutGrants(t, remote), withoutGrants(t, local)
			}
			if code != 0 || remote != local || local == "" || (asJSON && !json.Valid([]byte(remote))) {
				t.Fatalf("%v: %d\nremote %s\nlocal  %s\n%s", args, code, remote, local, errOut)
			}
		}
	}
}

// An older tether (protocol v1) on a computer paired with the node: the node
// closes the connection with the reason before its hello, and the CLI prints
// the reason as the node sent it. This CLI's hello stands in for the old one.
func TestV1ClientGetsTheReason(t *testing.T) {
	rn := startRemoteCLINode(t)
	mac, _ := secondComputer(t)
	pairWith(t, rn, mac)
	versions := helloVersions
	helloVersions = []int{1}
	t.Cleanup(func() { helloVersions = versions })
	code, out, errOut := tether(t, "", "status", "--config", mac, "--node", rn.url)
	want := "tether status: the node at " + rn.url + " closed the connection: protocol: this node speaks v2; reload the page or update tether\n"
	if code != 1 || out != "" || errOut != want {
		t.Fatalf("v1 client: %d %q\ngot  %q\nwant %q", code, out, errOut, want)
	}
}

// nodeIDOf is the id the node whose computer has config cfgPath names
// itself with: that of its identity.
func nodeIDOf(t *testing.T, cfgPath string) string {
	t.Helper()
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	id, err := identity.Load(cfg.IdentityPath())
	if err != nil {
		t.Fatal(err)
	}
	return id.ID()
}

// knownNodes reads the nodes.json of the computer with config cfgPath.
func knownNodes(t *testing.T, cfgPath string) (string, []knownNode) {
	t.Helper()
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	path := cfg.NodesPath()
	raw, err := os.ReadFile(path)
	if err != nil {
		return path, nil
	}
	var list []knownNode
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	if fi, err := os.Stat(path); err != nil || (fi.Mode().Perm()&0o077 != 0 && os.PathSeparator == '/') {
		t.Fatalf("nodes.json mode: %v %v", fi, err)
	}
	return path, list
}

// The node's id is recorded per URL in nodes.json: by tether pair --node, or
// from the first hello on a computer paired before nodes named themselves.
// A node at that URL that names itself otherwise is sent nothing until this
// computer pairs with it again.
func TestRemoteCLIPinsTheNodeID(t *testing.T) {
	rn := startRemoteCLINode(t)
	mac, _ := secondComputer(t)
	pairWith(t, rn, mac)
	want := []knownNode{{URL: rn.url, ID: nodeIDOf(t, rn.cfg), Via: "direct"}}
	path, got := knownNodes(t, mac)
	if !slices.Equal(got, want) {
		t.Fatalf("after pairing: %+v", got)
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := tether(t, "", "status", "--config", mac, "--node", rn.url); code != 0 {
		t.Fatalf("paired before node ids: %d %s", code, errOut)
	}
	if _, got = knownNodes(t, mac); !slices.Equal(got, want) {
		t.Fatalf("after the first hello: %+v", got)
	}

	if err := os.WriteFile(path, []byte(`[{"url":"`+rn.url+`","id":"`+fakeNodeID+`","via":"direct"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := tether(t, "", "send", "--config", mac, "--node", rn.url, "--conversation", "c1", "not for this node")
	if code != 1 || out != "" || !strings.Contains(errOut, "names itself "+want[0].ID+", but this computer paired with "+fakeNodeID+" there, so nothing was sent") ||
		!strings.Contains(errOut, "pair with it again: tether pair --node "+rn.url+" --code CODE") {
		t.Fatalf("another node at the URL: %d %q %s", code, out, errOut)
	}
	if got := rn.sender.texts(); len(got) != 0 {
		t.Fatalf("the node got %q", got)
	}
	pairWith(t, rn, mac)
	if _, got = knownNodes(t, mac); !slices.Equal(got, want) {
		t.Fatalf("after pairing again: %+v", got)
	}
	if code, out, errOut = tether(t, "", "send", "--config", mac, "--node", rn.url, "--conversation", "c1", "for this node"); code != 0 || out != "sent\n" {
		t.Fatalf("send after pairing again: %d %s%s", code, out, errOut)
	}

	if err := os.WriteFile(path, []byte(`{broken`), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut = tether(t, "", "send", "--config", mac, "--node", rn.url, "--conversation", "c1", "not sent either"); code != 1 || !strings.Contains(errOut, "node ids: ") {
		t.Fatalf("unreadable nodes.json: %d %s", code, errOut)
	}
	if got := rn.sender.texts(); len(got) != 1 || got[0] != "c1: for this node" {
		t.Fatalf("the node got %q", got)
	}
}

// Spec: 未配对设备 — a device the node does not know, and one revoked after
// pairing, are refused; the CLI says how to pair.
func TestRemoteCLIRefusesUnknownAndRevokedDevices(t *testing.T) {
	rn := startRemoteCLINode(t)
	stranger, _ := secondComputer(t)
	code, _, errOut := tether(t, "", "status", "--config", stranger, "--node", rn.url)
	if code != 1 || !strings.HasPrefix(errOut, "tether status: unauthorized: ") || !strings.Contains(errOut, "tether pair --node") {
		t.Fatalf("unknown device: %d %s", code, errOut)
	}

	mac, id := secondComputer(t)
	pairWith(t, rn, mac)
	if code, _, errOut = tether(t, "", "list", "--config", mac, "--node", rn.url); code != 0 {
		t.Fatalf("paired device: %d %s", code, errOut)
	}
	if code, _, errOut = tether(t, "", "devices", "revoke", id.ID(), "--config", rn.cfg); code != 0 {
		t.Fatalf("revoke: %d %s", code, errOut)
	}
	code, _, errOut = tether(t, "", "list", "--config", mac, "--node", rn.url)
	if code != 1 || !strings.HasPrefix(errOut, "tether list: unauthorized: ") || !strings.Contains(errOut, "tether pair --node") {
		t.Fatalf("revoked device: %d %s", code, errOut)
	}
}

// Spec: 配对码复用 — a wrong code and a used one fail; the code is never
// echoed; a malformed code is refused before anything is sent.
func TestRemoteCLIPairingCodeWrongOrReused(t *testing.T) {
	rn := startRemoteCLINode(t)
	first, firstID := secondComputer(t)
	code, _, errOut := tether(t, "", "pair", "--config", first, "--node", rn.url, "--code", "00000000")
	if code != 1 || !strings.HasPrefix(errOut, "tether pair: unauthorized: ") || strings.Contains(errOut, "00000000") {
		t.Fatalf("wrong code: %d %s", code, errOut)
	}
	pairingCode := issueCode(t, rn.cfg)
	if code, _, errOut = tether(t, "", "pair", "--config", first, "--node", rn.url, "--code", pairingCode); code != 0 {
		t.Fatalf("first use: %d %s", code, errOut)
	}
	second, secondID := secondComputer(t)
	code, _, errOut = tether(t, "", "pair", "--config", second, "--node", rn.url, "--code", pairingCode)
	if code != 1 || !strings.Contains(errOut, "unauthorized") || strings.Contains(errOut, pairingCode) {
		t.Fatalf("reused code: %d %s", code, errOut)
	}
	_, out, _ := tether(t, "", "devices", "list", "--config", rn.cfg, "--json")
	if !strings.Contains(out, firstID.ID()) || strings.Contains(out, secondID.ID()) {
		t.Fatalf("roster after the reused code:\n%s", out)
	}

	dead := "http://" + freeAddr(t)
	for _, bad := range []string{"1234", "abcdefgh", "123456789", "1234 5678"} {
		code, _, errOut := tether(t, "", "pair", "--config", second, "--node", dead, "--code", bad)
		if code != 2 || !strings.Contains(errOut, "8 digits") {
			t.Fatalf("code %q: %d %s", bad, code, errOut)
		}
	}
	for _, args := range [][]string{
		{"pair", "--config", second, "--code", "12345678"},                      // no node to pair with
		{"pair", "--config", second, "--node", dead, "--name", "x"},             // --name without --code
		{"pair", "--config", second, "--node", dead, "--code", "12345678", "x"}, // stray argument
		{"pair", "--config", second, "--node", dead, "--code", "12345678", "--name", strings.Repeat("n", 65)},
	} {
		if code, _, errOut := tether(t, "", args...); code != 2 || strings.Contains(errOut, "cannot reach") {
			t.Fatalf("%v: %d %s", args, code, errOut)
		}
	}
}

// devices list / revoke and issuing a pairing code only exist on the node's
// own computer: --node and TETHER_NODE are refused before anything is sent.
func TestRemoteCLILocalOnlyVerbsRefuseANode(t *testing.T) {
	cfg, _ := writeTestConfig(t, freeAddr(t))
	dead := "http://" + freeAddr(t)
	dev := "dev_AAAAAAAAAAAAAAAAAAAAAAAA"
	// pair without --code or --link issues a code and a link, and waits
	// for the device with pair.wait: all local-only
	for _, target := range []struct{ flag, value, env string }{
		{"--node", dead, "TETHER_NODE"},
		{"--relay", "https://relay.example.com", "TETHER_RELAY"},
		{"--node-id", dev, "TETHER_NODE_ID"},
	} {
		for _, args := range [][]string{
			{"devices", "list", "--config", cfg, target.flag, target.value},
			{"devices", "revoke", "--config", cfg, target.flag, target.value, dev},
			{"devices", "revoke", dev, "--config", cfg, target.flag, target.value},
			{"devices", "revoke", "--config", cfg, target.flag, target.value},
			{"pair", "--config", cfg, target.flag, target.value},
			{"cursor", "reload", "--config", cfg, target.flag, target.value},
			{"cursor", "inspect", "--config", cfg, target.flag, target.value},
		} {
			code, _, errOut := tether(t, "", args...)
			if code != 2 || !strings.Contains(errOut, target.flag+" is not accepted") || !strings.Contains(errOut, "own computer") {
				t.Fatalf("%v: %d %s", args, code, errOut)
			}
		}
		t.Setenv(target.env, target.value)
		for _, args := range [][]string{
			{"devices", "list", "--config", cfg},
			{"devices", "revoke", dev, "--config", cfg},
			{"pair", "--config", cfg},
			{"cursor", "reload", "--config", cfg},
			{"cursor", "inspect", "--config", cfg},
		} {
			code, _, errOut := tether(t, "", args...)
			if code != 2 || !strings.Contains(errOut, target.env+" is set") || !strings.Contains(errOut, "own computer") {
				t.Fatalf("%v with %s: %d %s", args, target.env, code, errOut)
			}
		}
		t.Setenv(target.env, "")
	}
}

// TETHER_NODE names the node when --node is empty; the flag wins.
func TestRemoteCLINodeFromTheEnvironment(t *testing.T) {
	rn := startRemoteCLINode(t)
	mac, _ := secondComputer(t)
	pairWith(t, rn, mac)
	dead := "http://" + freeAddr(t)

	t.Setenv("TETHER_NODE", rn.url)
	// no node runs on the second computer: only the remote one can answer
	if code, out, errOut := tether(t, "", "status", "--config", mac); code != 0 || !strings.Contains(out, "running, pid 4242") {
		t.Fatalf("TETHER_NODE: %d %s%s", code, out, errOut)
	}
	if code, _, errOut := tether(t, "", "status", "--config", mac, "--node", dead); code != 1 || !strings.Contains(errOut, "cannot reach the node at "+dead) {
		t.Fatalf("--node over TETHER_NODE: %d %s", code, errOut)
	}
	t.Setenv("TETHER_NODE", dead)
	if code, out, errOut := tether(t, "", "status", "--config", mac, "--node", rn.url); code != 0 || !strings.Contains(out, "running, pid 4242") {
		t.Fatalf("--node over a dead TETHER_NODE: %d %s%s", code, out, errOut)
	}
	// with neither, the CLI talks to the node on this computer, as before
	t.Setenv("TETHER_NODE", "")
	if code, _, errOut := tether(t, "", "status", "--config", mac); code != 1 || !strings.Contains(errOut, "node is not running") {
		t.Fatalf("local: %d %s", code, errOut)
	}
}

// https:// checks the node's certificate before anything is sent: an
// untrusted one fails and the pairing code stays usable.
func TestRemoteCLIOverHTTPSChecksTheCertificate(t *testing.T) {
	rn := startRemoteCLINode(t)
	srv := httptest.NewUnstartedServer(rn.n.RemoteHandler())
	srv.Config.ErrorLog = log.New(io.Discard, "", 0) // the refused handshakes below
	srv.StartTLS()
	t.Cleanup(srv.Close)
	mac, id := secondComputer(t)
	pairingCode := issueCode(t, rn.cfg)
	code, _, errOut := tether(t, "", "pair", "--config", mac, "--node", srv.URL, "--code", pairingCode)
	if code != 1 || !strings.Contains(errOut, "certificate") {
		t.Fatalf("untrusted certificate: %d %s", code, errOut)
	}
	if code, _, errOut = tether(t, "", "status", "--config", mac, "--node", srv.URL); code != 1 || !strings.Contains(errOut, "certificate") {
		t.Fatalf("untrusted certificate on /ws: %d %s", code, errOut)
	}

	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	remoteRoots = roots
	t.Cleanup(func() { remoteRoots = nil })
	code, out, errOut := tether(t, "", "pair", "--config", mac, "--node", srv.URL, "--code", pairingCode)
	if code != 0 || !strings.Contains(out, id.ID()) {
		t.Fatalf("trusted certificate: %d %s%s", code, out, errOut)
	}
	if code, out, errOut = tether(t, "", "status", "--config", mac, "--node", srv.URL); code != 0 || !strings.Contains(out, "running, pid 4242") {
		t.Fatalf("status over https: %d %s%s", code, out, errOut)
	}

	// the wrong scheme, or the node's loopback entry instead of its tailnet one
	plain := "https://" + strings.TrimPrefix(rn.url, "http://")
	for u, want := range map[string]string{
		"http://" + strings.TrimPrefix(srv.URL, "https://"): "serves HTTPS",
		plain:                                 "cannot reach the node at " + plain + ": ",
		"http://" + rn.n.LocalAddr().String(): "answered HTTP 404: is it the tailnet entry",
	} {
		if code, _, errOut := tether(t, "", "status", "--config", mac, "--node", u); code != 1 || !strings.Contains(errOut, want) {
			t.Fatalf("%s: %d %s", u, code, errOut)
		}
	}
}

// With --node the workspace is a path on the node's computer: it goes to the
// node as typed, not resolved against this computer's working directory.
func TestRemoteCLINewPassesTheWorkspaceAsTyped(t *testing.T) {
	rn := startRemoteCLINode(t)
	mac, _ := secondComputer(t)
	pairWith(t, rn, mac)
	code, _, errOut := tether(t, "", "new", "--config", mac, "--node", rn.url, "--workspace", "relative-dir", "--prompt", "draft")
	if code != 1 || !strings.Contains(errOut, "tether new: bad_request: workspace must be an existing absolute local folder") {
		t.Fatalf("relative workspace: %d %s", code, errOut)
	}
	ws := t.TempDir()
	code, out, errOut := tether(t, "", "new", "--config", mac, "--node", rn.url, "--workspace", ws, "--prompt", "draft the README")
	if code != 0 || !strings.HasPrefix(out, "ok") {
		t.Fatalf("new: %d %s%s", code, out, errOut)
	}
	rn.cursor.mu.Lock()
	defer rn.cursor.mu.Unlock()
	if len(rn.cursor.opened) != 0 || len(rn.cursor.urls) != 1 || !strings.Contains(rn.cursor.urls[0], "workspace="+url.QueryEscape(filepath.Base(ws))) {
		t.Fatalf("opened %v, deeplinks %v", rn.cursor.opened, rn.cursor.urls)
	}
}

func TestRemoteCLIWithoutAnIdentity(t *testing.T) {
	rn := startRemoteCLINode(t)
	cfg, _ := writeTestConfig(t, freeAddr(t)) // no tether init on this computer
	for _, args := range [][]string{{"status"}, {"pair", "--code", "12345678"}} {
		code, _, errOut := tether(t, "", append(args, "--config", cfg, "--node", rn.url)...)
		if code != 1 || !strings.Contains(errOut, "run tether init first") {
			t.Fatalf("%v: %d %s", args, code, errOut)
		}
	}
}

func TestRemoteCLIRejectsMalformedNodeURLs(t *testing.T) {
	cfg, _ := writeTestConfig(t, freeAddr(t))
	for _, u := range []string{
		"100.64.0.9:7420", "ftp://host:21", "wss://host:7420", "https://host:7420/ws", "https://user:secret@host:7420",
		"https://host:7420?x=1", "https://host:7420#x", "https://:7420", "http://host:notaport", "http://host:0", "http://host:",
	} {
		code, _, errOut := tether(t, "", "status", "--config", cfg, "--node", u)
		if code != 2 || !strings.Contains(errOut, "https://host:port") || strings.Contains(errOut, "secret") {
			t.Fatalf("%q: %d %s", u, code, errOut)
		}
	}
	t.Setenv("TETHER_NODE", "host:7420")
	if code, _, errOut := tether(t, "", "list", "--config", cfg); code != 2 || !strings.Contains(errOut, "TETHER_NODE") {
		t.Fatalf("TETHER_NODE: %d %s", code, errOut)
	}
}

// tether read on the node's own computer: one block per message, oldest
// first; text that would drive the terminal is defused.
func TestCLIReadPrintsTheConversation(t *testing.T) {
	n, _, cfg := startCLINode(t)
	h := sampleHistory()
	h.page.Bubbles[1].Text = "line one\r\nline two \x1b[31mred\x1b[0m\x07"
	n.SetHistory(h)
	code, out, errOut := tether(t, "", "read", "--config", cfg, "--conversation", "c1")
	if code != 0 || !regexp.MustCompile(`(?s)^\[user\] .*draft the README\n\n\[assistant\] .*line one\nline two .*red.*\n\n\[tool\] .*read_file · README.md \(completed\)\n`).MatchString(out) {
		t.Fatalf("read: %d\n%s%s", code, out, errOut)
	}
	if strings.ContainsAny(out, "\x1b\x07\r") {
		t.Fatalf("control characters reached the terminal: %q", out)
	}
	if conv, opt := h.lastRead(); conv != "c1" || opt.AfterRowID != 0 || opt.Limit != 0 {
		t.Fatalf("defaults: %q %+v", conv, opt)
	}

	h.mu.Lock()
	h.page = db.Page{Bubbles: []db.Bubble{}, NextAfterRowID: 9}
	h.mu.Unlock()
	if code, out, _ = tether(t, "", "read", "--config", cfg, "--conversation", "c1"); code != 0 || out != "no messages\n" {
		t.Fatalf("empty: %d %q", code, out)
	}
	if code, out, _ = tether(t, "", "read", "--config", cfg, "--conversation", "c1", "--after", "9"); code != 0 || out != "no new messages\n" {
		t.Fatalf("empty after: %d %q", code, out)
	}
	for _, args := range [][]string{
		{"read", "--config", cfg},
		{"read", "--config", cfg, "--conversation", "c1", "--limit", "-1"},
		{"read", "--config", cfg, "--conversation", "c1", "--after", "-1"},
		{"read", "--config", cfg, "--conversation", "c1", "extra"},
	} {
		if code, _, _ := tether(t, "", args...); code != 2 {
			t.Fatalf("%v: exit %d, want usage error 2", args, code)
		}
	}
}

// http:// carries the pairing code, message text and history in the clear:
// it only goes to a tailnet address, where WireGuard carries it, or to
// loopback. Anything else is refused before connecting, so the code stays
// usable.
func TestRemoteCLIPlainHTTPStaysOnTheTailnet(t *testing.T) {
	rn := startRemoteCLINode(t)
	mac, id := secondComputer(t)
	pairingCode := issueCode(t, rn.cfg)
	off := "http://192.0.2.1:7420" // TEST-NET-1; refused before a packet is sent
	for _, args := range [][]string{
		{"pair", "--config", mac, "--node", off, "--code", pairingCode},
		{"status", "--config", mac, "--node", off},
	} {
		code, _, errOut := tether(t, "", args...)
		if code != 1 || !strings.Contains(errOut, off+" would connect to 192.0.2.1:7420, off the tailnet") ||
			!strings.Contains(errOut, "use https://<machine>.<tailnet>.ts.net:PORT") || strings.Contains(errOut, pairingCode) {
			t.Fatalf("%v: %d %s", args, code, errOut)
		}
	}
	t.Setenv("TETHER_NODE", off)
	if code, _, errOut := tether(t, "", "list", "--config", mac); code != 1 || !strings.Contains(errOut, "off the tailnet") {
		t.Fatalf("TETHER_NODE: %d %s", code, errOut)
	}
	t.Setenv("TETHER_NODE", "")
	code, out, errOut := tether(t, "", "pair", "--config", mac, "--node", rn.url, "--code", pairingCode)
	if code != 0 || !strings.Contains(out, id.ID()) {
		t.Fatalf("the code after the refusals: %d %s%s", code, out, errOut)
	}
}

// shortRemoteTimeouts shortens both time limits of the remote mode for one
// test.
func shortRemoteTimeouts(t *testing.T, d time.Duration) {
	t.Helper()
	dial, call := remoteDialTimeout, remoteCallTimeout
	remoteDialTimeout, remoteCallTimeout = d, d
	t.Cleanup(func() { remoteDialTimeout, remoteCallTimeout = dial, call })
}

// fakeEntry serves h on loopback in place of a node's tailnet entry.
func fakeEntry(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv.URL
}

// fakeWS is a GET /ws handler: it upgrades and runs talk, then reads until
// the CLI goes, so the CLI decides when the connection ends.
func fakeWS(talk func(context.Context, *websocket.Conn)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer ws.CloseNow()
		ctx := context.Background()
		talk(ctx, ws)
		for {
			if _, _, err := ws.Read(ctx); err != nil {
				return
			}
		}
	}
}

// fakeNodeID is the id a fake node names itself with.
const fakeNodeID = "dev_FAKEFAKEFAKEFAKEFAKEFAKE"

// helloBack reads the CLI's hello and answers with h.
func helloBack(ctx context.Context, ws *websocket.Conn, h protocol.Hello) {
	var theirs protocol.Hello
	if wsjson.Read(ctx, ws, &theirs) == nil {
		_ = wsjson.Write(ctx, ws, h)
	}
}

// The two time limits: one up to the node's hello, one for each request's
// answer.
func TestRemoteCLITimesOut(t *testing.T) {
	shortRemoteTimeouts(t, 500*time.Millisecond)
	mac, _ := secondComputer(t)
	noHello := fakeEntry(t, fakeWS(func(context.Context, *websocket.Conn) {}))
	code, _, errOut := tether(t, "", "status", "--config", mac, "--node", noHello)
	if code != 1 || !strings.Contains(errOut, "the node at "+noHello+" did not answer within 500ms") {
		t.Fatalf("no hello: %d %s", code, errOut)
	}

	var asked atomic.Bool
	noAnswer := fakeEntry(t, fakeWS(func(ctx context.Context, ws *websocket.Conn) {
		helloBack(ctx, ws, protocol.NewNodeHello(fakeNodeID, "fake"))
		var req protocol.Request
		if wsjson.Read(ctx, ws, &req) == nil && req.Action == "cursor.status" {
			asked.Store(true)
		}
	}))
	code, _, errOut = tether(t, "", "status", "--config", mac, "--node", noAnswer)
	if code != 1 || !asked.Load() || !strings.Contains(errOut, "the node at "+noAnswer+" did not answer within 500ms") {
		t.Fatalf("no answer: %d asked=%v %s", code, asked.Load(), errOut)
	}
}

// Answers a node gives besides the expected ones, or a server posing as a
// node: each has its own message and exit code 1.
func TestRemoteCLIOddAnswers(t *testing.T) {
	shortRemoteTimeouts(t, 10*time.Second) // a regression fails fast instead of waiting 90 s
	mac, id := secondComputer(t)
	busy := fakeEntry(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":{"code":"unavailable","message":"too many connections; try again later"}}`+"\n")
	})
	future := fakeEntry(t, fakeWS(func(ctx context.Context, ws *websocket.Conn) {
		helloBack(ctx, ws, protocol.Hello{Kind: protocol.KindHello, Versions: []int{99}})
	}))
	notHello := fakeEntry(t, fakeWS(func(ctx context.Context, ws *websocket.Conn) {
		var h protocol.Hello
		if wsjson.Read(ctx, ws, &h) == nil {
			_ = wsjson.Write(ctx, ws, protocol.ErrResponse("x", protocol.CodeUnauthorized, ""))
		}
	}))
	for u, want := range map[string]string{
		busy:     "tether status: unavailable: too many connections; try again later\n",
		future:   fmt.Sprintf("tether status: the node at %s speaks protocol versions [99], this tether [%d]: update the older one\n", future, protocol.Version),
		notHello: "tether status: " + notHello + " did not answer with a hello: is it a tether node?\n",
	} {
		if code, out, errOut := tether(t, "", "status", "--config", mac, "--node", u); code != 1 || out != "" || errOut != want {
			t.Fatalf("%s: %d %q\ngot  %q\nwant %q", u, code, out, errOut, want)
		}
	}

	other, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	impostor := fakeEntry(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"device_id":%q,"grants":["cursor.status"]}`+"\n", other.ID())
	})
	code, out, errOut := tether(t, "", "pair", "--config", mac, "--node", impostor, "--code", "12345678")
	if want := fmt.Sprintf("the node enrolled device %q, but this device is %s", other.ID(), id.ID()); code != 1 || out != "" || !strings.Contains(errOut, want) {
		t.Fatalf("another device id: %d %q %s", code, out, errOut)
	}
}

// A server that answers like a node but does not name itself, in its hello
// (no node id, or one with control characters) or in its pairing answer, is
// sent nothing more, and nothing is recorded in nodes.json.
func TestRemoteCLIRefusesANodeThatDoesNotNameItself(t *testing.T) {
	shortRemoteTimeouts(t, 10*time.Second)
	mac, id := secondComputer(t)
	for what, h := range map[string]protocol.Hello{
		"no node id":                        {Kind: protocol.KindHello, Versions: []int{protocol.Version}, Software: "fake"},
		"a node id with control characters": protocol.NewNodeHello(fakeNodeID+"\x1b[2J", "fake"),
	} {
		asked := make(chan bool, 1)
		u := fakeEntry(t, fakeWS(func(ctx context.Context, ws *websocket.Conn) {
			helloBack(ctx, ws, h)
			var req protocol.Request
			asked <- wsjson.Read(ctx, ws, &req) == nil
		}))
		code, out, errOut := tether(t, "", "status", "--config", mac, "--node", u)
		if want := "tether status: " + u + " did not name itself in its hello: is it a tether node?\n"; code != 1 || out != "" || errOut != want {
			t.Fatalf("%s: %d %q\ngot  %q\nwant %q", what, code, out, errOut, want)
		}
		select {
		case sent := <-asked:
			if sent {
				t.Fatalf("%s: the fake node got a request", what)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: the connection stays open", what)
		}
	}

	nameless := fakeEntry(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"device_id":%q,"grants":["cursor.status"]}`+"\n", id.ID())
	})
	code, out, errOut := tether(t, "", "pair", "--config", mac, "--node", nameless, "--code", "12345678")
	if want := "tether pair: the node at " + nameless + " enrolled this device without saying its node id: update tether on that computer\n"; code != 1 || out != "" || errOut != want {
		t.Fatalf("pairing answer without a node id: %d %q\ngot  %q\nwant %q", code, out, errOut, want)
	}
	if path, _ := knownNodes(t, mac); !fileMissing(path) {
		t.Fatalf("%s was written", path)
	}
}

// fileMissing reports whether nothing is at path.
func fileMissing(path string) bool {
	_, err := os.Stat(path)
	return errors.Is(err, os.ErrNotExist)
}

// Errors, close reasons, chat titles and queue previews come from the node
// and from chats: text that would drive the terminal is defused, the same
// way on the node's own computer and through --node.
func TestRemoteCLIDefusesControlCharacters(t *testing.T) {
	shortRemoteTimeouts(t, 10*time.Second)
	mac, _ := secondComputer(t)
	refusing := fakeEntry(t, fakeWS(func(ctx context.Context, ws *websocket.Conn) {
		helloBack(ctx, ws, protocol.NewNodeHello(fakeNodeID, "fake"))
		var req protocol.Request
		if wsjson.Read(ctx, ws, &req) == nil {
			_ = wsjson.Write(ctx, ws, protocol.ErrResponse(req.ID, "bad_request\x1b[2J", "no \x1b]0;owned\x07 such thing"))
		}
	}))
	closing := fakeEntry(t, fakeWS(func(ctx context.Context, ws *websocket.Conn) {
		helloBack(ctx, ws, protocol.NewNodeHello(fakeNodeID, "fake"))
		var req protocol.Request
		if wsjson.Read(ctx, ws, &req) == nil {
			_ = ws.Close(websocket.StatusPolicyViolation, "bye \x1b[2J")
		}
	}))
	busy := fakeEntry(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":{"code":"unavailable","message":"full \u001b[5m"}}`)
	})
	for u, want := range map[string]string{
		refusing: "tether status: bad_request\uFFFD[2J: no \uFFFD]0;owned\uFFFD such thing\n",
		closing:  "tether status: the node at " + closing + " closed the connection: bye \uFFFD[2J\n",
		busy:     "tether status: unavailable: full \uFFFD[5m\n",
	} {
		if code, _, errOut := tether(t, "", "status", "--config", mac, "--node", u); code != 1 || errOut != want {
			t.Fatalf("%s: %d\ngot  %q\nwant %q", u, code, errOut, want)
		}
	}
	pairing := fakeEntry(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"code":"unauthorized","message":"slow down \u0007"}}`)
	})
	if code, _, errOut := tether(t, "", "pair", "--config", mac, "--node", pairing, "--code", "12345678"); code != 1 || errOut != "tether pair: unauthorized: slow down \uFFFD\n" {
		t.Fatalf("pair: %d %q", code, errOut)
	}

	rn := startRemoteCLINode(t)
	pairWith(t, rn, mac)
	rn.hist.mu.Lock()
	rn.hist.list[0].Title = "Sample \x1b[2J chat\x07"
	rn.hist.mu.Unlock()
	// a generating conversation queues what is sent to it
	if _, err := rn.n.Hook(context.Background(), "afterAgentThought", json.RawMessage(`{"conversation_id":"c1","generation_id":"g1","text":"t"}`)); err != nil {
		t.Fatal(err)
	}
	if code, out, errOut := tether(t, "", "send", "--config", mac, "--node", rn.url, "--conversation", "c1", "queued \x1b]0;owned\x07 text"); code != 0 || !strings.Contains(out, "queued at position 1") {
		t.Fatalf("send: %d %s%s", code, out, errOut)
	}
	for verb, want := range map[string]string{"list": "Sample \uFFFD[2J chat\uFFFD", "queue": "queued \uFFFD]0;owned\uFFFD text"} {
		args := []string{verb}
		if verb == "queue" {
			args = []string{"queue", "list", "--conversation", "c1"}
		}
		_, local, _ := tether(t, "", slices.Concat(args, []string{"--config", rn.cfg})...)
		code, remote, errOut := tether(t, "", slices.Concat(args, []string{"--config", mac, "--node", rn.url})...)
		if code != 0 || remote != local || !strings.Contains(remote, want) || strings.ContainsAny(remote, "\x1b\x07") {
			t.Fatalf("%v: %d\nremote %q\nlocal  %q\n%s", args, code, remote, local, errOut)
		}
	}
}

func TestPathBaseSplitsEitherSeparator(t *testing.T) {
	for in, want := range map[string]string{
		`C:\Users\me\code\tether`:  "tether",
		`C:\Users\me\code\tether\`: "tether",
		"/Users/me/code/tether":    "tether",
		"/Users/me/code/tether/":   "tether",
		`\\server\share\proj`:      "proj",
		"proj":                     "proj",
		`C:\`:                      "C:",
	} {
		if got := pathBase(in); got != want {
			t.Errorf("pathBase(%q) = %q, want %q", in, got, want)
		}
	}
}

// withoutGrants drops the top-level grants of a status --json answer.
func withoutGrants(t *testing.T, s string) string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		return s
	}
	delete(m, "grants")
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
