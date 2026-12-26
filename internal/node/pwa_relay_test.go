//go:build uicheck

package node

// The phone PWA as the relay serves it (design D6, D9; test plan #17–#21),
// in a headless Edge or Chrome over the DevTools protocol, against a real
// relay and real nodes on loopback ports. The page is opened on the relay's
// http address; a pairing link's #pair= fragment is pasted onto that, never
// opened on the link's own host. Run with
//
//	go test -tags uicheck -run TestPWA -count=1 -timeout 10m ./internal/node/
//
// Screenshots land in $TETHER_UICHECK_OUT (default: a temporary directory),
// named relay-*. Every text in this file is made up.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/relay"
)

const (
	relayDevice  = "测试手机"
	relayOffline = "synthetic bubble saved while the computer was offline"
	relayWaitFor = 25 * time.Second // a reconnect after the page's backoff grew
)

// relayNode is one node of a relayRig, with a fake Cursor, a history whose
// titles carry its name and a fake bridge.
type relayNode struct {
	name string
	id   *identity.Identity
	n    *Node
	logs *syncBuffer
	fb   *fakeBridge
	hist *lockedHistory
	// hold, while set, keeps the bridge from answering a send
	mu   sync.Mutex
	hold chan struct{}
}

// startRelayRig runs a relay and one connected node per name.
func startRelayRig(t *testing.T, names ...string) (*testRelay, []*relayNode) {
	t.Helper()
	nodes := make([]*relayNode, len(names))
	ids := make([]*identity.Identity, len(names))
	dirs := make([]string, len(names))
	for i := range names {
		dirs[i] = filepath.Join(t.TempDir(), "config")
		id, _, err := identity.LoadOrGenerate(config.Node{Paths: config.Paths{Config: dirs[i]}}.IdentityPath())
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = id
	}
	rel := startTestRelay(t, "127.0.0.1:0", ids...)
	for i, name := range names {
		n, logs := startBridgeNodeLogging(t, slog.LevelInfo, Options{RelayBase: "ws://" + rel.addr, relayBackoffMin: 50 * time.Millisecond}, func(c *config.Node) {
			c.Paths.Config = dirs[i]
			c.Relay = config.NodeRelay{URL: "wss://" + relayTestHost, Name: name}
		})
		n.SetCursor(&fakeCursor{running: true, pid: 4242 + i})
		n.newChatDelay = 0
		rn := &relayNode{name: name, id: ids[i], n: n, logs: logs, hist: &lockedHistory{h: newUIHistory()}}
		for j := range rn.hist.h.list {
			rn.hist.h.list[j].Title = name + " " + rn.hist.h.list[j].Title
		}
		n.SetHistory(rn.hist)
		fb, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{WindowID: 1, Version: "3.23.12"})
		if err != nil {
			t.Fatal(err)
		}
		fb.mu.Lock()
		fb.reply = func(op string, _ json.RawMessage) (any, string) {
			rn.mu.Lock()
			hold := rn.hold
			rn.mu.Unlock()
			if op == "send" && hold != nil {
				<-hold
			}
			return map[string]bool{"done": true}, ""
		}
		fb.mu.Unlock()
		rn.fb = fb
		waitFor(t, time.Second, n.br.Connected)
		waitUntil(t, name+" connects to the relay", 5*time.Second, func() bool { return n.relay.status().Connected })
		nodes[i] = rn
	}
	return rel, nodes
}

// holdSends keeps the bridge from answering sends until the returned func
// is called (or the test ends).
func (rn *relayNode) holdSends(t *testing.T) func() {
	hold := make(chan struct{})
	rn.mu.Lock()
	rn.hold = hold
	rn.mu.Unlock()
	var once sync.Once
	release := func() {
		once.Do(func() {
			rn.mu.Lock()
			rn.hold = nil
			rn.mu.Unlock()
			close(hold)
		})
	}
	t.Cleanup(release)
	return release
}

// titles is the list page's titles of the node, joined as titlesJS joins them.
func (rn *relayNode) titles() string {
	var out []string
	for _, c := range rn.hist.h.list {
		out = append(out, c.Title)
	}
	return strings.Join(out, "|")
}

// lockedHistory is a uiHistory a test may add bubbles to while the node
// reads it.
type lockedHistory struct {
	mu sync.Mutex
	h  *uiHistory
}

func (l *lockedHistory) List(ctx context.Context, opt db.ListOptions) ([]db.Conversation, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.h.List(ctx, opt)
}

func (l *lockedHistory) Read(ctx context.Context, id string, opt db.ReadOptions) (db.Page, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.h.Read(ctx, id, opt)
}

func (l *lockedHistory) add(conv string, b db.Bubble) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.h.bubbles[conv] = append(l.h.bubbles[conv], b)
}

const titlesJS = `[...document.querySelectorAll("#conv-list .title")].map((e) => e.textContent).join("|")`

const statusJS = `document.getElementById("status").textContent`

