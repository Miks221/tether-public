package node

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/protocol"
)

// startRemote runs a node and serves its tailnet entry on a random loopback
// port (the configured tailnet address is only bound by Start).
func startRemote(t *testing.T, mods ...func(*config.Node)) (*Node, *syncBuffer, *httptest.Server) {
	t.Helper()
	n, logs := startBridgeNodeLogs(t, mods...)
	srv := httptest.NewServer(n.rem)
	t.Cleanup(srv.Close)
	return n, logs, srv
}

func issueCode(t *testing.T, n *Node) string {
	t.Helper()
	res, err := call(t, n, "pair.issue", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	return res.(map[string]any)["code"].(string)
}

func postPairKind(t *testing.T, base, code, pub, kind string) (int, map[string]any) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"code": code, "public_key": pub, "name": "test phone", "kind": kind})
	resp, err := http.Post(base+"/pair", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func postPair(t *testing.T, base, code string, pub string) (int, map[string]any) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"code": code, "public_key": pub, "name": "test phone"})
	resp, err := http.Post(base+"/pair", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

// pairDevice enrols a fresh identity with a code from pair.issue.
func pairDevice(t *testing.T, n *Node, srv *httptest.Server) *identity.Identity {
	t.Helper()
	id, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	enrol(t, n, srv, id)
	return id
}

// defaultAccount narrows the account grants a paired device inherits to
// DefaultSet, for tests of an action a device holds only when granted.
func defaultAccount(t *testing.T, n *Node) {
	t.Helper()
	if _, err := n.rem.roster.SetAccount(capability.DefaultSet().Sorted(), []capability.Action{capability.Any}); err != nil {
		t.Fatal(err)
	}
}

// enrol pairs id with n using a code from pair.issue; the answer names the
// node.
func enrol(t *testing.T, n *Node, srv *httptest.Server, id *identity.Identity) {
	t.Helper()
	status, out := postPair(t, srv.URL, issueCode(t, n), identity.EncodePublic(id.Public()))
	if status != http.StatusOK || out["device_id"] != id.ID() || out["node_id"] != n.rem.self {
		t.Fatalf("pair: %d %v", status, out)
	}
}

type client struct {
	t       *testing.T
	c       *websocket.Conn
	write   func(context.Context, any) error // sends a frame instead of c; set for a relay session
	in      chan map[string]json.RawMessage
	pending []map[string]json.RawMessage // events read while waiting for a response
}

func dialRemote(t *testing.T, srv *httptest.Server, versions ...int) *client {
	t.Helper()
	cl, err := dialRemoteMaybe(t, srv, versions...)
	if err != nil {
		t.Fatal(err)
	}
	return cl
}

// dialRemoteMaybe is dialRemote for callers that expect the node may refuse
// the connection.
func dialRemoteMaybe(t *testing.T, srv *httptest.Server, versions ...int) (*client, error) {
	t.Helper()
	if len(versions) == 0 {
		versions = []int{protocol.Version}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/ws", nil)
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { c.CloseNow() })
	if err := wsjson.Write(ctx, c, protocol.Hello{Kind: protocol.KindHello, Versions: versions, Software: "test"}); err != nil {
		t.Fatal(err)
	}
	var h protocol.Hello
	if err := wsjson.Read(ctx, c, &h); err != nil || h.Kind != protocol.KindHello || !deviceIDPattern.MatchString(h.Node) {
		t.Fatalf("node hello %+v %v", h, err)
	}
	cl := &client{t: t, c: c, in: make(chan map[string]json.RawMessage, 256)}
	go func() {
		defer close(cl.in)
		for {
			var f map[string]json.RawMessage
			if err := wsjson.Read(context.Background(), c, &f); err != nil {
				return
			}
			cl.in <- f
		}
	}()
	return cl, nil
}

var reqSeq atomic.Int64

// signed is a request of id for node n.
func signed(n *Node, id *identity.Identity, action, args string) protocol.Request {
	seq := reqSeq.Add(1)
	req := protocol.Request{ID: fmt.Sprintf("r%d", seq), Action: action, Args: json.RawMessage(args)}
	capability.Sign(&req, id, n.rem.self, time.Now(), fmt.Sprintf("n%d-%d", time.Now().UnixNano(), seq))
	return req
}

// do sends req and waits for its response (events in between are kept).
func (cl *client) do(req protocol.Request) protocol.Response {
	cl.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	write := cl.write
	if write == nil {
		write = func(ctx context.Context, v any) error { return wsjson.Write(ctx, cl.c, v) }
	}
	if err := write(ctx, req); err != nil {
		cl.t.Fatal(err)
	}
	for {
		select {
		case f, ok := <-cl.in:
			if !ok {
				cl.t.Fatal("connection closed")
			}
			if string(f["kind"]) != `"res"` {
				cl.pending = append(cl.pending, f)
				continue
			}
			var res protocol.Response
			raw, _ := json.Marshal(f)
			_ = json.Unmarshal(raw, &res)
			if res.ID == req.ID {
				return res
			}
		case <-ctx.Done():
			cl.t.Fatalf("no response to %s", req.Action)
		}
	}
}

// event returns the next event frame, waiting up to limit.
func (cl *client) event(limit time.Duration) (protocol.Event, bool) {
	cl.t.Helper()
	asEvent := func(f map[string]json.RawMessage) (protocol.Event, bool) {
		if string(f["kind"]) != `"event"` {
			return protocol.Event{}, false
		}
		var ev protocol.Event
		raw, _ := json.Marshal(f)
		_ = json.Unmarshal(raw, &ev)
		return ev, true
	}
	for len(cl.pending) > 0 {
		f := cl.pending[0]
		cl.pending = cl.pending[1:]
		if ev, ok := asEvent(f); ok {
			return ev, true
		}
	}
	deadline := time.After(limit)
	for {
		select {
		case f, ok := <-cl.in:
			if !ok {
				return protocol.Event{}, false
			}
			if ev, ok := asEvent(f); ok {
				return ev, true
			}
		case <-deadline:
			return protocol.Event{}, false
		}
	}
}

func refused(t *testing.T, res protocol.Response) {
	t.Helper()
	if res.OK || res.Error == nil || res.Error.Code != protocol.CodeUnauthorized || res.Error.Message != "" {
		t.Fatalf("want a bare unauthorized, got %+v", res)
	}
}

func TestPairedDeviceRunsSignedRequests(t *testing.T) {
	n, _, srv := startRemote(t)
	id := pairDevice(t, n, srv)
	cl := dialRemote(t, srv)
	res := cl.do(signed(n, id, "cursor.status", `{}`))
	if !res.OK || !strings.Contains(string(res.Result), `"bridge_connected"`) {
		t.Fatalf("cursor.status %+v", res)
	}
	raw, err := os.ReadFile(n.cfg.DevicesPath())
	if err != nil || !strings.Contains(string(raw), id.ID()) || strings.Contains(string(raw), `"fs.find"`) {
		t.Fatalf("devices.json must hold the device with the default grants: %s %v", raw, err)
	}
	// a handler failure keeps its code; nothing is hidden behind unauthorized
	res = cl.do(signed(n, id, "conversation.open", `{"id":"bad:id"}`))
	if res.OK || res.Error.Code != protocol.CodeBadRequest {
		t.Fatalf("bad args: %+v", res)
	}
}

// Spec: 重放.
func TestReplayedRequestIsRefused(t *testing.T) {
	n, logs, srv := startRemote(t)
	id := pairDevice(t, n, srv)
	cl := dialRemote(t, srv)
	req := signed(n, id, "cursor.status", `{}`)
	if res := cl.do(req); !res.OK {
		t.Fatalf("first: %+v", res)
	}
	refused(t, cl.do(req))
	if !strings.Contains(logs.String(), `"reason":"replay"`) {
		t.Fatalf("log must name the replay: %s", logs.String())
	}
	// the nonce is remembered across a restart
	n2, err := New(n.cfg, Options{Logger: n.log})
	if err != nil {
		t.Fatal(err)
	}
	defer n2.Close()
	if _, err := n2.rem.verify.Verify(req); err == nil {
		t.Fatal("a restarted node accepted a replayed nonce")
	}
}

// Spec: 未配对设备 — unauthorized and exactly one log line.
func TestUnpairedDeviceIsRefused(t *testing.T) {
	n, logs, srv := startRemote(t)
	stranger, _ := identity.Generate()
	cl := dialRemote(t, srv)
	refused(t, cl.do(signed(n, stranger, "conversations.list", `{}`)))
	if got := strings.Count(logs.String(), "remote request refused"); got != 1 {
		t.Fatalf("want one log line, got %d: %s", got, logs.String())
	}
	if !strings.Contains(logs.String(), `"reason":"unknown-device"`) {
		t.Fatalf("reason: %s", logs.String())
	}
}

// Spec: 转投别的 node — one device paired with nodes A and B; a request it
// signed for A, sent to B as it is, is refused by B and not run there.
func TestRequestSignedForAnotherNodeIsRefused(t *testing.T) {
	a, _, srvA := startRemote(t)
	b, logs, srvB := startRemote(t)
	id := pairDevice(t, a, srvA)
	enrol(t, b, srvB, id)
	for _, n := range []*Node{a, b} { // generating: a send is queued where it runs
		hook(t, n, "afterAgentThought", `{"conversation_id":"c1","generation_id":"g1","text":"t"}`)
	}
	req := signed(a, id, "conversation.send", `{"id":"c1","text":"meant for node A"}`)
	if res := dialRemote(t, srvA).do(req); !res.OK {
		t.Fatalf("node A: %+v", res)
	}
	refused(t, dialRemote(t, srvB).do(req))
	if !strings.Contains(logs.String(), `"reason":"bad-signature"`) {
		t.Fatalf("node B's log: %s", logs.String())
	}
	if got := queueTexts(t, b, "c1"); got != "" {
		t.Fatalf("node B ran the request: queue %q", got)
	}
	if got := queueTexts(t, a, "c1"); got != "meant for node A" {
		t.Fatalf("node A's queue %q", got)
	}
	if res := dialRemote(t, srvB).do(signed(b, id, "cursor.status", `{}`)); !res.OK {
		t.Fatalf("a request signed for node B: %+v", res)
	}
}

// Spec: 配对码复用 — the second use is refused and the roster is unchanged.
func TestPairingCodeWorksOnce(t *testing.T) {
	n, _, srv := startRemote(t)
	code := issueCode(t, n)
	first, _ := identity.Generate()
	second, _ := identity.Generate()
	if status, _ := postPair(t, srv.URL, code, identity.EncodePublic(first.Public())); status != http.StatusOK {
		t.Fatalf("first use: %d", status)
	}
	before, _ := os.ReadFile(n.cfg.DevicesPath())
	status, out := postPair(t, srv.URL, code, identity.EncodePublic(second.Public()))
	if status != http.StatusForbidden || !strings.Contains(jsonOf(out), `"unauthorized"`) {
		t.Fatalf("second use: %d %v", status, out)
	}
	after, _ := os.ReadFile(n.cfg.DevicesPath())
	if !bytes.Equal(before, after) || n.rem.roster.Get(second.ID()) != nil {
		t.Fatal("the roster changed")
	}
	// a malformed key does not burn a code
	code = issueCode(t, n)
	if status, _ := postPair(t, srv.URL, code, "not-a-key"); status != http.StatusBadRequest {
		t.Fatalf("bad key: %d", status)
	}
	if status, _ := postPair(t, srv.URL, code, identity.EncodePublic(second.Public())); status != http.StatusOK {
		t.Fatalf("code after a malformed attempt: %d", status)
	}
}

func jsonOf(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

// Spec: 未授予的动作.
func TestUngrantedActionIsRefused(t *testing.T) {
	n, logs, srv := startRemote(t, func(c *config.Node) { c.FSFind.Roots = []string{t.TempDir()} })
	defaultAccount(t, n)
	id := pairDevice(t, n, srv)
	cl := dialRemote(t, srv)
	refused(t, cl.do(signed(n, id, "fs.find", `{"pattern":"*.go"}`)))
	if !strings.Contains(logs.String(), `"reason":"not-granted"`) {
		t.Fatalf("log: %s", logs.String())
	}
	refused(t, cl.do(signed(n, id, "pair.issue", `{}`))) // local-only, never reachable remotely
}

func TestStaleTamperedAndMixedRequestsAreRefused(t *testing.T) {
	n, logs, srv := startRemote(t)
	id := pairDevice(t, n, srv)
	other := pairDevice(t, n, srv)
	cl := dialRemote(t, srv)
	old := protocol.Request{ID: "old", Action: "cursor.status", Args: json.RawMessage(`{}`)}
	capability.Sign(&old, id, n.rem.self, time.Now().Add(-3*time.Minute), "nonce-old-0000000")
	refused(t, cl.do(old))
	tampered := signed(n, id, "conversation.send", `{"id":"c1","text":"a"}`)
	tampered.Args = json.RawMessage(`{"id":"c1","text":"b"}`)
	refused(t, cl.do(tampered))
	for _, want := range []string{`"reason":"stale"`, `"reason":"bad-signature"`} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("log lacks %s: %s", want, logs.String())
		}
	}
	if res := cl.do(signed(n, id, "cursor.status", `{}`)); !res.OK {
		t.Fatalf("own request: %+v", res)
	}
	// a connection belongs to the first device verified on it
	refused(t, cl.do(signed(n, other, "cursor.status", `{}`)))
	if !strings.Contains(logs.String(), `"reason":"device-mismatch"`) {
		t.Fatalf("log: %s", logs.String())
	}
}

