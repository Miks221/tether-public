package node

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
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

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/e2e"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/relay"
)

const relayTestHost = "relay.example.com"

// testRelay is a real relay on loopback ports.
type testRelay struct {
	t      *testing.T
	addr   string // its public listener
	admin  string
	roster string
	cancel context.CancelFunc
	done   chan error
}

// startTestRelay runs a relay on addr ("127.0.0.1:0" for any port) that
// lets nodes connect.
func startTestRelay(t *testing.T, addr string, nodes ...*identity.Identity) *testRelay {
	t.Helper()
	roster := filepath.Join(t.TempDir(), "relay-nodes")
	var lines []string
	for _, id := range nodes {
		lines = append(lines, relay.RosterLine(id.ID(), id.Public(), "test"))
	}
	if err := os.WriteFile(roster, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return runTestRelay(t, addr, roster)
}

func runTestRelay(t *testing.T, addr, roster string) *testRelay {
	t.Helper()
	r, err := relay.New(config.Relay{Listen: "127.0.0.1:7430", Admin: "127.0.0.1:7431", Host: relayTestHost, Nodes: roster}, relay.Options{})
	if err != nil {
		t.Fatal(err)
	}
	var pub net.Listener
	for deadline := time.Now().Add(3 * time.Second); ; {
		if pub, err = net.Listen("tcp", addr); err == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond) // the port of a relay that just stopped
	}
	if err != nil {
		t.Fatal(err)
	}
	adm, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	tr := &testRelay{t: t, addr: pub.Addr().String(), admin: adm.Addr().String(), roster: roster, cancel: cancel, done: make(chan error, 1)}
	go func() { tr.done <- r.Serve(ctx, pub, adm) }()
	t.Cleanup(tr.stop)
	return tr
}

// stop stops the relay and waits for it.
func (r *testRelay) stop() {
	if r.cancel == nil {
		return
	}
	r.cancel()
	r.cancel = nil
	<-r.done
}

// counts is the relay's admin counts.
func (r *testRelay) counts() map[string]int {
	r.t.Helper()
	resp, err := http.Get("http://" + r.admin + "/counts")
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	var c map[string]int
	if err := json.NewDecoder(resp.Body).Decode(&c); err != nil {
		r.t.Fatal(err)
	}
	return c
}

// startRelayNode runs a relay and a node configured to connect to it, and
// serves the node's tailnet entry on another loopback port.
func startRelayNode(t *testing.T) (*Node, *syncBuffer, *testRelay, *httptest.Server) {
	t.Helper()
	return startRelayNodeLogging(t, slog.LevelInfo)
}

// startRelayNodeLogging is startRelayNode logging from level up.
func startRelayNodeLogging(t *testing.T, level slog.Level) (*Node, *syncBuffer, *testRelay, *httptest.Server) {
	t.Helper()
	cfgDir := filepath.Join(t.TempDir(), "config")
	id, _, err := identity.LoadOrGenerate(config.Node{Paths: config.Paths{Config: cfgDir}}.IdentityPath())
	if err != nil {
		t.Fatal(err)
	}
	rel := startTestRelay(t, "127.0.0.1:0", id)
	n, logs := startRelayClientNode(t, level, "ws://"+rel.addr, cfgDir)
	srv := httptest.NewServer(n.rem)
	t.Cleanup(srv.Close)
	waitUntil(t, "the node connects to the relay", 5*time.Second, func() bool { return n.relay.status().Connected })
	return n, logs, rel, srv
}

// startRelayClientNode runs a node whose relay entry dials base, with its
// configuration in cfgDir ("" for a new one).
func startRelayClientNode(t *testing.T, level slog.Level, base, cfgDir string) (*Node, *syncBuffer) {
	t.Helper()
	return startBridgeNodeLogging(t, level, Options{RelayBase: base, relayBackoffMin: 50 * time.Millisecond}, func(c *config.Node) {
		if cfgDir != "" {
			c.Paths.Config = cfgDir
		}
		c.Relay = config.NodeRelay{URL: "wss://" + relayTestHost, Name: "desk"}
	})
}