// relayWatch runs before the page's own scripts while sessionStorage holds
// tether.uicheck: it counts the page's WebSocket connections and the
// requests it encodes for a session, and keeps their actions: the ones
// encoded before the node's hello was decoded (ahead), and how many came
// after it (late). With "v1" it makes the page's hello list protocol v1
// only, with "hello-no-v2" it takes protocol v2 out of the node's hello the
// page decodes, and with "late" every message of a socket reaches the page
// 150 ms after it arrived, as over a slow path.
const relayWatch = `(() => {
  let mode = "";
  try {
    mode = sessionStorage.getItem("tether.uicheck");
  } catch {
    return; // about:blank has no storage
  }
  if (!mode) return;
  window.__tetherSockets = 0;
  window.__tetherRequests = 0;
  window.__tetherAsked = [];
  window.__tetherAhead = [];
  window.__tetherLate = 0;
  window.__tetherPages = 0; // reads of a conversation's last page (limit 40)
  let greeted = false;
  const Native = window.WebSocket;
  window.WebSocket = class extends Native {
    constructor(...args) {
      super(...args);
      window.__tetherSockets += 1;
    }
    addEventListener(type, listener, ...rest) {
      if (mode !== "late" || type !== "message") return super.addEventListener(type, listener, ...rest);
      return super.addEventListener(type, (ev) => setTimeout(() => listener(ev), 150), ...rest);
    }
  };
  const encode = TextEncoder.prototype.encode;
  TextEncoder.prototype.encode = function (s) {
    if (typeof s === "string" && s.startsWith('{"kind":"req"')) {
      window.__tetherRequests += 1;
      const { action, args } = JSON.parse(s);
      window.__tetherAsked.push(action);
      if (action === "conversation.read" && args.limit === 40) window.__tetherPages += 1;
      if (greeted) window.__tetherLate += 1;
      else window.__tetherAhead.push(action);
    }
    if (mode === "v1" && typeof s === "string" && s.startsWith('{"kind":"hello"')) s = s.replace(/"versions":\[[^\]]*\]/, '"versions":[1]');
    return encode.call(this, s);
  };
  const decode = TextDecoder.prototype.decode;
  TextDecoder.prototype.decode = function (...args) {
    let s = decode.apply(this, args);
    if (s.startsWith('{"kind":"hello"')) greeted = true;
    if (mode === "hello-no-v2" && s.startsWith('{"kind":"hello"')) {
      const h = JSON.parse(s);
      h.versions = [1];
      s = JSON.stringify(h);
    }
    return s;
  };
})();`

// openRelayPage starts a browser on a phone-sized page with relayWatch.
func openRelayPage(t *testing.T) *cdpPage {
	t.Helper()
	p := launchBrowser(t, findBrowser(t)).openPage(t)
	p.viewport(390, 844)
	p.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": relayWatch})
	return p
}

// watchMode sets relayWatch's mode for the next load of the page ("" off).
func (p *cdpPage) watchMode(mode string) {
	p.t.Helper()
	if mode == "" {
		p.eval(`(sessionStorage.removeItem("tether.uicheck"), true)`)
		return
	}
	p.eval(`(sessionStorage.setItem("tether.uicheck", ` + jsonString(mode) + `), true)`)
}

// counted is what relayWatch counted since the page loaded.
func (p *cdpPage) counted() (sockets, requests int) {
	p.t.Helper()
	var c struct{ Sockets, Requests int }
	p.evalInto(`({ sockets: window.__tetherSockets, requests: window.__tetherRequests })`, &c)
	return c.Sockets, c.Requests
}

// asked is the actions relayWatch saw the page encode: all of them, the
// ones before the node's hello was decoded, and how many came after it.
func (p *cdpPage) asked() (all, ahead []string, late int) {
	p.t.Helper()
	var c struct {
		All, Ahead []string
		Late       int
	}
	p.evalInto(`({ all: window.__tetherAsked, ahead: window.__tetherAhead, late: window.__tetherLate })`, &c)
	return c.All, c.Ahead, c.Late
}

// stopsAt waits for the status bar to say status, then checks that the
// page neither connected again nor sent a request.
func (p *cdpPage) stopsAt(step, status string) {
	p.t.Helper()
	p.stopsAfter(step, status, nil)
}

// stopsAfter is stopsAt for a page that may have sent, with its hello and
// before the node's, requests of the actions in ahead (they only read):
// nothing else went out, and nothing after the node's hello.
func (p *cdpPage) stopsAfter(step, status string, ahead []string) {
	p.t.Helper()
	p.until(step, statusJS+`.includes(`+jsonString(status)+`)`, uiWait)
	time.Sleep(1500 * time.Millisecond) // a reconnect would come after 1 s
	sockets, _ := p.counted()
	all, _, late := p.asked()
	if sockets != 1 || late != 0 || len(all) > len(ahead) {
		p.t.Fatalf("%s: %d connections, requests %q of which %d after the node's hello; want 1 connection and at most %q, all before it; status %q", step, sockets, all, late, ahead, p.text(statusJS))
	}
	for _, action := range all {
		if !slices.Contains(ahead, action) {
			p.t.Fatalf("%s: the page sent %q; before the node's hello it may send %q only", step, action, ahead)
		}
	}
	p.until(step+", still", statusJS+`.includes(`+jsonString(status)+`)`, time.Second)
}

// listAhead is what a page showing Cursor's list sends with its hello.
var listAhead = []string{"conversation.subscribe", "cursor.status", "conversations.list"}

func (p *cdpPage) text(expr string) string {
	p.t.Helper()
	var s string
	p.evalInto(expr, &s)
	return s
}

// forgive drops the problems the page reported that contain s: the
// browser's own log line for a WebSocket that could not connect, while the
// test has the relay down on purpose.
func (p *cdpPage) forgive(s string) {
	p.c.mu.Lock()
	defer p.c.mu.Unlock()
	p.c.problems = slices.DeleteFunc(p.c.problems, func(x string) bool { return strings.Contains(x, s) })
}