func TestPairingIsRateLimitedPerSource(t *testing.T) {
	n, logs, srv := startRemote(t)
	pub, _ := identity.Generate()
	for i := 0; i < pairPerMinute; i++ {
		if status, _ := postPair(t, srv.URL, "00000000", identity.EncodePublic(pub.Public())); status != http.StatusForbidden {
			t.Fatalf("attempt %d: %d", i+1, status)
		}
	}
	code := issueCode(t, n)
	if status, _ := postPair(t, srv.URL, code, identity.EncodePublic(pub.Public())); status != http.StatusTooManyRequests {
		t.Fatalf("attempt over the limit: %d", status)
	}
	if status, _ := postPair(t, srv.URL, code, identity.EncodePublic(pub.Public())); status != http.StatusTooManyRequests {
		t.Fatalf("locked source: %d", status)
	}
	if got := strings.Count(logs.String(), "pairing locked"); got != 1 {
		t.Fatalf("lock logged %d times", got)
	}
	if strings.Contains(logs.String(), "00000000") || strings.Contains(logs.String(), code) {
		t.Fatal("codes must not reach the log")
	}

	clock := time.Unix(1_800_000_000, 0)
	l := newPairLimiter(func() time.Time { return clock })
	for i := 0; i < pairPerMinute; i++ {
		if ok, _ := l.allow("100.64.0.2"); !ok {
			t.Fatalf("attempt %d refused", i+1)
		}
	}
	if ok, locked := l.allow("100.64.0.2"); ok || !locked {
		t.Fatal("sixth attempt within a minute must lock")
	}
	if ok, _ := l.allow("100.64.0.3"); !ok {
		t.Fatal("other sources are not affected")
	}
	clock = clock.Add(pairLockout - time.Second)
	if ok, _ := l.allow("100.64.0.2"); ok {
		t.Fatal("still locked")
	}
	clock = clock.Add(2 * time.Second)
	if ok, _ := l.allow("100.64.0.2"); !ok {
		t.Fatal("lock must end after 5 minutes")
	}
}