// fakeRelay plays the relay to one node with a control secret the test
// knows, and sends the opens the test asks for.
type fakeRelay struct {
	t      *testing.T
	srv    *httptest.Server
	secret []byte
	ctl    chan *websocket.Conn // the node's control connection, once answered
	hold   chan struct{}        // closed at the end; call backs wait for it
	// hangDial leaves call backs without an answer to their upgrade
	hangDial bool

	inFlight, peak atomic.Int32
	holdOnce       sync.Once
	mu             sync.Mutex
	bearers        []string               // Authorization of every call back
	closes         []websocket.StatusCode // how the node closed the call backs and spares that ended

	noSpares    bool                 // an old relay: the spare endpoint is not there
	spareHits   atomic.Int32         // spare connections the node asked for
	spareProofs atomic.Int32         // the ones whose Authorization was right
	spares      chan *websocket.Conn // the spares the node made, to write opens on
}

func startFakeRelay(t *testing.T, hangDial bool) *fakeRelay {
	t.Helper()
	f := &fakeRelay{t: t, secret: make([]byte, 32), ctl: make(chan *websocket.Conn, 1), hold: make(chan struct{}), hangDial: hangDial}
	if _, err := rand.Read(f.secret); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/relay/v1/node", f.control)
	mux.HandleFunc("/relay/v1/node/session/", f.callBack)
	mux.HandleFunc("/relay/v1/node/spare/", f.spare)
	f.spares = make(chan *websocket.Conn, 16)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(func() {
		f.release()
		f.srv.CloseClientConnections()
		f.srv.Close()
	})
	return f
}

func (f *fakeRelay) control(w http.ResponseWriter, r *http.Request) {
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	ctx := r.Context()
	if err := wsjson.Write(ctx, ws, map[string]any{"v": 1, "challenge": strings.Repeat("ab", 32)}); err != nil {
		return
	}
	var answer map[string]any
	if err := wsjson.Read(ctx, ws, &answer); err != nil {
		return
	}
	if err := wsjson.Write(ctx, ws, map[string]any{"v": 1, "ok": true, "control_secret": hex.EncodeToString(f.secret)}); err != nil {
		return
	}
	f.ctl <- ws
	for {
		if _, _, err := ws.Read(ctx); err != nil {
			return
		}
	}
}

func (f *fakeRelay) callBack(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.bearers = append(f.bearers, r.Header.Get("Authorization"))
	f.mu.Unlock()
	n := f.inFlight.Add(1)
	defer f.inFlight.Add(-1)
	for p := f.peak.Load(); n > p && !f.peak.CompareAndSwap(p, n); p = f.peak.Load() {
	}
	if f.hangDial {
		select {
		case <-f.hold:
		case <-r.Context().Done():
		}
		return
	}
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	go func() {
		select {
		case <-f.hold:
			cancel()
		case <-ctx.Done():
		}
	}()
	_, _, err = ws.Read(ctx)
	var ce websocket.CloseError
	if errors.As(err, &ce) {
		f.mu.Lock()
		f.closes = append(f.closes, ce.Code)
		f.mu.Unlock()
	}
}

// spare is the node's spare connection: with the HMAC of PrefixRelaySpare
// and its id under the control secret, as the relay would check it.
func (f *fakeRelay) spare(w http.ResponseWriter, r *http.Request) {
	f.spareHits.Add(1)
	if f.noSpares {
		http.NotFound(w, r)
		return
	}
	node := strings.TrimPrefix(r.URL.Path, "/relay/v1/node/spare/")
	m := hmac.New(sha256.New, f.secret)
	m.Write([]byte(protocol.PrefixRelaySpare + node))
	if r.Header.Get("Authorization") != "Bearer "+hex.EncodeToString(m.Sum(nil)) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	f.spareProofs.Add(1)
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	f.spares <- ws
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	go func() {
		select {
		case <-f.hold:
			cancel()
		case <-ctx.Done():
		}
	}()
	_, _, err = ws.Read(ctx)
	var ce websocket.CloseError
	if errors.As(err, &ce) {
		f.mu.Lock()
		f.closes = append(f.closes, ce.Code)
		f.mu.Unlock()
	}
}

