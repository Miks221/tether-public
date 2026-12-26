package node

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Miks221/tether-public/internal/identity"
)

func wsURL(srv *httptest.Server) string { return "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws" }

func TestThreeRefusedRequestsCloseTheConnection(t *testing.T) {
	n, logs, srv := startRemote(t)
	id := pairDevice(t, n, srv)
	stranger, _ := identity.Generate()
	cl := dialRemote(t, srv)
	refused(t, cl.do(signed(n, stranger, "cursor.status", `{}`)))
	refused(t, cl.do(signed(n, stranger, "cursor.status", `{}`)))
	if res := cl.do(signed(n, id, "cursor.status", `{}`)); !res.OK {
		t.Fatalf("two refusals leave the connection usable: %+v", res)
	}
	refused(t, cl.do(signed(n, stranger, "cursor.status", `{}`)))
	if _, closed := drainUntilClosed(cl, 3*time.Second); !closed {
		t.Fatal("the third refused request must close the connection")
	}
	if got := strings.Count(logs.String(), "remote request refused"); got != 3 {
		t.Fatalf("refusals logged %d times", got)
	}
	if !strings.Contains(logs.String(), `"reason":"refused-requests"`) {
		t.Fatalf("log: %s", logs.String())
	}
	if res := dialRemote(t, srv).do(signed(n, id, "cursor.status", `{}`)); !res.OK {
		t.Fatal("a new connection works")
	}
}

func TestConnectionWithoutAVerifiedRequestIsClosed(t *testing.T) {
	n, logs := startBridgeNodeLogs(t)
	n.remoteIdle = 300 * time.Millisecond
	srv := httptest.NewServer(n.rem)
	t.Cleanup(srv.Close)
	idle := dialRemote(t, srv)
	start := time.Now()
	if _, closed := drainUntilClosed(idle, 3*time.Second); !closed {
		t.Fatal("a connection that never sent a verified request stays open")
	}
	if time.Since(start) < 200*time.Millisecond {
		t.Fatalf("closed after %v, before the limit", time.Since(start))
	}
	if !strings.Contains(logs.String(), `"reason":"no-verified-request"`) {
		t.Fatalf("log: %s", logs.String())
	}
	// refused requests do not count as verified
	stranger, _ := identity.Generate()
	refusedOnly := dialRemote(t, srv)
	refused(t, refusedOnly.do(signed(n, stranger, "cursor.status", `{}`)))
	if _, closed := drainUntilClosed(refusedOnly, 3*time.Second); !closed {
		t.Fatal("refused requests kept the connection open")
	}
	// a verified request keeps it open past the limit
	id := pairDevice(t, n, srv)
	cl := dialRemote(t, srv)
	if res := cl.do(signed(n, id, "cursor.status", `{}`)); !res.OK {
		t.Fatal(res)
	}
	time.Sleep(3 * n.remoteIdle)
	if res := cl.do(signed(n, id, "cursor.status", `{}`)); !res.OK {
		t.Fatalf("verified connection: %+v", res)
	}
}

func dialRefused(t *testing.T, srv *httptest.Server) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, resp, err := websocket.Dial(ctx, wsURL(srv), nil)
	if err == nil {
		c.CloseNow()
		return false
	}
	return resp != nil && resp.StatusCode == http.StatusServiceUnavailable
}

