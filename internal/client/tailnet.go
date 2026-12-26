package client

// A node's tailnet entry (listen.tailnet): GET /ws carries a session as
// text messages of JSON, POST /pair enrols a device with a one-time code.

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/coder/websocket"

	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/protocol"
)

const (
	maxPairAnswer   = 64 << 10
	pairRefusedHint = "the pairing code is wrong, already used or expired; run tether pair on the node's computer for a new one"
)

var errNodeURL = errors.New("the node URL must look like https://host:port or http://host:port")

// ParseNodeURL checks the address of a node's tailnet entry: http or https,
// a host and an optional port, nothing else (no path, query or user info).
func ParseNodeURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Opaque != "" || u.User != nil || u.Hostname() == "" ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.HasSuffix(u.Host, ":") {
		return nil, errNodeURL
	}
	if p := u.Port(); p != "" {
		if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
			return nil, errNodeURL
		}
	}
	return &url.URL{Scheme: u.Scheme, Host: u.Host}, nil
}

// Where plain http:// may go: the node's tailnet entry only listens on
// 100.64.0.0/10 (config checkTailnet); fd7a:115c:a1e0::/48 is Tailscale's
// IPv6 range.
var (
	tailnetV4 = netip.MustParsePrefix("100.64.0.0/10")
	tailnetV6 = netip.MustParsePrefix("fd7a:115c:a1e0::/48")
)

// localAddrs lists this computer's interface addresses (tests replace it).
var localAddrs = net.InterfaceAddrs

// holdsAddrIn reports whether one of this computer's interfaces has an
// address in p: for the tailnet ranges, whether Tailscale is up here.
func holdsAddrIn(p netip.Prefix) bool {
	addrs, err := localAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if ipn, ok := a.(*net.IPNet); ok {
			if ip, ok := netip.AddrFromSlice(ipn.IP); ok && p.Contains(ip.Unmap()) {
				return true
			}
		}
	}
	return false
}

// plainOK reports whether plain HTTP may go to address (ip:port as dialled):
// loopback (tests, an ssh -L tunnel), or a tailnet address while this
// computer is on the tailnet, where WireGuard carries it. With Tailscale
// down, 100.64.0.0/10 is routed to the provider's carrier-grade NAT, in the
// clear, so it is refused then.
func plainOK(address string) bool {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return false
	}
	ip := ap.Addr().Unmap()
	switch {
	case ip.IsLoopback():
		return true
	case tailnetV4.Contains(ip):
		return holdsAddrIn(tailnetV4)
	case tailnetV6.Contains(ip):
		return holdsAddrIn(tailnetV6)
	}
	return false
}

// offTailnetError is the dial error for http:// to any other address, or to
// a tailnet address while this computer is not on the tailnet.
type offTailnetError struct{ addr string }

func (e *offTailnetError) Error() string { return "plain HTTP to " + e.addr + ", off the tailnet" }

// tailnetDialer connects to the node at base. For http:// it refuses,
// before connecting, every address that plainOK does not admit, whatever
// name resolved to it: the pairing code, message text and history would
// travel in the clear. https:// is checked by the node's certificate
// instead.
func tailnetDialer(base *url.URL, timeout time.Duration) *net.Dialer {
	d := &net.Dialer{Timeout: timeout}
	if base.Scheme == "http" {
		d.Control = func(_, address string, _ syscall.RawConn) error {
			if !plainOK(address) {
				return &offTailnetError{addr: address}
			}
			return nil
		}
	}
	return d
}

// tailnetHTTP is the HTTP client for the node at base on another computer:
// direct connections only (a tailnet address is never reached through a
// proxy), certificates checked against opts.Roots or the system roots, no
// redirects (a node never sends one; following one could hand a pairing
// code to another host), and no connection kept once the exchange is over.
func tailnetHTTP(base *url.URL, opts Options) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy:               nil,
			DialContext:         tailnetDialer(base, opts.DialTimeout).DialContext,
			TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: opts.Roots},
			TLSHandshakeTimeout: 10 * time.Second,
			DisableKeepAlives:   true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// unreachable explains a connection to base that failed before the node
// answered.
func unreachable(base *url.URL, err error, timeout time.Duration) error {
	var off *offTailnetError
	var cert *tls.CertificateVerificationError
	var ue *url.Error
	switch {
	case errors.As(err, &off):
		return fmt.Errorf("%s would connect to %s, off the tailnet: plain http:// only goes to a tailnet address "+
			"(100.64.0.0/10, fd7a:115c:a1e0::/48) while Tailscale is up on this computer, or to loopback; "+
			"use https://<machine>.<tailnet>.ts.net:PORT", base, off.addr)
	case errors.As(err, &cert):
		return fmt.Errorf("%s: TLS certificate rejected: %v", base, cert.Err)
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("no answer from the node at %s within %s", base, timeout)
	case errors.As(err, &ue):
		err = ue.Err
	}
	return fmt.Errorf("cannot reach the node at %s: %v", base, err)
}