func TestSubscribeReplaysThenStreams(t *testing.T) {
	n, _, srv := startRemote(t)
	id := pairDevice(t, n, srv)
	hook(t, n, "afterAgentThought", `{"conversation_id":"c1","generation_id":"g1","text":"before"}`)
	quiet := dialRemote(t, srv)
	if res := quiet.do(signed(n, id, "cursor.status", `{}`)); !res.OK {
		t.Fatal(res)
	}
	cl := dialRemote(t, srv)
	if res := cl.do(signed(n, id, "conversation.subscribe", `{"id":"c1","on":true}`)); !res.OK {
		t.Fatalf("subscribe %+v", res)
	}
	ev, ok := cl.event(time.Second)
	if !ok || ev.Conversation != "c1" || !strings.Contains(string(ev.Data), `"before"`) {
		t.Fatalf("replay %+v", ev)
	}
	hook(t, n, "afterAgentResponse", `{"conversation_id":"c1","generation_id":"g1","text":"live"}`)
	for {
		ev, ok = cl.event(time.Second)
		if !ok {
			t.Fatal("no live event")
		}
		if strings.Contains(string(ev.Data), `"live"`) {
			break
		}
	}
	// other conversations stay out; node-wide events come in
	hook(t, n, "afterAgentThought", `{"conversation_id":"c2","text":"elsewhere"}`)
	n.EmitData(protocol.EventConversation, "c2", interruptEvent{Type: eventInterrupt, Class: "billing", Action: "notify"})
	for {
		ev, ok = cl.event(time.Second)
		if !ok {
			t.Fatal("the interrupt of c2 must reach every subscribed connection")
		}
		if strings.Contains(string(ev.Data), "elsewhere") {
			t.Fatal("unwatched conversation leaked")
		}
		if strings.Contains(string(ev.Data), `"interrupt"`) {
			break
		}
	}
	// a connection that never subscribed receives nothing
	if ev, ok := quiet.event(300 * time.Millisecond); ok {
		t.Fatalf("unsubscribed connection got %s %s", ev.Type, ev.Data)
	}
	if res := cl.do(signed(n, id, "conversation.subscribe", `{"id":"c1","on":false}`)); !res.OK {
		t.Fatal(res)
	}
	if _, err := call(t, n, "conversation.subscribe", `{"id":"c1"}`); code(err) != protocol.CodeUnsupported {
		t.Fatalf("local rpc subscribe: %v", err)
	}
}