// nextSpare waits for a spare the node made.
func (f *fakeRelay) nextSpare() *websocket.Conn {
	f.t.Helper()
	select {
	case ws := <-f.spares:
		return ws
	case <-time.After(5 * time.Second):
		f.t.Fatal("the node made no spare connection")
	}
	return nil
}

// release lets every call back go on.
func (f *fakeRelay) release() { f.holdOnce.Do(func() { close(f.hold) }) }

// open sends the node an open for session sid from addr.
func (f *fakeRelay) open(ws *websocket.Conn, sid, addr, mode string) {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := wsjson.Write(ctx, ws, map[string]any{"v": 1, "open": sid, "addr": addr, "mode": mode}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fakeRelay) closedWith() []websocket.StatusCode {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.closes)
}

// connectFake runs a node against f and returns the control connection.
func connectFake(t *testing.T, f *fakeRelay, level slog.Level) (*Node, *syncBuffer, *websocket.Conn) {
	t.Helper()
	n, logs := startRelayClientNode(t, level, "ws"+strings.TrimPrefix(f.srv.URL, "http"), "")
	select {
	case ws := <-f.ctl:
		waitUntil(t, "the node reports the relay", 2*time.Second, func() bool { return n.relay.status().Connected })
		return n, logs, ws
	case <-time.After(5 * time.Second):
		t.Fatal("the node did not answer the challenge")
	}
	return nil, nil, nil
}

func sidOf(i int) string { return fmt.Sprintf("%032x", i+1) }

func TestCompromisedRelayCannotFloodTheNode(t *testing.T) {
	f := startFakeRelay(t, true)
	n, _, ctl := connectFake(t, f, slog.LevelInfo)
	for i := range 200 {
		f.open(ctl, sidOf(i), fmt.Sprintf("198.51.100.%d", i%250+1), "session")
	}
	time.Sleep(500 * time.Millisecond)
	if p := f.peak.Load(); p == 0 || p > relayMaxCallBacks {
		t.Fatalf("%d call backs in flight at most, want 1 to %d", p, relayMaxCallBacks)
	}
	// the tailnet and loopback entries are untouched
	if _, err := call(t, n, "cursor.status", `{}`); err != nil {
		t.Fatal(err)
	}
}

func TestRelaySessionsOverTheSourceLimitAreClosedWith4429(t *testing.T) {
	f := startFakeRelay(t, false)
	n, _, ctl := connectFake(t, f, slog.LevelInfo)
	for i := range remotePerSource + 1 {
		f.open(ctl, sidOf(i), "203.0.113.9", "session")
	}
	waitUntil(t, "the fifth call back is closed", 3*time.Second, func() bool { return len(f.closedWith()) == 1 })
	if c := f.closedWith(); c[0] != 4429 {
		t.Fatalf("closed with %v", c)
	}
	if total, unverified := slots(n); total != remotePerSource || unverified != remotePerSource {
		t.Fatalf("node slots: %d total, %d unverified", total, unverified)
	}
	// every slot comes back once the handshakes end
	f.release()
	waitUntil(t, "the slots are given back", 3*time.Second, func() bool { total, _ := slots(n); return total == 0 })
}