// notANode explains an HTTP answer that is not the tailnet entry's.
func notANode(base *url.URL, status int, body []byte) error {
	if status == http.StatusBadRequest && bytes.Contains(body, []byte("HTTPS server")) {
		return fmt.Errorf("%s serves HTTPS: use https:// with the node's certificate name", base)
	}
	return fmt.Errorf("%s answered HTTP %d: is it the tailnet entry of a tether node (listen.tailnet)?", base, status)
}

// --- sessions over /ws -----------------------------------------------------

// DialTailnet opens a session with the node whose tailnet entry is at base
// (as ParseNodeURL returns it): GET /ws, then the hellos and the pin check.
func DialTailnet(base *url.URL, opts Options) (*Session, error) {
	ctx, cancel := context.WithTimeout(context.Background(), opts.DialTimeout)
	defer cancel()
	ws, resp, err := websocket.Dial(ctx, base.JoinPath("ws").String(), &websocket.DialOptions{HTTPClient: tailnetHTTP(base, opts)})
	if err != nil {
		if resp != nil {
			return nil, refusedUpgrade(base, resp)
		}
		return nil, unreachable(base, err, opts.DialTimeout)
	}
	ws.SetReadLimit(MaxAnswer)
	return open(ctx, wsFrames{ws}, base, opts)
}

// refusedUpgrade explains an answer to GET /ws that is not an upgrade: the
// node's own error (503 when it holds too many connections), or a server
// that is not a node's tailnet entry.
func refusedUpgrade(base *url.URL, resp *http.Response) error {
	var raw []byte
	if resp.Body != nil {
		raw, _ = io.ReadAll(io.LimitReader(resp.Body, 1024))
	}
	var out struct {
		Error *protocol.Error `json:"error"`
	}
	if json.Unmarshal(raw, &out) == nil && out.Error != nil && out.Error.Code != "" {
		return nodeError(out.Error)
	}
	return notANode(base, resp.StatusCode, raw)
}

// wsFrames is the /ws WebSocket: one text message of JSON per frame.
type wsFrames struct{ ws *websocket.Conn }

func (w wsFrames) Read(ctx context.Context) ([]byte, error) {
	_, frame, err := w.ws.Read(ctx)
	return frame, err
}

func (w wsFrames) Write(ctx context.Context, frame []byte) error {
	return w.ws.Write(ctx, websocket.MessageText, frame)
}

func (w wsFrames) Close(code websocket.StatusCode, reason string) { _ = w.ws.Close(code, reason) }

func (w wsFrames) CloseNow() { _ = w.ws.CloseNow() }

// --- pairing ---------------------------------------------------------------

// Pair enrols opts.Identity with the node at base using a one-time code,
// under name ("" lets the node pick its default). The answer is the node's
// {device_id, grants, node_id}; node is its node_id. Recording that id is
// the caller's: pairing decides which node an address is.
func Pair(base *url.URL, code, name string, opts Options) (answer json.RawMessage, node string, err error) {
	id := opts.Identity
	body, err := json.Marshal(map[string]string{"code": code, "public_key": identity.EncodePublic(id.Public()), "name": name})
	if err != nil {
		return nil, "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), opts.DialTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base.JoinPath("pair").String(), bytes.NewReader(body))
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := tailnetHTTP(base, opts).Do(req)
	if err != nil {
		return nil, "", unreachable(base, err, opts.DialTimeout)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxPairAnswer))
	if err != nil {
		return nil, "", unreachable(base, err, opts.DialTimeout)
	}
	var out struct {
		DeviceID string          `json:"device_id"`
		NodeID   string          `json:"node_id"`
		Error    *protocol.Error `json:"error"`
	}
	if json.Unmarshal(raw, &out) != nil {
		return nil, "", notANode(base, resp.StatusCode, raw)
	}
	switch {
	case resp.StatusCode == http.StatusOK && out.DeviceID != id.ID():
		return nil, "", fmt.Errorf("the node enrolled device %q, but this device is %s", out.DeviceID, id.ID())
	case resp.StatusCode == http.StatusOK && !ValidNodeID(out.NodeID):
		return nil, "", fmt.Errorf("the node at %s enrolled this device without saying its node id: update tether on that computer", base)
	case resp.StatusCode == http.StatusOK:
		return bytes.TrimSpace(raw), out.NodeID, nil
	case out.Error == nil || out.Error.Code == "":
		return nil, "", notANode(base, resp.StatusCode, raw)
	}
	e := nodeError(out.Error)
	if resp.StatusCode == http.StatusForbidden && e.Message == "" {
		e.Message = pairRefusedHint
	}
	return nil, "", e
}