// Connections that never sign hold at most remotePerSource slots per
// address; a connection whose request verified stops counting against them.
func TestUnverifiedConnectionsAreCappedPerSource(t *testing.T) {
	n, logs, srv := startRemote(t)
	id := pairDevice(t, n, srv)
	idle := make([]*client, 0, remotePerSource)
	for i := 0; i < remotePerSource; i++ {
		idle = append(idle, dialRemote(t, srv)) // hello only
	}
	if !dialRefused(t, srv) {
		t.Fatalf("connection %d from one address without a verified request was admitted", remotePerSource+1)
	}
	if !strings.Contains(logs.String(), `"reason":"too-many-from-source"`) {
		t.Fatalf("log: %s", logs.String())
	}
	// a slot frees: the paired device takes it and verifies
	idle[0].c.Close(websocket.StatusNormalClosure, "")
	var paired *client
	waitFor(t, 3*time.Second, func() bool {
		c, err := dialRemoteMaybe(t, srv)
		paired = c
		return err == nil
	})
	if res := paired.do(signed(n, id, "cursor.status", `{}`)); !res.OK {
		t.Fatalf("paired device: %+v", res)
	}
	// verified, it no longer occupies an unverified slot of the address
	waitFor(t, 3*time.Second, func() bool {
		_, err := dialRemoteMaybe(t, srv)
		return err == nil
	})
	if !dialRefused(t, srv) {
		t.Fatal("the address must be full again with unverified connections")
	}
	if res := paired.do(signed(n, id, "cursor.status", `{}`)); !res.OK {
		t.Fatalf("the paired device keeps working: %+v", res)
	}
}

func TestConnLimits(t *testing.T) {
	var l connLimits
	for i := 0; i < remotePerSource; i++ {
		if ok, _ := l.admit("100.64.0.66"); !ok {
			t.Fatalf("slot %d refused", i+1)
		}
	}
	if ok, why := l.admit("100.64.0.66"); ok || why != "too-many-from-source" {
		t.Fatalf("over the per-source limit: %v %s", ok, why)
	}
	if ok, _ := l.admit("100.64.0.7"); !ok {
		t.Fatal("another address must be admitted")
	}
	l.verified("100.64.0.7")
	if ok, _ := l.admit("100.64.0.7"); !ok {
		t.Fatal("a verified connection must free its address's unverified slot")
	}
	// the unverified total across addresses
	for i := 0; l.unverified < remoteMaxUnverified; i++ {
		if ok, _ := l.admit(fmt.Sprintf("100.65.0.%d", i)); !ok {
			t.Fatalf("filling unverified total: refused at %d", l.unverified)
		}
	}
	if ok, why := l.admit("100.66.0.1"); ok || why != "too-many-unverified" {
		t.Fatalf("over the unverified total: %v %s", ok, why)
	}
	// verified connections still have room up to the overall cap
	total := l.total
	l.release("100.64.0.7", true) // the verified one closes
	l.release("100.64.0.7", false)
	if l.total != total-2 || l.perSource["100.64.0.7"] != 0 {
		t.Fatalf("release: total %d (was %d), per source %v", l.total, total, l.perSource["100.64.0.7"])
	}
	if _, present := l.perSource["100.64.0.7"]; present {
		t.Fatal("an address without slots must leave the map")
	}

	// the overall cap counts verified connections too
	var all connLimits
	for i := 0; i < remoteMaxConns; i++ {
		src := fmt.Sprintf("100.70.%d.%d", i/250, i%250)
		if ok, _ := all.admit(src); !ok {
			t.Fatalf("connection %d refused", i+1)
		}
		all.verified(src)
	}
	if ok, why := all.admit("100.71.0.1"); ok || why != "too-many-connections" {
		t.Fatalf("over the overall cap: %v %s", ok, why)
	}
	if all.unverified != 0 || len(all.perSource) != 0 {
		t.Fatalf("verified connections left unverified counts: %d %v", all.unverified, all.perSource)
	}
}

func TestRefusalLogsAreRateLimited(t *testing.T) {
	var l connLimits
	t0 := time.Unix(1_800_000_000, 0)
	if !l.shouldLog(t0) {
		t.Fatal("the first refusal is logged")
	}
	if l.shouldLog(t0.Add(refusalLogEvery - time.Millisecond)) {
		t.Fatal("refusals within the interval are not logged")
	}
	if !l.shouldLog(t0.Add(refusalLogEvery)) {
		t.Fatal("the next interval logs again")
	}
}