func TestHelloWithoutCommonVersionIsClosed(t *testing.T) {
	_, _, srv := startRemote(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	_ = wsjson.Write(ctx, c, protocol.Hello{Kind: protocol.KindHello, Versions: []int{99}})
	var h protocol.Hello
	_ = wsjson.Read(ctx, c, &h)
	var next json.RawMessage
	if err := wsjson.Read(ctx, c, &next); err == nil {
		t.Fatalf("connection still open: %s", next)
	}
	// a browser page from another origin cannot open the socket
	_, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/ws", &websocket.DialOptions{HTTPHeader: http.Header{"Origin": []string{"https://evil.example"}}})
	if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("foreign origin: %v %v", resp, err)
	}
}

// Spec: 旧版页面 — a client that only speaks protocol v1, by its hello or by
// a request, is closed with the reason before anything else, with the close
// code of a version mismatch (4409). The request is not run.
func TestV1HelloIsClosedWithAReason(t *testing.T) {
	n, _, srv := startRemote(t)
	id := pairDevice(t, n, srv)
	hook(t, n, "afterAgentThought", `{"conversation_id":"c1","generation_id":"g1","text":"t"}`) // a send would queue
	const reason = "protocol: this node speaks v2; reload the page or update tether"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	open := func(versions ...int) *websocket.Conn {
		t.Helper()
		c, _, err := websocket.Dial(ctx, wsURL(srv), nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.CloseNow() })
		if err := wsjson.Write(ctx, c, protocol.Hello{Kind: protocol.KindHello, Versions: versions, Software: "tether-pwa/0"}); err != nil {
			t.Fatal(err)
		}
		return c
	}
	closedWithTheReason := func(what string, c *websocket.Conn) {
		t.Helper()
		_, data, err := c.Read(ctx)
		var ce websocket.CloseError
		if err == nil || !errors.As(err, &ce) || ce.Code != 4409 || ce.Reason != reason {
			t.Fatalf("%s: want close 4409 %q, got %v %s", what, reason, err, data)
		}
	}

	closedWithTheReason("v1 hello", open(1)) // no hello of the node comes first

	c := open(protocol.Version)
	var h protocol.Hello
	if err := wsjson.Read(ctx, c, &h); err != nil || h.Kind != protocol.KindHello {
		t.Fatalf("hello: %+v %v", h, err)
	}
	old := signed(n, id, "conversation.send", `{"id":"c1","text":"from a v1 page"}`)
	old.V = 1
	if err := wsjson.Write(ctx, c, old); err != nil {
		t.Fatal(err)
	}
	closedWithTheReason("v1 request", c)
	if got := queueTexts(t, n, "c1"); got != "" {
		t.Fatalf("the v1 request ran: queue %q", got)
	}
}