// pairByLink pastes the fragment of a fresh pairing link of rn onto page,
// checks the confirmation page and confirms. A device name is filled in
// only for the page's first device.
func pairByLink(t *testing.T, p *cdpPage, page string, rn *relayNode, first bool) {
	t.Helper()
	link := issueRelayLink(t, rn.n)
	at := strings.Index(link, "#pair=")
	if at < 0 {
		t.Fatalf("pair.issue gave a link without a pairing: %.40s", link)
	}
	p.navigate(page + link[at:])
	confirmPairing(t, p, rn, first)
}

// confirmPairing checks the confirmation page for rn and confirms.
func confirmPairing(t *testing.T, p *cdpPage, rn *relayNode, first bool) {
	t.Helper()
	step := "pairing " + rn.name
	p.until(step+": confirmation page", `document.querySelector("#view h1")?.textContent === `+jsonString("配对 "+rn.name+"？"), uiWait)
	if href := p.text(`location.href`); strings.Contains(href, "pair=") {
		t.Fatalf("%s: the link's fragment stays in the address bar: %.60s", step, href)
	}
	if got, want := p.text(`document.getElementById("fingerprint").textContent`), identity.Fingerprint(rn.id.Public()); got != want {
		t.Fatalf("%s: the page shows fingerprint %q, the node's is %q", step, got, want)
	}
	p.until(step+": key storage known", `!!document.getElementById("key-note")?.dataset.storage`, uiWait)
	if first {
		p.fill(step+": device name", "#name", relayDevice)
	}
	before := len(rn.n.rem.roster.List())
	p.click(step+": confirm", "#view button", "确认配对")
	p.until(step+": list after pairing", titlesJS+` === `+jsonString(rn.titles()), uiWait)
	if got := len(rn.n.rem.roster.List()); got != before+1 {
		t.Fatalf("%s: the roster holds %d devices, it held %d", step, got, before)
	}
	p.until(step+": online", `document.getElementById("status").dataset.state === "online"`, uiWait)
}

// strayJS finds a text node of the page that is a stringified null,
// undefined or object.
const strayJS = `(() => {
  const w = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
  for (let n = w.nextNode(); n; n = w.nextNode()) {
    const s = n.textContent.trim();
    if (s === "null" || s === "undefined" || s.includes("[object ")) {
      const up = [];
      for (let e = n.parentElement; e && e !== document.body && up.length < 4; e = e.parentElement) up.push(e.tagName.toLowerCase() + (e.className ? "." + String(e.className).trim().split(/\s+/).join(".") : ""));
      return s.slice(0, 60) + " in " + up.join(" < ");
    }
  }
  return "";
})()`

// nameCutJS reports whether the header's node switch, when shown, cuts the
// computer's name (the rig's names are short enough for 320 px).
const nameCutJS = `((b) => !b.hidden && b.querySelector(".name").scrollWidth > b.querySelector(".name").clientWidth + 1)(document.getElementById("node-switch"))`

