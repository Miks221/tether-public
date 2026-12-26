package client

// Through a relay (design D1, D3, D6). The client dials the relay's client
// endpoint for a node id and runs the end-to-end handshake with the node's
// key pinned: from the pairing link first, from nodes.json after. Every
// frame then travels sealed, so the relay sees no request, answer or key.
// A pairing runs the handshake in pairing mode with the link's secret and
// ends with its N2; requests need a session-mode session after it.

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/e2e"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/protocol"
)

// RelayNode is a node reached through a relay: the relay's host and the
// node's id and key, as its pairing link gave them.
type RelayNode struct {
	Relay string // the relay's host, lower case
	ID    string
	Key   ed25519.PublicKey
	Name  string // the node's display name, from the link
}

// ParseRelayURL reads a relay's address as --relay and $TETHER_RELAY give
// it, https://host or the bare host, and returns the host in lower case. A
// relay serves on port 443 only, at its root.
func ParseRelayURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.Port() != "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return "", fmt.Errorf("%q is not a relay address: give https://<relay host>", raw)
	}
	return strings.ToLower(u.Hostname()), nil
}

// relayURL is the relay's address for messages.
func relayURL(host string) *url.URL { return &url.URL{Scheme: "https", Host: host} }

// dialRelay opens path on the relay at host as a WebSocket.
func dialRelay(ctx context.Context, host, path string, opts Options) (*websocket.Conn, error) {
	base := "wss://" + host
	if opts.RelayBase != nil {
		base = strings.TrimSuffix(opts.RelayBase(host), "/")
	}
	hc := &http.Client{
		Transport: &http.Transport{
			Proxy:               http.ProxyFromEnvironment,
			TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: opts.Roots},
			TLSHandshakeTimeout: 10 * time.Second,
			DisableKeepAlives:   true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	ws, resp, err := websocket.Dial(ctx, base+path, &websocket.DialOptions{HTTPClient: hc, CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		if resp != nil {
			return nil, fmt.Errorf("the relay at %s answered HTTP %d: is it a tether relay?", relayURL(host), resp.StatusCode)
		}
		return nil, unreachableRelay(host, err, opts.DialTimeout)
	}
	ws.SetReadLimit(e2e.MaxNodeMessage)
	return ws, nil
}

func unreachableRelay(host string, err error, timeout time.Duration) error {
	var cert *tls.CertificateVerificationError
	var ue *url.Error
	switch {
	case errors.As(err, &cert):
		return fmt.Errorf("%s: TLS certificate rejected: %v", relayURL(host), cert.Err)
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("no answer from the relay at %s within %s", relayURL(host), timeout)
	case errors.As(err, &ue):
		err = ue.Err
	}
	return fmt.Errorf("cannot reach the relay at %s: %v", relayURL(host), err)
}

// relayFailure explains a handshake through the relay that failed: how the
// relay closed it, or what the node said.
func relayFailure(node RelayNode, pairing bool, err error) error {
	var closed websocket.CloseError
	if errors.As(err, &closed) {
		switch closed.Code {
		case 4404:
			return fmt.Errorf("the node %s is not connected to the relay at %s: is its computer on, with [relay] in node.toml?", node.ID, relayURL(node.Relay))
		case 4401:
			if pairing {
				return errors.New("the relay takes no pairing for this node now: the link was used or has expired; run tether pair on the node's computer for a new one")
			}
		case 4429:
			return fmt.Errorf("too many attempts or connections: try again in a few minutes (%s)", Printable(closed.Reason))
		case 4409:
			return errors.New("the relay or the node speaks another version of the end-to-end handshake: update the older tether")
		}
	}
	switch {
	case errors.Is(err, e2e.ErrNodeKey):
		return fmt.Errorf("the node answering as %s through %s does not hold the key this computer pinned for it, so nothing was sent", node.ID, relayURL(node.Relay))
	case errors.Is(err, e2e.ErrRefused) && pairing:
		return errors.New("the node refused the pairing: the link was used, has expired, or this source made too many attempts; run tether pair on the node's computer for a new one")
	case errors.Is(err, e2e.ErrRefused):
		return errors.New(unauthorizedHint)
	case errors.Is(err, e2e.ErrTimeout), errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("no answer from the node %s through %s in time", node.ID, relayURL(node.Relay))
	}
	return fmt.Errorf("lost the connection to the node %s through %s", node.ID, relayURL(node.Relay))
}

// DialRelay opens a session with node through its relay: the end-to-end
// handshake with the node's pinned key and this device's, then the hellos,
// whose node id must be the pinned one.
func DialRelay(node RelayNode, opts Options) (*Session, error) {
	ctx, cancel := context.WithTimeout(context.Background(), opts.DialTimeout)
	defer cancel()
	ws, err := dialRelay(ctx, node.Relay, "/relay/v1/c/"+node.ID, opts)
	if err != nil {
		return nil, err
	}
	s, err := e2e.Dial(ctx, e2eConn{ws}, e2e.Client{Mode: e2e.ModeSession, NodeID: node.ID, NodeKey: node.Key, Device: opts.Identity})
	if err != nil {
		_ = ws.CloseNow()
		return nil, relayFailure(node, false, err)
	}
	opts.Pins = pinnedID(node.ID)
	return open(ctx, e2eFrames{s: s, ws: ws}, relayURL(node.Relay).JoinPath("relay", "v1", "c", node.ID), opts)
}

// pinnedID admits only the node the handshake already authenticated.
type pinnedID string

func (p pinnedID) Pin(base *url.URL, id string) error {
	if id != string(p) {
		return fmt.Errorf("the node at %s names itself %s in its hello, not %s: nothing was sent", base, id, string(p))
	}
	return nil
}

// PairRelay pairs opts.Identity under name with the node a pairing link
// names, through the link's relay; the key is kept in a file, so it is
// reported as exportable. It returns the node to record.
func PairRelay(link, name string, opts Options) (RelayNode, error) {
	host, l, err := identity.ParsePairLink(link)
	if err != nil {
		return RelayNode{}, errors.New("not a tether pairing link: copy the whole link tether pair shows on the node's computer")
	}
	node := RelayNode{Relay: host, ID: l.Node, Key: l.Key, Name: l.Name}
	if !time.Now().Before(l.Expiry) {
		return node, fmt.Errorf("the pairing link expired at %s: run tether pair on the node's computer for a new one", l.Expiry.Format("15:04:05"))
	}
	ctx, cancel := context.WithTimeout(context.Background(), opts.DialTimeout)
	defer cancel()
	ws, err := dialRelay(ctx, host, "/relay/v1/c/"+l.Node+"?mode=pair", opts)
	if err != nil {
		return node, err
	}
	defer ws.CloseNow()
	id := opts.Identity
	s, err := e2e.Dial(ctx, e2eConn{ws}, e2e.Client{Mode: e2e.ModePairing, NodeID: l.Node, NodeKey: l.Key, Pairing: func(h2 []byte) (*e2e.Pairing, error) {
		return &e2e.Pairing{
			Pub: identity.EncodePublic(id.Public()), Name: name, KeyStorage: capability.KeyExportable,
			Proof: identity.PairProof(l.Secret, h2, id.Public()),
			Sig:   base64.StdEncoding.EncodeToString(id.Sign(append([]byte(protocol.PrefixE2EClient), h2...))),
		}, nil
	}})
	if err != nil {
		return node, relayFailure(node, true, err)
	}
	s.Close(e2e.CloseNormal, "")
	return node, nil
}

// e2eConn is a relay WebSocket as the end-to-end layer's connection.
type e2eConn struct{ ws *websocket.Conn }

func (c e2eConn) Read(ctx context.Context) (bool, []byte, error) {
	typ, msg, err := c.ws.Read(ctx)
	return typ == websocket.MessageBinary, msg, err
}

func (c e2eConn) Write(ctx context.Context, msg []byte) error {
	return c.ws.Write(ctx, websocket.MessageBinary, msg)
}

func (c e2eConn) Close(code int, reason string) error {
	return c.ws.Close(websocket.StatusCode(code), reason)
}

// e2eFrames is a session's frames, sealed end to end.
type e2eFrames struct {
	s  *e2e.Session
	ws *websocket.Conn
}

func (f e2eFrames) Read(ctx context.Context) ([]byte, error) { return f.s.Read(ctx) }

func (f e2eFrames) Write(ctx context.Context, frame []byte) error { return f.s.Write(ctx, frame) }

func (f e2eFrames) Close(code websocket.StatusCode, reason string) { f.s.Close(int(code), reason) }

func (f e2eFrames) CloseNow() { _ = f.ws.CloseNow() }