// A client refused for a retired protocol version leaves one log line per
// source and minute (a page that is not reloaded reconnects every few
// seconds): the reason and the source, nothing the client sent.
func TestRetiredProtocolIsLoggedOncePerSourceAMinute(t *testing.T) {
	clock := &testClock{}
	n, logs := startBridgeNodeWith(t, Options{Now: clock.Now})
	srv := httptest.NewServer(n.rem)
	t.Cleanup(srv.Close)
	const canary = "CANARYFROMTHECLIENT"
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	refusedV1 := func(what string, byRequest bool) {
		t.Helper()
		c, _, err := websocket.Dial(ctx, wsURL(srv), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer c.CloseNow()
		versions := []int{1}
		if byRequest {
			versions = []int{protocol.Version}
		}
		if err := wsjson.Write(ctx, c, protocol.Hello{Kind: protocol.KindHello, Versions: versions, Device: "dev_" + canary, Software: "tether-pwa/" + canary}); err != nil {
			t.Fatal(err)
		}
		if byRequest {
			var h protocol.Hello
			if err := wsjson.Read(ctx, c, &h); err != nil {
				t.Fatal(err)
			}
			old := protocol.Request{Kind: protocol.KindReq, V: 1, ID: canary, TS: 1, Nonce: canary, Device: "dev_" + canary, Action: "cursor.status"}
			if err := wsjson.Write(ctx, c, old); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := c.Read(ctx); websocket.CloseStatus(err) != 4409 {
			t.Fatalf("%s: want close 4409, got %v", what, err)
		}
	}
	lines := func() []string {
		var out []string
		for _, line := range strings.Split(logs.String(), "\n") {
			if strings.Contains(line, `"reason":"retired-protocol"`) {
				out = append(out, line)
			}
		}
		return out
	}

	refusedV1("v1 hello", false)
	if got := lines(); len(got) != 1 || !strings.Contains(got[0], `"msg":"remote connection closed"`) || !strings.Contains(got[0], `"source":"127.0.0.1"`) {
		t.Fatalf("log lines: %q", got)
	}
	refusedV1("v1 hello again", false)
	refusedV1("v1 request", true)
	if got := lines(); len(got) != 1 {
		t.Fatalf("within a minute, %d lines from one source", len(got))
	}
	clock.Skip(time.Minute)
	refusedV1("v1 hello a minute later", false)
	if got := lines(); len(got) != 2 {
		t.Fatalf("a minute later, %d lines", len(got))
	}
	if strings.Contains(logs.String(), canary) {
		t.Fatalf("what the client sent reached the log: %s", logs.String())
	}
}

// selfSigned writes a throwaway certificate for 127.0.0.1.
func selfSigned(t *testing.T, dir string) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "tether test"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kder, _ := x509.MarshalECPrivateKey(key)
	certPath, keyPath := filepath.Join(dir, "node.crt"), filepath.Join(dir, "node.key")
	_ = os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	_ = os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kder}), 0o600)
	return certPath, keyPath
}