// relayWidths checks the page as ready says it is at phone and tablet
// widths: nothing sideways, no label on two lines; one screenshot each.
func relayWidths(t *testing.T, p *cdpPage, name, ready string) {
	t.Helper()
	out := os.Getenv("TETHER_UICHECK_OUT")
	if out == "" {
		out = t.TempDir()
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, size := range [][2]int{{320, 568}, {375, 667}, {414, 896}, {768, 1024}} {
		p.viewport(size[0], size[1])
		p.until(name+" page", ready, uiWait)
		if stray := p.text(strayJS); stray != "" {
			t.Errorf("%s page shows %q: a value that is no node or text was put on it", name, stray)
		}
		var cut bool
		if p.evalInto(nameCutJS, &cut); cut {
			t.Errorf("%s page at %d px: the node switch cuts the computer's name", name, size[0])
		}
		for _, issue := range p.layout(size[0]) {
			t.Errorf("%s page at %d px: %s", name, size[0], issue)
		}
		p.screenshot(filepath.Join(out, fmt.Sprintf("relay-%s-%d.png", name, size[0])), size[0], size[1])
	}
	p.viewport(390, 844)
}

// #17 — a version the other end does not speak stops the page at
// 「请刷新页面」 with no reconnecting: the node closes a session whose hello
// lists v1 only (4409), and the page refuses a node hello without v2. What
// the page sent with its hello (reads, signed for its own version) is all
// it sent: nothing follows the node's hello.
func TestPWAShowsReloadOnVersionMismatch(t *testing.T) {
	rel, nodes := startRelayRig(t, "desk-a")
	a := nodes[0]
	p := openRelayPage(t)
	page := "http://" + rel.addr + "/"
	pairByLink(t, p, page, a, true)
	p.clean("paired")
	for _, c := range []struct{ step, mode string }{
		{"a version the node refuses", "v1"},
		{"a node without protocol v2", "hello-no-v2"},
	} {
		p.watchMode(c.mode)
		p.navigate(page)
		p.stopsAfter(c.step, "刷新页面", listAhead)
		p.clean(c.step)
	}
	p.watchMode("")
	p.navigate(page)
	p.until("connected again", titlesJS+` === `+jsonString(a.titles()), uiWait)
	p.clean("end")
	if strings.Contains(a.logs.String(), "remote request refused") {
		t.Fatal("the node refused a request of the page")
	}
}

// What a connection starts with goes out with the page's hello, before the
// node's: the subscriptions, the status and the list of the page on show,
// or the open conversation's page. Each is asked once: prime() takes the
// answers of what went ahead. The path is slowed so that the node's hello is
// well behind the page's signing.
func TestPWARelayAsksWithItsHello(t *testing.T) {
	rel, nodes := startRelayRig(t, "desk-a")
	a := nodes[0]
	p := openRelayPage(t)
	page := "http://" + rel.addr + "/"
	pairByLink(t, p, page, a, true)
	p.clean("paired")
	count := func(list []string, action string) int {
		n := 0
		for _, x := range list {
			if x == action {
				n++
			}
		}
		return n
	}

	// the list
	p.watchMode("late")
	p.navigate(page)
	p.until("list", titlesJS+` === `+jsonString(a.titles())+` && document.getElementById("status").dataset.state === "online"`, uiWait)
	time.Sleep(time.Second) // what the page asks after its hello has gone out by now
	all, ahead, _ := p.asked()
	slices.Sort(ahead)
	want := slices.Clone(listAhead)
	slices.Sort(want)
	if !slices.Equal(ahead, want) {
		t.Fatalf("list: before the node's hello the page asked %q, want %q; all %q", ahead, want, all)
	}
	for _, action := range listAhead {
		if n := count(all, action); n != 1 {
			t.Fatalf("list: %s was asked %d times, want once: %q", action, n, all)
		}
	}
	p.clean("list")

	// an open conversation: its subscription and its page
	p.click("open the conversation", `#conv-list a.conv[href="#/c/`+uiConv+`"]`, "")
	p.until("bubbles", `document.querySelectorAll("#thread .bubble").length === 3 && document.getElementById("thread").dataset.loaded === "true"`, uiWait)
	p.eval(`((window.__tetherOld = true), location.reload(), true)`)
	p.until("conversation", `!window.__tetherOld && document.querySelectorAll("#thread .bubble").length === 3 && document.getElementById("thread").dataset.loaded === "true" && document.getElementById("status").dataset.state === "online"`, uiWait)
	time.Sleep(time.Second)
	all, ahead, _ = p.asked()
	for _, action := range []string{"conversation.subscribe", "cursor.status", "conversation.read"} {
		if !slices.Contains(ahead, action) {
			t.Fatalf("conversation: %s did not go out before the node's hello: ahead %q, all %q", action, ahead, all)
		}
	}
	if slices.Contains(ahead, "conversations.list") {
		t.Fatalf("conversation: the list was asked for behind a conversation: %q", ahead)
	}
	if n := count(all, "cursor.status"); n != 1 {
		t.Fatalf("conversation: cursor.status was asked %d times, want once: %q", n, all)
	}
	// the page once; what follows it is the catch-up by row
	var pages int
	if p.evalInto(`window.__tetherPages`, &pages); pages != 1 {
		t.Fatalf("conversation: the conversation's page was asked for %d times, want once: %q", pages, all)
	}
	p.clean("conversation")
	if strings.Contains(a.logs.String(), "remote request refused") {
		t.Fatal("the node refused a request of the page")
	}
}

// #18 — the computer offline (4404) and the relay out of reach are two
// states. A request in flight when the connection drops is marked as
// possibly delivered; once the computer is back the open conversation
// catches up from its last row.
func TestPWARelayShowsTheNodeOffline(t *testing.T) {
	rel, nodes := startRelayRig(t, "desk-a")
	a := nodes[0]
	p := openRelayPage(t)
	pairByLink(t, p, "http://"+rel.addr+"/", a, true)
	p.click("open the conversation", `#conv-list a.conv[href="#/c/c-alpha"]`, "")
	p.until("bubbles", `document.querySelectorAll("#thread .bubble").length === 3`, uiWait)
	p.clean("paired")

	// a send the bridge does not answer is in flight when the node leaves
	// the relay's roster
	release := a.holdSends(t)
	a.fb.send(BridgeState{Active: uiConv, InputReady: true, Focused: true})
	p.fill("a message", "#msg", "synthetic message in flight")
	p.click("send", ".composer button", "发送")
	for deadline := time.Now().Add(uiWait); !slices.ContainsFunc(a.fb.opList(), func(op string) bool { return strings.HasPrefix(op, "send ") }); {
		if time.Now().After(deadline) {
			t.Fatalf("the send did not reach the bridge: ops %q; %s", a.fb.opList(), p.state())
		}
		time.Sleep(50 * time.Millisecond)
	}
	roster, err := os.ReadFile(rel.roster)
	if err != nil {
		t.Fatal(err)
	}
	other, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rel.roster, []byte(relay.RosterLine(other.ID(), other.Public(), "test")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p.until("the request may have reached the computer", `!document.getElementById("toast").hidden && document.getElementById("toast").textContent.includes("可能已送达")`, uiWait)
	release()
	// right after the loss the page says it is reconnecting; once its attempts
	// keep meeting 4404 it says the computer is offline, since when the content
	// is, and offers 重试
	p.until("reconnecting", statusJS+` === "重连中" && document.documentElement.dataset.conn === "connecting"`, uiWait)
	offline := `/^电脑离线 · 内容截至 \d\d:\d\d重试$/.test(` + statusJS + `)`
	p.until("computer offline", offline+` && document.getElementById("status").dataset.state === "offline" && document.documentElement.dataset.conn === "offline"`, relayWaitFor)
	time.Sleep(2500 * time.Millisecond) // retries meet 4404 again, and say nothing new
	if s := p.text(statusJS); !strings.HasPrefix(s, "电脑离线 · 内容截至 ") {
		t.Fatalf("offline: the status bar says %q", s)
	}
	p.clean("offline")

	// back on the roster: the node and then the page reconnect, and the
	// conversation gets the bubble saved meanwhile
	a.hist.add(uiConv, db.Bubble{ID: "r2", RowID: 4, Role: "assistant", Text: relayOffline, CreatedAt: time.Now().UnixMilli()})
	if err := os.WriteFile(rel.roster, roster, 0o600); err != nil {
		t.Fatal(err)
	}
	p.until("online again", `document.getElementById("status").dataset.state === "online"`, relayWaitFor)
	p.until("caught up", `document.querySelectorAll("#thread .bubble").length === 4 && [...document.querySelectorAll("#thread .bubble")].pop().textContent.includes(`+jsonString(relayOffline)+`)`, uiWait)
	p.clean("online again")

	// the relay itself gone: another state than the computer offline
	rel.stop()
	p.until("relay unreachable", `document.documentElement.dataset.conn === "offline" && `+statusJS+`.startsWith("relay 连不上")`, 2*relayWaitFor)
	if s := p.text(statusJS); !regexp.MustCompile(`^relay 连不上 · 内容截至 \d\d:\d\d重试$`).MatchString(s) {
		t.Fatalf("relay down: the status bar says %q", s)
	}
	time.Sleep(2500 * time.Millisecond)
	if s := p.text(statusJS); !strings.HasPrefix(s, "relay 连不上 · 内容截至 ") {
		t.Fatalf("relay down: the status bar says %q", s)
	}
	p.forgive("WebSocket connection to")
	p.clean("relay down")
}

// misroutingRelay stands in front of a relay as the page's origin and, once
// told to, hands connections meant for one node to another: a relay that
// lies about whom the page is talking to.
type misroutingRelay struct {
	url      string
	mu       sync.Mutex
	from, to string
}

func startMisroutingRelay(t *testing.T, rel *testRelay) *misroutingRelay {
	t.Helper()
	target, err := url.Parse("http://" + rel.addr)
	if err != nil {
		t.Fatal(err)
	}
	m := &misroutingRelay{}
	rp := httputil.NewSingleHostReverseProxy(target)
	direct := rp.Director
	rp.Director = func(r *http.Request) {
		direct(r)
		m.mu.Lock()
		from, to := m.from, m.to
		m.mu.Unlock()
		if from != "" && r.URL.Path == "/relay/v1/c/"+from {
			r.URL.Path, r.URL.RawPath = "/relay/v1/c/"+to, ""
		}
	}
	srv := httptest.NewServer(rp)
	t.Cleanup(srv.Close)
	m.url = srv.URL + "/"
	return m
}

func (m *misroutingRelay) misroute(from, to string) {
	m.mu.Lock()
	m.from, m.to = from, to
	m.mu.Unlock()
}

// #19 — a node key other than the pinned one stops the page with
// 「重新配对」, before anything is sent and with no reconnecting: a stored
// key that was changed, a relay that connects the page to another node,
// and the same relay during a pairing (nothing of the device reaches the
// other node).
func TestPWARelayStopsOnKeyMismatch(t *testing.T) {
	rel, nodes := startRelayRig(t, "desk-a", "desk-b")
	a, b := nodes[0], nodes[1]
	mr := startMisroutingRelay(t, rel)
	p := openRelayPage(t)
	pairByLink(t, p, mr.url, a, true)
	var stored v2Storage
	p.evalInto(`JSON.parse(localStorage.getItem("tether.v2"))`, &stored)
	device := stored.Device.ID
	pinnedA := identity.EncodePublic(a.id.Public())
	if len(stored.Nodes) != 1 || stored.Nodes[0].ID != a.id.ID() || stored.Nodes[0].Pub != pinnedA || stored.Nodes[0].Via != "relay" || stored.Nodes[0].Name != a.name {
		t.Fatalf("tether.v2 after pairing: %+v", stored)
	}
	p.clean("paired")
	setPub := func(pub string) {
		t.Helper()
		p.eval(`((s) => { s.nodes[0].pub = ` + jsonString(pub) + `; localStorage.setItem("tether.v2", JSON.stringify(s)); return true; })(JSON.parse(localStorage.getItem("tether.v2")))`)
	}

	// a. the pinned key changed under the page
	setPub(identity.EncodePublic(b.id.Public()))
	p.watchMode("count")
	p.navigate(mr.url)
	p.stopsAt("a: another pinned key", "重新配对")
	if s := p.text(statusJS); s != "电脑公钥不符，请重新配对" {
		t.Fatalf("a: the status bar says %q", s)
	}
	setPub(pinnedA)
	p.clean("a")

	// b. the relay hands the page's connection for A to B
	mr.misroute(a.id.ID(), b.id.ID())
	p.navigate(mr.url)
	p.stopsAt("b: connected to another node", "电脑公钥不符，请重新配对")
	p.evalInto(`JSON.parse(localStorage.getItem("tether.v2"))`, &stored)
	if stored.Nodes[0].ID != a.id.ID() || stored.Nodes[0].Pub != pinnedA {
		t.Fatalf("b: the stored node changed: %+v", stored.Nodes)
	}
	p.clean("b")

	// c. the same relay while the page pairs with A again; B's pairing
	// window is open, so the relay lets the connection through to B
	issueRelayLink(t, b.n)
	link := issueRelayLink(t, a.n)
	p.navigate(mr.url + link[strings.Index(link, "#pair="):])
	p.until("c: confirmation page", `document.querySelector("#view h1")?.textContent === `+jsonString("配对 "+a.name+"？"), uiWait)
	p.until("c: key storage known", `!!document.getElementById("key-note")?.dataset.storage`, uiWait)
	p.click("c: confirm", "#view button", "确认配对")
	p.until("c: refused", `(document.querySelector("#view .form-error")?.textContent || "").includes("公钥与配对链接里的不符")`, uiWait)
	if na, nb := len(a.n.rem.roster.List()), len(b.n.rem.roster.List()); na != 1 || nb != 0 {
		t.Fatalf("c: the rosters hold %d and %d devices, want 1 and 0", na, nb)
	}
	p.evalInto(`JSON.parse(localStorage.getItem("tether.v2"))`, &stored)
	if len(stored.Nodes) != 1 || stored.Nodes[0].Pub != pinnedA {
		t.Fatalf("c: the stored nodes changed: %+v", stored.Nodes)
	}
	p.clean("c")
	if logs := b.logs.String(); strings.Contains(logs, device) || strings.Contains(logs, "device paired") {
		t.Fatal("the other node heard of the page's device")
	}

	// d. an honest relay again
	mr.misroute("", "")
	p.watchMode("")
	p.navigate(mr.url)
	p.until("d: connected again", titlesJS+` === `+jsonString(a.titles()), uiWait)
	p.clean("d")
}

// A pairing link opened while the page still starts leaves the address bar
// at once, and is offered once the page is up. A page whose index.html
// names its origin starts without asking the network; this one is served
// without that meta (as an older relay's would be), so it asks
// /config.json, which is held to keep it starting.
func TestPWATakesALinkOpenedWhileItStarts(t *testing.T) {
	rel, nodes := startRelayRig(t, "desk-a")
	a := nodes[0]
	target, err := url.Parse("http://" + rel.addr)
	if err != nil {
		t.Fatal(err)
	}
	rp := httputil.NewSingleHostReverseProxy(target)
	rp.ModifyResponse = func(res *http.Response) error {
		if res.Request.URL.Path != "/" {
			return nil
		}
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil {
			return err
		}
		start := bytes.Index(body, []byte(`<meta name="tether-origin"`))
		if start < 0 {
			return fmt.Errorf("index.html has no origin meta")
		}
		end := start + bytes.IndexByte(body[start:], '>') + 1
		body = append(body[:start:start], body[end:]...)
		res.Body = io.NopCloser(bytes.NewReader(body))
		res.ContentLength = int64(len(body))
		res.Header.Set("Content-Length", fmt.Sprint(len(body)))
		return nil
	}
	asked, release := make(chan struct{}, 1), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/config.json" {
			select {
			case asked <- struct{}{}:
			default:
			}
			<-release
		}
		rp.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	var once sync.Once
	letGo := func() { once.Do(func() { close(release) }) }
	t.Cleanup(letGo) // before srv.Close, which waits for held requests
	p := openRelayPage(t)
	p.navigate(srv.URL + "/")
	select {
	case <-asked:
	case <-time.After(uiWait):
		t.Fatal("the page did not ask for /config.json")
	}
	link := issueRelayLink(t, a.n)
	p.eval(`(location.hash = ` + jsonString(link[strings.Index(link, "#pair="):]) + `, true)`)
	p.until("the fragment leaves the address bar while the page starts", `!location.href.includes("pair=")`, uiWait)
	letGo()
	confirmPairing(t, p, a, true)
	p.clean("paired")
}

// #20 — two computers through one relay: the header switches between
// them and each keeps its own data. The cards of both are listed, each
// named with its computer, and every answer goes through the computer the
// card came from without switching. Relay pages at phone and tablet widths.
func TestPWATwoNodesKeepTheirApprovalsApart(t *testing.T) {
	rel, nodes := startRelayRig(t, "desk-a", "desk-b")
	a, b := nodes[0], nodes[1]
	p := openRelayPage(t)
	page := "http://" + rel.addr + "/"
	pairByLink(t, p, page, a, true)
	pairByLink(t, p, page, b, false) // in the tab that shows the page: a hash change
	var stored v2Storage
	p.evalInto(`JSON.parse(localStorage.getItem("tether.v2"))`, &stored)
	if len(stored.Nodes) != 2 || stored.Current != b.id.ID() {
		t.Fatalf("tether.v2 after two pairings: %+v", stored)
	}
	for _, rn := range nodes {
		if devs := rn.n.rem.roster.List(); len(devs) != 1 || devs[0].ID != stored.Device.ID {
			t.Fatalf("%s pinned %d devices", rn.name, len(devs))
		}
	}
	p.clean("paired")

	cardCount := `document.querySelectorAll("#attention .card").length`
	cardShown := func(text string) string {
		return `(` + cardCount + ` === 1 && document.querySelector("#attention .card .body").textContent.includes(` + jsonString(text) + `))`
	}
	named := func(rn *relayNode) string {
		return `document.querySelector("#attention .card .kind").textContent.endsWith(" · " + ` + jsonString(rn.name) + `)`
	}
	onScreen := func(rn *relayNode) string {
		return `document.querySelector("#node-switch .name").textContent === ` + jsonString(rn.name) + ` && !document.querySelector("#node-switch .count")`
	}
	shows := func(step string, rn *relayNode) {
		t.Helper()
		p.until(step+": "+rn.name+" shown", `document.querySelector("#node-switch .name").textContent === `+jsonString(rn.name)+` && `+titlesJS+` === `+jsonString(rn.titles()), uiWait)
	}
	choose := func(step string, rn *relayNode) {
		t.Helper()
		p.click(step+": open the switch", "#node-switch", "")
		p.until(step+": menu", `!document.getElementById("node-menu").hidden && document.querySelectorAll("#node-menu button.node").length === 2`, uiWait)
		p.click(step+": "+rn.name, `#node-menu button.node[data-node="`+rn.id.ID()+`"]`, "")
		shows(step, rn)
	}
	shows("a", b)

	// a. A's card while B is shown: listed and named desk-a; the menu still
	// counts it on A's row
	a1 := Card{ID: "a1", Conversation: uiConv, Text: uiApproval, Buttons: []string{"Run", "Skip"}}
	a.fb.send(BridgeState{Active: uiConv, Generating: true, InputReady: true, Focused: true, Cards: []Card{a1}})
	p.until("a: A's card on B's page", cardShown(uiApproval)+` && `+named(a)+` && `+onScreen(b), uiWait)
	p.click("a: open the switch", "#node-switch", "")
	p.until("a: A's count in the menu", `document.querySelector('#node-menu button.node[data-node="`+a.id.ID()+`"] .count')?.textContent === "1" && !document.querySelector('#node-menu button.node[data-node="`+b.id.ID()+`"] .count')`, uiWait)
	p.click("a: close the switch", "#node-switch", "")
	p.clean("a")

	// b. 允许 on A's card answers through A only, with B still on screen
	p.click("b: 允许", "#attention .card.approval button", "允许")
	waitFor(t, uiWait, func() bool { return slices.Contains(clicks(a.fb), `{"card_id":"a1","label":"Run"}`) })
	p.until("b: A's card answered", cardCount+` === 0 && `+onScreen(b), uiWait)
	p.clean("b")

	// c. A shown: B's card is listed and named desk-b; 拒绝 answers through B only
	choose("c", a)
	b2 := Card{ID: "b2", Conversation: "c-beta", Text: "Waiting for approval to use synthetic-mcp", Buttons: []string{"Allow", "Deny"}}
	b.fb.send(BridgeState{Active: "c-beta", Generating: true, InputReady: true, Focused: true, Cards: []Card{b2}})
	p.until("c: B's card on A's page", cardShown(b2.Text)+` && `+named(b)+` && `+onScreen(a), uiWait)
	p.click("c: 拒绝", "#attention .card.approval button", "拒绝")
	waitFor(t, uiWait, func() bool { return slices.Contains(clicks(b.fb), `{"card_id":"b2","label":"Deny"}`) })
	if ca, cb := clicks(a.fb), clicks(b.fb); len(ca) != 1 || len(cb) != 1 {
		t.Fatalf("c: A was pressed %q, B %q; one each", ca, cb)
	}
	p.until("c: B's card answered", cardCount+` === 0 && `+onScreen(a), uiWait)
	choose("c", b)
	p.clean("c")

	// d. relay pages at phone and tablet widths, with a card of each computer
	b3 := Card{ID: "b3", Conversation: uiConv, Text: "Waiting for approval go vet ./...", Buttons: []string{"Run", "Skip"}}
	b.fb.send(BridgeState{Active: uiConv, Generating: true, InputReady: true, Focused: true, Cards: []Card{b3}})
	a3 := Card{ID: "a3", Conversation: uiConv, Text: "Waiting for approval go build ./...", Buttons: []string{"Run", "Skip"}}
	a.fb.send(BridgeState{Active: uiConv, Generating: true, InputReady: true, Focused: true, Cards: []Card{a3}})
	p.until("d: cards", cardCount+` === 2 && document.querySelector("#attention .card .body").textContent.includes(`+jsonString(b3.Text)+`) && `+named(b), uiWait)
	for _, pg := range []struct{ name, hash, ready string }{
		{"list", "#/", titlesJS + ` === ` + jsonString(b.titles())},
		{"conversation", "#/c/c-alpha", `document.querySelectorAll("#thread .bubble").length === 3`},
		{"tools", "#/tools", `document.querySelector("#view h1")?.textContent === "设置"`},
		{"devices", "#/tools/devices", `!document.getElementById("tools-group-devices")?.hidden && document.getElementById("key-storage")?.textContent === "私钥不可导出，由浏览器保管"`},
	} {
		p.eval(`(location.hash = ` + jsonString(pg.hash) + `, true)`)
		relayWidths(t, p, pg.name, pg.ready)
	}
	p.eval(`(location.hash = "#/", true)`)
	p.until("d: list", titlesJS+` === `+jsonString(b.titles()), uiWait)
	p.click("d: open the switch", "#node-switch", "")
	relayWidths(t, p, "node-menu", `!document.getElementById("node-menu").hidden && document.querySelectorAll("#node-menu button.node").length === 2`)
	p.clean("d")
	for _, rn := range nodes {
		if strings.Contains(rn.logs.String(), "remote request refused") {
			t.Fatalf("%s refused a request of the page", rn.name)
		}
	}
	var csp []string
	p.evalInto(`window.__tetherCSP || []`, &csp)
	if len(csp) > 0 {
		t.Fatalf("CSP violations: %q", csp)
	}
}

// #21 — on the relay's page the device's key is a WebCrypto Ed25519 key
// that cannot be exported: kept in IndexedDB as a CryptoKey with
// extractable false, never in localStorage; the node lists the device as
// non-exportable, and the key still signs after a reload. An expired link
// pairs nothing and connects nowhere; the paste entry takes a whole link.
func TestPWARelayKeyIsNotExportable(t *testing.T) {
	rel, nodes := startRelayRig(t, "desk-a")
	a := nodes[0]
	p := openRelayPage(t)
	page := "http://" + rel.addr + "/"
	pasteReady := `document.querySelector("#view h1")?.textContent === "配对这台设备" && !!document.getElementById("pair-link")`

	// a. the way in without a link: the paste entry
	p.navigate(page)
	p.until("a: paste page", pasteReady, uiWait)
	relayWidths(t, p, "pair-paste", pasteReady)
	p.clean("a")

	// b. an expired link: its page, and no connection
	secret := make([]byte, 16)
	expired := identity.PairLink{Node: a.id.ID(), Key: a.id.Public(), Secret: secret, Expiry: time.Now().Add(-time.Minute).Truncate(time.Second), Name: a.name}.URL(relayTestHost)
	p.watchMode("count")
	p.navigate("about:blank")
	p.navigate(page + expired[strings.Index(expired, "#pair="):])
	expiredReady := `document.querySelector("#view h1")?.textContent === "配对链接已过期" && !!document.getElementById("pair-expired")`
	p.until("b: expired page", expiredReady, uiWait)
	if href := p.text(`location.href`); strings.Contains(href, "pair=") {
		t.Fatalf("b: the link's fragment stays in the address bar: %.60s", href)
	}
	relayWidths(t, p, "pair-expired", expiredReady)
	if sockets, _ := p.counted(); sockets != 0 {
		t.Fatalf("b: an expired link opened %d connections", sockets)
	}
	p.watchMode("")
	p.clean("b")

	// c. a whole link pasted: the confirmation page, then the pairing
	p.click("c: paste a new link", "#view button", "粘贴新的链接")
	p.until("c: paste page", pasteReady, uiWait)
	p.fill("c: link", "#pair-link", issueRelayLink(t, a.n))
	p.click("c: next", "#view button[type=submit]", "继续")
	confirmReady := `document.querySelector("#view h1")?.textContent === ` + jsonString("配对 "+a.name+"？") + ` && document.getElementById("key-note")?.dataset.storage === "non-exportable"`
	p.until("c: confirmation page", confirmReady, uiWait)
	relayWidths(t, p, "pair-confirm", confirmReady)
	confirmPairing(t, p, a, true)
	p.clean("c")

	// d. what the page keeps, and what the node lists
	var stored v2Storage
	p.evalInto(`JSON.parse(localStorage.getItem("tether.v2"))`, &stored)
	var hasSK bool
	p.evalInto(`"sk" in JSON.parse(localStorage.getItem("tether.v2")).device`, &hasSK)
	if stored.Device.KeyStorage != "non-exportable" || hasSK || stored.Device.Name != relayDevice || len(stored.Nodes) != 1 ||
		stored.Nodes[0].ID != a.id.ID() || stored.Nodes[0].Pub != identity.EncodePublic(a.id.Public()) || stored.Nodes[0].Via != "relay" ||
		stored.Nodes[0].URL != "http://"+rel.addr || stored.Current != a.id.ID() {
		t.Fatalf("d: tether.v2 %+v (sk kept: %v)", stored, hasSK)
	}
	pk, err := base64.StdEncoding.DecodeString(stored.Device.PK)
	if err != nil || identity.DeviceID(pk) != stored.Device.ID {
		t.Fatalf("d: the device id %q is not its key's (%v)", stored.Device.ID, err)
	}
	var keys []struct {
		CryptoKey   bool   `json:"crypto_key"`
		Extractable bool   `json:"extractable"`
		Type        string `json:"type"`
		Algorithm   string `json:"algorithm"`
		PKCS8, JWK  string
	}
	p.evalInto(`new Promise((resolve, reject) => {
  const open = indexedDB.open("tether");
  open.onerror = () => reject(open.error);
  open.onsuccess = () => {
    const all = open.result.transaction("keys").objectStore("keys").getAll();
    all.onerror = () => reject(all.error);
    all.onsuccess = () => { open.result.close(); resolve(all.result); };
  };
}).then((list) => Promise.all(list.map(async (k) => ({
  crypto_key: k instanceof CryptoKey,
  extractable: k.extractable,
  type: k.type,
  algorithm: k.algorithm && k.algorithm.name,
  pkcs8: await crypto.subtle.exportKey("pkcs8", k).then(() => "exported", (e) => e.name),
  jwk: await crypto.subtle.exportKey("jwk", k).then(() => "exported", (e) => e.name),
}))))`, &keys)
	if len(keys) != 1 || !keys[0].CryptoKey || keys[0].Extractable || keys[0].Type != "private" || keys[0].Algorithm != "Ed25519" ||
		keys[0].PKCS8 != "InvalidAccessError" || keys[0].JWK != "InvalidAccessError" {
		t.Fatalf("d: IndexedDB keeps %+v", keys)
	}
	var values []string
	p.evalInto(`Object.keys(localStorage).map((k) => localStorage.getItem(k))`, &values)
	for _, v := range values {
		if strings.Contains(v, `"sk"`) || strings.Contains(v, "PRIVATE") {
			t.Fatalf("d: the device's private half is kept in localStorage (%.80s)", v)
		}
	}
	res, err := call(t, a.n, "devices.list", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	var devs []deviceInfo
	if err := json.Unmarshal(raw, &devs); err != nil {
		t.Fatal(err)
	}
	if len(devs) != 1 || devs[0].ID != stored.Device.ID || devs[0].Name != relayDevice || devs[0].KeyStorage != "non-exportable" {
		t.Fatalf("d: devices.list %+v", devs)
	}
	p.clean("d")

	// e. after a reload the key from IndexedDB signs the page's requests
	p.navigate(page)
	p.until("e: connected after a reload", titlesJS+` === `+jsonString(a.titles())+` && `+statusJS+` === "已连接" && document.getElementById("status").dataset.state === "online"`, uiWait)
	p.eval(`(location.hash = "#/tools/devices", true)`)
	p.until("e: devices page", `document.getElementById("key-storage")?.textContent === "私钥不可导出，由浏览器保管"`, uiWait)
	p.clean("e")
	if strings.Contains(a.logs.String(), "remote request refused") {
		t.Fatal("the node refused a request signed with the WebCrypto key")
	}
}