func TestNodeLogsCarryNoSecretTheRelayGave(t *testing.T) {
	f := startFakeRelay(t, false)
	_, logs, ctl := connectFake(t, f, slog.LevelDebug)
	var sids []string
	for i := range 3 {
		sids = append(sids, sidOf(1000+i))
		f.open(ctl, sids[i], "203.0.113.1", "session")
	}
	f.open(ctl, "not-a-session", "203.0.113.1", "session")
	waitUntil(t, "the call backs", 2*time.Second, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return len(f.bearers) == 3 })
	ctl.Close(websocket.StatusCode(4401), "relay: stop")
	waitUntil(t, "the node logs the disconnection", 3*time.Second, func() bool { return strings.Contains(logs.String(), "relay disconnected") })
	out := logs.String()
	secrets := []string{hex.EncodeToString(f.secret), base64.StdEncoding.EncodeToString(f.secret), base64.RawURLEncoding.EncodeToString(f.secret)}
	f.mu.Lock()
	for _, b := range f.bearers {
		token := strings.TrimPrefix(b, "Bearer ")
		raw, _ := hex.DecodeString(token)
		secrets = append(secrets, token, base64.StdEncoding.EncodeToString(raw), base64.RawURLEncoding.EncodeToString(raw))
	}
	f.mu.Unlock()
	secrets = append(secrets, sids...)
	for _, s := range secrets {
		if strings.Contains(out, s) {
			t.Fatalf("the node's log carries %q:\n%s", s, out)
		}
	}
	if !strings.Contains(out, "relay connected") || !strings.Contains(out, "4401") {
		t.Fatalf("the log lacks the connection or how it ended:\n%s", out)
	}
}

func waitUntil(t *testing.T, what string, limit time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within %v", what, limit)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// dialRelaySession runs the client's side of the end-to-end handshake with
// n through the relay, as dev from address src.
func dialRelaySession(t *testing.T, rel *testRelay, n *Node, dev *identity.Identity, src string) (*e2e.Session, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws://"+rel.addr+"/relay/v1/c/"+n.rem.self,
		&websocket.DialOptions{HTTPHeader: http.Header{"CF-Connecting-IP": {src}}})
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { ws.CloseNow() })
	ws.SetReadLimit(e2e.MaxNodeMessage)
	return e2e.Dial(ctx, relayConn{ws}, e2e.Client{Mode: e2e.ModeSession, NodeID: n.rem.self, NodeKey: n.rem.id.Public(), Device: dev})
}

// dialRelay is a client of n through the relay: a session for dev after
// the hellos.
func dialRelay(t *testing.T, rel *testRelay, n *Node, dev *identity.Identity, src string) (*client, *e2e.Session) {
	t.Helper()
	s, err := dialRelaySession(t, rel, n, dev, src)
	if err != nil {
		t.Fatalf("dial through the relay: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	write := func(ctx context.Context, v any) error {
		frame, err := protocol.Encode(v)
		if err != nil {
			return err
		}
		return s.Write(ctx, frame)
	}
	if err := write(ctx, protocol.Hello{Kind: protocol.KindHello, Versions: []int{protocol.Version}, Software: "test"}); err != nil {
		t.Fatal(err)
	}
	raw, err := s.Read(ctx)
	var h protocol.Hello
	if err != nil || json.Unmarshal(raw, &h) != nil || h.Kind != protocol.KindHello || h.Node != n.rem.self {
		t.Fatalf("node hello %s %v", raw, err)
	}
	cl := &client{t: t, write: write, in: make(chan map[string]json.RawMessage, 256)}
	go func() {
		defer close(cl.in)
		for {
			raw, err := s.Read(context.Background())
			if err != nil {
				return
			}
			var f map[string]json.RawMessage
			if json.Unmarshal(raw, &f) == nil {
				cl.in <- f
			}
		}
	}()
	return cl, s
}

func TestRelayBackoffStaysWithinAMinute(t *testing.T) {
	d := defaultRelayBackoffMin
	for range 20 {
		for range 50 {
			if w := jitter(d); w > relayBackoffMax || w < d/2 || w > d {
				t.Fatalf("a wait of %v for a backoff of %v", w, d)
			}
		}
		d = nextBackoff(d)
	}
	if d != relayBackoffMax {
		t.Fatalf("the backoff stopped at %v", d)
	}
}

func TestRelayReconnectWakesBackoff(t *testing.T) {
	if capability.Known("relay.reconnect") {
		t.Fatal("relay.reconnect is local-only and must not be a device capability")
	}
	n, _ := newTestNode(t)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "no", http.StatusForbidden)
	}))
	t.Cleanup(srv.Close)
	base := "ws" + strings.TrimPrefix(srv.URL, "http")
	o := newRelayOut(n, n.rem.id, base)
	o.backoffMin = 30 * time.Second
	o.ping = time.Hour
	n.setRelay(o)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go o.run(ctx)

	waitRelayHits(t, &hits, 1)
	if _, err := n.Do(context.Background(), Caller{Remote: true, Device: "dev_x", Entry: entryRelay}, "relay.reconnect", nil); code(err) != protocol.CodeUnauthorized {
		t.Fatalf("remote relay.reconnect: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	if hits.Load() != 1 {
		t.Fatalf("backoff woke without a local reconnect: %d hits", hits.Load())
	}
	start := time.Now()
	if _, err := n.Do(context.Background(), Caller{}, "relay.reconnect", nil); err != nil {
		t.Fatal(err)
	}
	waitRelayHits(t, &hits, 2)
	if time.Since(start) > 5*time.Second {
		t.Fatalf("reconnect took %s; the backoff sleep was not woken", time.Since(start))
	}
}