func TestTailnetEntryServesTLSWithTheConfiguredCertificate(t *testing.T) {
	dir := t.TempDir()
	certPath, keyPath := selfSigned(t, dir)
	n, _ := startBridgeNodeLogs(t, func(c *config.Node) { c.Listen.TLSCert, c.Listen.TLSKey = certPath, keyPath })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = n.serveRemote(ln) }()
	pemCert, _ := os.ReadFile(certPath)
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(pemCert)
	hc := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}}
	dev, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	var resp *http.Response
	for i := 0; i < 50; i++ {
		resp, err = hc.Post("https://"+ln.Addr().String()+"/pair", "application/json", strings.NewReader(`{"code":"12345678","public_key":"`+identity.EncodePublic(dev.Public())+`"}`))
		if err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.TLS == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("TLS pair: tls=%v status=%d", resp.TLS != nil, resp.StatusCode)
	}
	plain := &http.Client{Timeout: 2 * time.Second}
	if r, err := plain.Get("http://" + ln.Addr().String() + "/pair"); err == nil && r.StatusCode < 400 {
		t.Fatal("plain HTTP must not be served when a certificate is configured")
	}
}

// v1: every action a paired device gets by default has a handler.
func TestEveryDefaultGrantIsWired(t *testing.T) {
	n, _ := newTestNode(t)
	for a := range capability.DefaultSet() {
		r, ok := n.routes[string(a)]
		if !ok || r.localOnly {
			t.Fatalf("%s is granted by default but has no remote handler", a)
		}
	}
	if r, ok := n.routes[actionPairIssue]; !ok || !r.localOnly {
		t.Fatal("pair.issue must exist and stay local-only")
	}
}

// The tailnet address may come up after the node (Tailscale starting
// later); the node keeps trying and serves once it can bind.
func TestTailnetBindIsRetried(t *testing.T) {
	n, logs := startBridgeNodeLogs(t)
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := busy.Addr().String()
	n.cfg.Listen.Tailnet = addr // tests bind loopback; config only admits 100.64.0.0/10
	n.tailnetRetry = 50 * time.Millisecond
	go n.serveTailnet()
	waitFor(t, 2*time.Second, func() bool { return strings.Contains(logs.String(), "tailnet address not available yet") })
	busy.Close()
	waitFor(t, 3*time.Second, func() bool {
		resp, err := http.Get("http://" + addr + "/pair")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusMethodNotAllowed
	})
	if got := strings.Count(logs.String(), "tailnet address not available yet"); got != 1 {
		t.Fatalf("the wait is logged once, got %d", got)
	}
	if !strings.Contains(logs.String(), "plain HTTP") {
		t.Fatal("without a certificate the node warns that the entry is plain HTTP")
	}
}
