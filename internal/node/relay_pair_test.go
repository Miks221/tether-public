package node

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/e2e"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/protocol"
)

// issueRelayLink issues a pairing link on n with pair.issue and returns it.
func issueRelayLink(t *testing.T, n *Node) string {
	t.Helper()
	// A fixture: skip the owner-approval gate so later pairings on a node
	// that already has a qualified phone still get a link.
	res, err := n.Do(context.WithValue(context.Background(), replayCtxKey, true), Caller{}, actionPairIssue, json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	link, _ := res.(map[string]any)["link"].(string)
	if link == "" {
		t.Fatalf("pair.issue gave no link: %v", res)
	}
	return link
}

// awaitPairingWindow waits until rel holds n's pairing window. The node
// tells the relay of it just after pair.issue answers: a pairing dialled in
// between is closed with 4401, as outside the window.
func awaitPairingWindow(t *testing.T, rel *testRelay, n *Node) {
	t.Helper()
	waitUntil(t, "the relay has the pairing window", 5*time.Second, func() bool { return pairableHas(t, rel, n.rem.self) })
}

// relayPairing is one pairing attempt through the relay.
type relayPairing struct {
	secret  []byte // the secret the proof is made with; nil: the link's
	name    string
	storage string
	// after, when set, gets the session once the handshake succeeded
	after func(*e2e.Session)
}

// pairOverRelay pairs a new device with the node a link names, through
// rel from address src, and returns the device.
func pairOverRelay(t *testing.T, rel *testRelay, link, src string, p relayPairing) (*identity.Identity, error) {
	t.Helper()
	host, l, err := identity.ParsePairLink(link)
	if err != nil {
		t.Fatal(err)
	}
	if host != relayTestHost {
		t.Fatalf("the link is on %s", host)
	}
	dev, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	if p.secret == nil {
		p.secret = l.Secret
	}
	if p.storage == "" {
		p.storage = capability.KeyNonExportable
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws://"+rel.addr+"/relay/v1/c/"+l.Node+"?mode=pair",
		&websocket.DialOptions{HTTPHeader: http.Header{"CF-Connecting-IP": {src}}})
	if err != nil {
		return dev, err
	}
	defer ws.CloseNow()
	ws.SetReadLimit(e2e.MaxNodeMessage)
	s, err := e2e.Dial(ctx, relayConn{ws}, e2e.Client{Mode: e2e.ModePairing, NodeID: l.Node, NodeKey: l.Key, Pairing: func(h2 []byte) (*e2e.Pairing, error) {
		return &e2e.Pairing{
			Pub: identity.EncodePublic(dev.Public()), Name: p.name, KeyStorage: p.storage,
			Proof: identity.PairProof(p.secret, h2, dev.Public()),
			Sig:   base64.StdEncoding.EncodeToString(dev.Sign(append([]byte(protocol.PrefixE2EClient), h2...))),
		}, nil
	}})
	if err != nil {
		return dev, err
	}
	if p.after != nil {
		p.after(s)
	}
	s.Close(e2e.CloseNormal, "")
	return dev, nil
}

// The relay never takes the 8-digit code: a proof made with it pairs
// nothing, and the link it was issued with still works.
func TestEightDigitCodeIsRefusedOverRelay(t *testing.T) {
	n, _, rel, _ := startRelayNode(t)
	res, err := call(t, n, "pair.issue", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	m := res.(map[string]any)
	code, link := m["code"].(string), m["link"].(string)
	if !pairCode.MatchString(code) || link == "" {
		t.Fatalf("pair.issue: %v", m)
	}
	awaitPairingWindow(t, rel, n)
	dev, err := pairOverRelay(t, rel, link, "198.51.100.10", relayPairing{secret: []byte(code), name: "phone"})
	if !errors.Is(err, e2e.ErrRefused) {
		t.Fatalf("a proof made with the code: %v", err)
	}
	if n.rem.roster.Get(dev.ID()) != nil {
		t.Fatal("the code paired a device through the relay")
	}
	dev, err = pairOverRelay(t, rel, link, "198.51.100.10", relayPairing{name: "phone"})
	if err != nil || n.rem.roster.Get(dev.ID()) == nil {
		t.Fatalf("the link after a refused code: %v", err)
	}
}

// A link pairs one device, records how it keeps its key, and pair.wait
// reports it; the same link pairs nothing more, and the device then opens
// sessions.
func TestPairingLinkWorksOnceOverRelay(t *testing.T) {
	n, logs, rel, _ := startRelayNode(t)
	res, err := call(t, n, "pair.issue", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	m := res.(map[string]any)
	link, _ := m["link"].(string)
	host, l, err := identity.ParsePairLink(link)
	if err != nil || host != relayTestHost || l.Node != n.rem.self || !l.Key.Equal(n.rem.id.Public()) || l.Name != "desk" {
		t.Fatalf("link %q: %+v %v", link, l, err)
	}
	if m["fingerprint"] != identity.Fingerprint(n.rem.id.Public()) || m["link_expires_at"] != l.Expiry.UnixMilli() {
		t.Fatalf("pair.issue: %v", m)
	}
	issued, _ := m["issued_at"].(int64)
	if issued <= 0 {
		t.Fatalf("issued_at: %v", m["issued_at"])
	}

	waited := make(chan any, 1)
	go func() {
		res, err := call(t, n, "pair.wait", `{"after":`+strconv.FormatInt(issued, 10)+`,"timeout_ms":5000}`)
		if err != nil {
			waited <- err
			return
		}
		waited <- res
	}()
	awaitPairingWindow(t, rel, n)
	dev, err := pairOverRelay(t, rel, link, "198.51.100.11", relayPairing{name: "  my phone  ", storage: capability.KeyNonExportable})
	if err != nil {
		t.Fatalf("pairing: %v", err)
	}
	d := n.rem.roster.Get(dev.ID())
	if d == nil || d.Name != "my phone" || d.KeyStorage != capability.KeyNonExportable || !d.Inherit || len(d.Grants) != 0 || !d.Has(capability.FSFind) || d.Has(capability.PasskeyRegister) {
		t.Fatalf("roster entry: %+v", d)
	}
	select {
	case got := <-waited:
		w, ok := got.(map[string]any)
		if !ok || w["device"] != dev.ID() || w["name"] != "my phone" || w["key_storage"] != capability.KeyNonExportable || w["entry"] != entryRelay {
			t.Fatalf("pair.wait: %v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("pair.wait did not return")
	}
	list, err := call(t, n, "devices.list", `{}`)
	if err != nil || len(list.([]deviceInfo)) != 1 || list.([]deviceInfo)[0].KeyStorage != capability.KeyNonExportable {
		t.Fatalf("devices.list: %v %v", list, err)
	}

	again, err := pairOverRelay(t, rel, link, "198.51.100.11", relayPairing{name: "second"})
	if err == nil || n.rem.roster.Get(again.ID()) != nil {
		t.Fatalf("the link paired a second device: %v", err)
	}
	dialRelay(t, rel, n, dev, "198.51.100.11")
	if s := logs.String(); strings.Contains(s, link) || strings.Contains(s, base64.RawURLEncoding.EncodeToString(l.Secret)) {
		t.Fatalf("the log holds the link:\n%s", s)
	}
}

// A pairing the node refuses for its own fields (a name, how the key is
// kept) leaves the link's secret unused; the one that pairs ends with N2,
// the node then closes the session, and the relay's pairing window closes
// with the secret used.
func TestPairingLinkSurvivesMalformedPairingsAndClosesTheWindow(t *testing.T) {
	n, _, rel, _ := startRelayNode(t)
	link := issueRelayLink(t, n)
	awaitPairingWindow(t, rel, n)
	for i, p := range []relayPairing{{name: "a\x00b"}, {name: "phone", storage: "in-a-drawer"}} {
		dev, err := pairOverRelay(t, rel, link, "198.51.100.20", p)
		if !errors.Is(err, e2e.ErrRefused) || n.rem.roster.Get(dev.ID()) != nil {
			t.Fatalf("malformed pairing %d: %v", i, err)
		}
	}
	if n.rem.links.Until().IsZero() {
		t.Fatal("a malformed pairing used the link's secret")
	}
	closed := make(chan error, 1)
	dev, err := pairOverRelay(t, rel, link, "198.51.100.20", relayPairing{name: "phone", after: func(s *e2e.Session) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := s.Read(ctx)
		closed <- err
	}})
	if err != nil || n.rem.roster.Get(dev.ID()) == nil {
		t.Fatalf("the link after malformed pairings: %v", err)
	}
	if err := <-closed; err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the pairing session after N2: %v", err)
	}
	waitUntil(t, "the pairing window closes", 5*time.Second, func() bool {
		n.relay.mu.Lock()
		defer n.relay.mu.Unlock()
		return n.relay.pairingUntil == 0
	})
	// the relay hears of it just after the node: each try from a new source,
	// so the node's limit never answers instead
	for i := 0; ; i++ {
		_, err = pairOverRelay(t, rel, link, "198.51.100."+strconv.Itoa(30+i), relayPairing{name: "late"})
		if websocket.CloseStatus(err) == 4401 {
			break
		}
		if !errors.Is(err, e2e.ErrRefused) || i == 50 {
			t.Fatalf("a pairing after the window closed: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// pair.wait also reports a device that paired with the code over the
// tailnet, so tether pair stops waiting for it.
func TestPairWaitReportsATailnetPairing(t *testing.T) {
	n, _, srv := startRemote(t)
	res, err := call(t, n, "pair.issue", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	m := res.(map[string]any)
	issued, _ := m["issued_at"].(int64)
	dev, _ := identity.Generate()
	if status, out := postPair(t, srv.URL, m["code"].(string), identity.EncodePublic(dev.Public())); status != http.StatusOK {
		t.Fatalf("pairing with the code: %d %v", status, out)
	}
	got, err := call(t, n, "pair.wait", `{"after":`+strconv.FormatInt(issued, 10)+`,"timeout_ms":5000}`)
	w, ok := got.(map[string]any)
	if err != nil || !ok || w["device"] != dev.ID() || w["entry"] != entryTailnet || w["key_storage"] != capability.KeyExportable {
		t.Fatalf("pair.wait after a tailnet pairing: %v %v", got, err)
	}
}

// Five pairing attempts a minute from one source, then it is locked out,
// even with a valid link; another source still pairs.
func TestRelayPairingAttemptsAreLimitedPerSource(t *testing.T) {
	n, logs, rel, _ := startRelayNode(t)
	link := issueRelayLink(t, n)
	awaitPairingWindow(t, rel, n)
	for i := range pairPerMinute {
		if _, err := pairOverRelay(t, rel, link, "198.51.100.12", relayPairing{secret: make([]byte, 16), name: "x"}); err == nil {
			t.Fatalf("attempt %d paired although its proof was wrong", i+1)
		}
	}
	dev, err := pairOverRelay(t, rel, link, "198.51.100.12", relayPairing{name: "x"})
	if err == nil || n.rem.roster.Get(dev.ID()) != nil {
		t.Fatalf("a locked source paired: %v", err)
	}
	waitUntil(t, "the lock is logged", 5*time.Second, func() bool { return strings.Contains(logs.String(), "pairing locked") })
	dev, err = pairOverRelay(t, rel, link, "198.51.100.13", relayPairing{name: "y"})
	if err != nil || n.rem.roster.Get(dev.ID()) == nil {
		t.Fatalf("another source: %v", err)
	}
}

// A node whose relay is down still issues a code, and says why it gives no
// link; a node without a relay gives neither a link nor that error.
func TestPairIssueWithoutAConnectedRelay(t *testing.T) {
	n, _ := startRelayClientNode(t, 0, "ws://127.0.0.1:1", "")
	res, err := call(t, n, "pair.issue", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	m := res.(map[string]any)
	if !pairCode.MatchString(m["code"].(string)) || m["link"] != nil || !strings.Contains(m["link_error"].(string), "not connected") {
		t.Fatalf("pair.issue with the relay down: %v", m)
	}
	plain, _, _ := startRemote(t)
	res, err = call(t, plain, "pair.issue", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	if m := res.(map[string]any); m["link"] != nil || m["link_error"] != nil || !pairCode.MatchString(m["code"].(string)) {
		t.Fatalf("pair.issue without a relay: %v", m)
	}
}

// pair.wait is local-only, gives up after its timeout, and refuses
// arguments out of range.
func TestPairWaitTimesOutAndIsLocalOnly(t *testing.T) {
	n, _, _ := startRemote(t)
	if r, ok := n.routes[actionPairWait]; !ok || !r.localOnly {
		t.Fatal("pair.wait is not a local-only action")
	}
	start := time.Now()
	_, err := call(t, n, "pair.wait", `{"timeout_ms":50}`)
	var perr *protocol.Error
	if !errors.As(err, &perr) || perr.Code != protocol.CodeUnavailable || time.Since(start) > 3*time.Second {
		t.Fatalf("pair.wait without a pairing: %v", err)
	}
	for _, args := range []string{`{"timeout_ms":-1}`, `{"timeout_ms":300001}`, `{"after":-1}`} {
		if _, err := call(t, n, "pair.wait", args); !errors.As(err, &perr) || perr.Code != protocol.CodeBadRequest {
			t.Fatalf("pair.wait %s: %v", args, err)
		}
	}
}

// The tailnet entry takes no weak key either, and does not burn the code
// on one.
func TestTailnetPairingRefusesAWeakKey(t *testing.T) {
	n, _, srv := startRemote(t)
	code := issueCode(t, n)
	weak := make([]byte, 32)
	weak[0] = 1
	if status, _ := postPair(t, srv.URL, code, base64.StdEncoding.EncodeToString(weak)); status != http.StatusBadRequest {
		t.Fatalf("a weak key: HTTP %d", status)
	}
	dev, _ := identity.Generate()
	if status, out := postPair(t, srv.URL, code, identity.EncodePublic(dev.Public())); status != http.StatusOK {
		t.Fatalf("the code after a weak key: %d %v", status, out)
	}
}