func TestRelayWakeWhileConnectedDoesNotSkipBackoff(t *testing.T) {
	f := startFakeRelay(t, false)
	base := "ws" + strings.TrimPrefix(f.srv.URL, "http")
	n, _ := startBridgeNodeLogging(t, slog.LevelError, Options{RelayBase: base, relayBackoffMin: 30 * time.Second}, func(c *config.Node) {
		c.Relay = config.NodeRelay{URL: "wss://" + relayTestHost, Name: "desk"}
	})
	var ws *websocket.Conn
	select {
	case ws = <-f.ctl:
	case <-time.After(5 * time.Second):
		t.Fatal("the node did not connect")
	}
	waitUntil(t, "the node reports the relay", 2*time.Second, func() bool { return n.relay.status().Connected })
	if _, err := n.Do(context.Background(), Caller{}, "relay.reconnect", nil); err != nil {
		t.Fatal(err)
	}
	ws.Close(websocket.StatusGoingAway, "drop")
	select {
	case <-f.ctl:
		t.Fatal("a wake during the connection skipped the backoff")
	case <-time.After(500 * time.Millisecond):
	}
}

func waitRelayHits(t *testing.T, hits *atomic.Int32, n int32) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for hits.Load() < n {
		if time.Now().After(deadline) {
			t.Fatalf("got %d relay dials, want %d", hits.Load(), n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestNodeConnectsToTheRelayAndReportsIt(t *testing.T) {
	n, _, rel, _ := startRelayNode(t)
	res, err := call(t, n, "cursor.status", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(res)
	var st struct {
		Relay RelayStatus `json:"relay"`
	}
	_ = json.Unmarshal(raw, &st)
	if !st.Relay.Configured || !st.Relay.Connected || st.Relay.Since == 0 || st.Relay.LastError != "" || st.Relay.URL != "wss://"+relayTestHost {
		t.Fatalf("cursor.status relay: %s", raw)
	}
	if c := rel.counts(); c["nodes_connected"] != 1 {
		t.Fatalf("relay counts: %v", c)
	}
	// a node without [relay] says so
	plain, _ := newTestNode(t)
	res, _ = call(t, plain, "cursor.status", `{}`)
	raw, _ = json.Marshal(res)
	if !strings.Contains(string(raw), `"relay":{"configured":false,"connected":false}`) {
		t.Fatalf("cursor.status without a relay: %s", raw)
	}
}

func TestNodeReconnectsAfterRelayRestart(t *testing.T) {
	n, _, rel, srv := startRelayNode(t)
	dev := pairDevice(t, n, srv)
	rel.stop()
	waitUntil(t, "the node sees the relay gone", 5*time.Second, func() bool { return !n.relay.status().Connected })
	if st := n.relay.status(); st.LastError == "" {
		t.Fatalf("no reason for the disconnection: %+v", st)
	}
	// the loopback and tailnet entries go on meanwhile
	if _, err := call(t, n, "cursor.status", `{}`); err != nil {
		t.Fatalf("the loopback entry while the relay is down: %v", err)
	}
	cl := dialRemote(t, srv)
	if res := cl.do(signed(n, dev, "cursor.status", `{}`)); !res.OK {
		t.Fatalf("the tailnet entry while the relay is down: %+v", res)
	}
	time.Sleep(500 * time.Millisecond)
	again := runTestRelay(t, rel.addr, rel.roster)
	start := time.Now()
	waitUntil(t, "the node reconnects", 3*time.Second, func() bool { return n.relay.status().Connected })
	t.Logf("reconnected %v after the relay came back", time.Since(start))
	// and a client gets through again
	rc, _ := dialRelay(t, again, n, dev, "203.0.113.7")
	if res := rc.do(signed(n, dev, "cursor.status", `{}`)); !res.OK {
		t.Fatalf("a session after the restart: %+v", res)
	}
}

// bigHistory is a conversation page of more than 1 MiB.
func bigHistory() *fakeHistory {
	var page db.Page
	for i := range 24 {
		page.Bubbles = append(page.Bubbles, db.Bubble{ID: "b" + string(rune('a'+i)), RowID: int64(i + 1), Role: "assistant", Text: strings.Repeat("x", 60<<10)})
	}
	return &fakeHistory{page: page, list: []db.Conversation{{ID: "c1", Title: "One", UpdatedAt: 2, Status: "completed"}}}
}

func TestRelaySessionMatchesTailnet(t *testing.T) {
	n, _, rel, srv := startRelayNode(t)
	n.SetHistory(bigHistory())
	dev := pairDevice(t, n, srv)
	tail := dialRemote(t, srv)
	tail.c.SetReadLimit(e2e.MaxNodeMessage)
	rc, _ := dialRelay(t, rel, n, dev, "203.0.113.7")
	for _, a := range []struct{ action, args string }{
		{"conversations.list", `{"limit":5}`},
		{"conversation.read", `{"id":"c1","limit":500}`},
		{"cursor.status", `{}`},
	} {
		viaTailnet, viaRelay := tail.do(signed(n, dev, a.action, a.args)), rc.do(signed(n, dev, a.action, a.args))
		tr, _ := json.Marshal(viaTailnet)
		rr, _ := json.Marshal(viaRelay)
		viaTailnet.ID, viaRelay.ID = "", ""
		tn, _ := json.Marshal(viaTailnet)
		rn, _ := json.Marshal(viaRelay)
		if string(tn) != string(rn) {
			t.Fatalf("%s: tailnet %.200s, relay %.200s", a.action, tr, rr)
		}
		if a.action == "conversation.read" && (len(rr) <= 1<<20 || !viaRelay.OK) {
			t.Fatalf("the page through the relay: %d bytes, ok %v", len(rr), viaRelay.OK)
		}
	}
	// a request signed by another paired device is refused and ends the
	// session the relay entry bound to dev
	other := pairDevice(t, n, srv)
	refused(t, rc.do(signed(n, other, "cursor.status", `{}`)))
	if _, ok := rc.event(2 * time.Second); ok {
		t.Fatal("the session went on after a request of another device")
	}
	if c := rel.counts(); c["sessions_authenticated"] != 0 {
		t.Fatalf("relay counts after the session ended: %v", c)
	}
}

func TestRelaySessionIsAuthenticatedAtTheRelay(t *testing.T) {
	n, _, rel, srv := startRelayNode(t)
	dev := pairDevice(t, n, srv)
	rc, _ := dialRelay(t, rel, n, dev, "203.0.113.7")
	if res := rc.do(signed(n, dev, "cursor.status", `{}`)); !res.OK {
		t.Fatal(res.Error)
	}
	if c := rel.counts(); c["sessions_authenticated"] != 1 || c["sessions_unauthenticated"] != 0 {
		t.Fatalf("relay counts: %v", c)
	}
	if total, unverified := slots(n); total != 1 || unverified != 0 {
		t.Fatalf("node slots: %d total, %d unverified", total, unverified)
	}
}

func TestUnpairedDeviceIsRefusedThroughTheRelay(t *testing.T) {
	n, logs, rel, _ := startRelayNode(t)
	stranger, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dialRelaySession(t, rel, n, stranger, "203.0.113.7"); !errors.Is(err, e2e.ErrRefused) {
		t.Fatalf("an unpaired device: %v", err)
	}
	waitUntil(t, "the node logs the refusal", 2*time.Second, func() bool { return strings.Contains(logs.String(), "device-refused") })
	waitUntil(t, "the slot is given back", 2*time.Second, func() bool { total, _ := slots(n); return total == 0 })
}

func TestRevokedDeviceLosesItsRelaySession(t *testing.T) {
	n, _, rel, srv := startRelayNode(t)
	n.remotePing = 100 * time.Millisecond
	dev := pairDevice(t, n, srv)
	rc, s := dialRelay(t, rel, n, dev, "203.0.113.7")
	if res := rc.do(signed(n, dev, "cursor.status", `{}`)); !res.OK {
		t.Fatal(res.Error)
	}
	if _, err := call(t, n, "devices.revoke", `{"id":"`+dev.ID()+`"}`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := s.Read(ctx); err == nil || ctx.Err() != nil {
		t.Fatalf("the session of a revoked device: %v", err)
	}
	if _, err := dialRelaySession(t, rel, n, dev, "203.0.113.7"); !errors.Is(err, e2e.ErrRefused) {
		t.Fatalf("a revoked device dials again: %v", err)
	}
}

func TestRelayEventArrivesWithin2s(t *testing.T) {
	n, _, rel, srv := startRelayNode(t)
	dev := pairDevice(t, n, srv)
	rc, _ := dialRelay(t, rel, n, dev, "203.0.113.7")
	if res := rc.do(signed(n, dev, "conversation.subscribe", `{"id":"c9","on":true}`)); !res.OK {
		t.Fatal(res.Error)
	}
	start := time.Now()
	hook(t, n, "afterAgentResponse", `{"conversation_id":"c9","generation_id":"g1","text":"live"}`)
	for {
		ev, ok := rc.event(2*time.Second - time.Since(start))
		if !ok {
			t.Fatal("no event through the relay within 2s")
		}
		if ev.Conversation == "c9" && strings.Contains(string(ev.Data), `"live"`) {
			t.Logf("event after %v", time.Since(start))
			return
		}
	}
}

func TestRelaySessionSetupTime(t *testing.T) {
	n, _, rel, srv := startRelayNode(t)
	dev := pairDevice(t, n, srv)
	var took []time.Duration
	for range 5 {
		start := time.Now()
		s, err := dialRelaySession(t, rel, n, dev, "203.0.113.7")
		if err != nil {
			t.Fatal(err)
		}
		took = append(took, time.Since(start))
		s.Close(e2e.CloseNormal, "")
	}
	slices.Sort(took)
	if took[2] > 200*time.Millisecond {
		t.Fatalf("C1 to N2 through the relay on loopback: %v", took)
	}
	t.Logf("C1 to N2: %v", took)
}

func TestNodeLogsCarryNoRelaySecrets(t *testing.T) {
	n, logs, rel, srv := startRelayNodeLogging(t, slog.LevelDebug)
	dev := pairDevice(t, n, srv)
	canary := "PRIVATE-RELAY-TEXT-42"
	rc, _ := dialRelay(t, rel, n, dev, "203.0.113.7")
	rc.do(signed(n, dev, "conversations.list", `{"workspace":"`+canary+`"}`))
	stranger, _ := identity.Generate()
	_, _ = dialRelaySession(t, rel, n, stranger, "203.0.113.8")
	rel.stop()
	waitUntil(t, "the node sees the relay gone", 5*time.Second, func() bool { return !n.relay.status().Connected })
	out := logs.String()
	for _, want := range []string{"relay connected", "relay session", "relay session refused", "relay disconnected"} {
		if !strings.Contains(out, want) {
			t.Fatalf("the node did not log %q:\n%s", want, out)
		}
	}
	// control secrets and call back headers are 64 hex digits, session
	// numbers 32
	if m := regexp.MustCompile(`[0-9a-fA-F]{32}`).FindString(out); m != "" || strings.Contains(out, canary) ||
		strings.Contains(strings.ToLower(out), "bearer") || strings.Contains(out, "control_secret") {
		t.Fatalf("the node's log carries a secret (%q):\n%s", m, out)
	}
}

func TestANodeKeepsSparesAtTheRelayAndProvesThemWithTheControlSecret(t *testing.T) {
	f := startFakeRelay(t, false)
	connectFake(t, f, slog.LevelInfo)
	f.nextSpare()
	f.nextSpare()
	time.Sleep(300 * time.Millisecond)
	if hits, proofs := f.spareHits.Load(), f.spareProofs.Load(); hits != relaySpares || proofs != relaySpares {
		t.Fatalf("%d spare connections asked for, %d with a right proof, want %d of each", hits, proofs, relaySpares)
	}
}

func TestAnOldRelayIsAskedForSparesOnceAndTheNodeServesAsBefore(t *testing.T) {
	f := startFakeRelay(t, false)
	f.noSpares = true
	n, _, ctl := connectFake(t, f, slog.LevelInfo)
	time.Sleep(500 * time.Millisecond)
	if hits := f.spareHits.Load(); hits != 1 {
		t.Fatalf("an old relay was asked for spares %d times, want once", hits)
	}
	// a session opened on the control connection is served by a call back
	f.open(ctl, sidOf(0), "203.0.113.9", "session")
	waitUntil(t, "the call back", 3*time.Second, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.bearers) == 1
	})
	if !n.relay.status().Connected {
		t.Fatal("the node dropped the relay")
	}
}

func TestSessionsOpenedOnSparesCountPerSourceAndTheNodeMakesMore(t *testing.T) {
	f := startFakeRelay(t, false)
	n, _, _ := connectFake(t, f, slog.LevelInfo)
	// one more spare comes for every one the relay opens a session on, without waiting for the session
	for i := range remotePerSource + 1 {
		f.open(f.nextSpare(), sidOf(i), "203.0.113.9", "session")
	}
	waitUntil(t, "the fifth session is closed", 3*time.Second, func() bool { return len(f.closedWith()) == 1 })
	if c := f.closedWith(); c[0] != 4429 {
		t.Fatalf("closed with %v", c)
	}
	if total, unverified := slots(n); total != remotePerSource || unverified != remotePerSource {
		t.Fatalf("node slots: %d total, %d unverified", total, unverified)
	}
	f.nextSpare() // and it still keeps its spares
}

func TestAnOpenThatIsNotAnOpenClosesTheSpare(t *testing.T) {
	f := startFakeRelay(t, false)
	connectFake(t, f, slog.LevelInfo)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := f.nextSpare().Write(ctx, websocket.MessageBinary, []byte("not an open")); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the spare is closed", 3*time.Second, func() bool { return len(f.closedWith()) == 1 })
	if c := f.closedWith(); c[0] != websocket.StatusPolicyViolation {
		t.Fatalf("closed with %v", c)
	}
	f.nextSpare() // a new one takes its place
}

func TestRelaySessionsTakeSparesAndTheNodeMakesNewOnes(t *testing.T) {
	n, logs, rel, srv := startRelayNode(t)
	dev := pairDevice(t, n, srv)
	waitUntil(t, "the node's spares are at the relay", 5*time.Second, func() bool { return rel.counts()["spares"] == relaySpares })
	rc, _ := dialRelay(t, rel, n, dev, "203.0.113.7")
	if res := rc.do(signed(n, dev, "cursor.status", `{}`)); !res.OK {
		t.Fatal(res.Error)
	}
	if !strings.Contains(logs.String(), `"msg":"relay session"`) || !strings.Contains(logs.String(), `"spare":true`) {
		t.Fatalf("the node did not serve the session on a spare:\n%s", logs.String())
	}
	waitUntil(t, "the spare taken is made up", 5*time.Second, func() bool { return rel.counts()["spares"] == relaySpares })
	// and with the spares used up a session still gets through, by a call back
	for i := range relaySpares + 1 {
		c, _ := dialRelay(t, rel, n, dev, fmt.Sprintf("203.0.113.%d", 20+i))
		if res := c.do(signed(n, dev, "cursor.status", `{}`)); !res.OK {
			t.Fatalf("session %d: %v", i, res.Error)
		}
	}
}
