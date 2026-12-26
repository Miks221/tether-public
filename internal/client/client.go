// Package client reaches the node of another computer. It dials the node's
// entry, exchanges hellos (version negotiation, the node's id), checks the
// node's id against the one pinned for that address before anything else
// is sent, and runs requests signed for that node with this device's
// identity. The CLI's remote mode is built on it. A node's tailnet entry is
// dialled with DialTailnet; through a relay, DialRelay opens the same
// Session over an end-to-end channel (relay.go).
//
// Errors are worded for a person at a terminal, and text from the node in
// them is defused first (Printable). Nothing is logged: message text,
// pairing codes and keys only travel to the node, and plain http:// only to
// a tailnet or loopback address.
package client

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/coder/websocket"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/protocol"
)

// MaxAnswer bounds one answer from a node.
const MaxAnswer = 16 << 20

const unauthorizedHint = "the node refused this device: it is not paired or was revoked, the action is not granted to it, " +
	"or this computer's clock is more than 2 minutes off; to pair it, run tether pair on the node's computer, " +
	"then tether pair --node URL --code CODE here"

// Options are what a dial needs besides the node's address.
type Options struct {
	Identity *identity.Identity // this device; it signs every request
	Pins     Pins               // which node is at which address; a dial cannot do without
	Software string             // named in the hello
	Versions []int              // protocol versions the hello lists; nil: protocol.Version
	// DialTimeout covers connecting, TLS, the WebSocket upgrade and the
	// hellos, or a whole pairing.
	DialTimeout time.Duration
	CallTimeout time.Duration  // one request's answer
	Roots       *x509.CertPool // certificates an https:// node may present; nil: the system roots
	// RelayBase is where a dial through the relay at host goes instead of
	// wss://host (tests only).
	RelayBase func(host string) string
}

// Pins records which node is at each address. A dial checks the id a node
// names itself with against it before any request goes out.
type Pins interface {
	// Pin accepts id as the node at base, recording it when base has none
	// yet; an error means nothing may be sent to that node.
	Pin(base *url.URL, id string) error
}

// nodeIDPattern is the form of a node id: the node's device id.
var nodeIDPattern = regexp.MustCompile(`^dev_[A-Z2-7]{24}$`)

// ValidNodeID reports whether id has the form of a node id.
func ValidNodeID(id string) bool { return nodeIDPattern.MatchString(id) }

// frames carries a session's frames, one protocol JSON object each. When
// the context of a Read or Write ends, the connection closes.
type frames interface {
	Read(ctx context.Context) ([]byte, error)
	Write(ctx context.Context, frame []byte) error
	Close(code websocket.StatusCode, reason string)
	CloseNow()
}

// Session is a connection to one node whose id matched its pin: requests on
// it are signed for that node.
type Session struct {
	f           frames
	base        *url.URL // where the node was dialled, for errors
	id          *identity.Identity
	node        string // the id the node named itself with
	dialTimeout time.Duration
	callTimeout time.Duration
}

// open exchanges hellos on f and checks the node's id against its pin. On
// failure f is closed, and nothing but this device's hello was sent.
func open(ctx context.Context, f frames, base *url.URL, opts Options) (*Session, error) {
	s := &Session{f: f, base: base, id: opts.Identity, dialTimeout: opts.DialTimeout, callTimeout: opts.CallTimeout}
	if err := s.hello(ctx, opts.Software, opts.Versions); err != nil {
		f.CloseNow()
		return nil, err
	}
	if err := opts.Pins.Pin(base, s.node); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// hello sends this device's hello and checks the node's: both list the
// protocol versions they speak and need one in common, and the node names
// itself (requests are signed for that id).
func (s *Session) hello(ctx context.Context, software string, versions []int) error {
	ours := protocol.NewHello(s.id.ID(), software)
	if versions != nil {
		ours.Versions = versions
	}
	if err := s.write(ctx, ours); err != nil {
		return s.lost(err, s.dialTimeout)
	}
	var theirs protocol.Hello
	if err := s.read(ctx, &theirs); err != nil {
		return s.lost(err, s.dialTimeout)
	}
	if theirs.Kind != protocol.KindHello {
		return fmt.Errorf("%s did not answer with a hello: is it a tether node?", s.base)
	}
	if _, err := protocol.Negotiate(ours.Versions, theirs.Versions); err != nil {
		return fmt.Errorf("the node at %s speaks protocol versions %v, this tether %v: update the older one", s.base, theirs.Versions, ours.Versions)
	}
	if !ValidNodeID(theirs.Node) {
		return fmt.Errorf("%s did not name itself in its hello: is it a tether node?", s.base)
	}
	s.node = theirs.Node
	return nil
}

// Call sends one signed request and returns the result of its response.
// Other frames are skipped (the session never subscribes, so none are
// expected).
func (s *Session) Call(action string, args any) (json.RawMessage, error) {
	if args == nil {
		args = map[string]any{}
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	req := protocol.Request{ID: "cli-" + rand.Text(), Action: action, Args: raw}
	capability.Sign(&req, s.id, s.node, time.Now(), rand.Text())
	ctx, cancel := context.WithTimeout(context.Background(), s.callTimeout)
	defer cancel()
	if err := s.write(ctx, req); err != nil {
		return nil, s.lost(err, s.callTimeout)
	}
	for {
		data, err := s.f.Read(ctx)
		if err != nil {
			return nil, s.lost(err, s.callTimeout)
		}
		frame, err := protocol.Decode(data)
		if errors.Is(err, protocol.ErrUnknownKind) {
			continue
		}
		if err != nil {
			return nil, errors.New("unreadable answer from node")
		}
		res, ok := frame.(protocol.Response)
		if !ok || res.ID != req.ID {
			continue
		}
		if !res.OK {
			return nil, remoteError(res.Error)
		}
		return res.Result, nil
	}
}

// Close ends the session.
func (s *Session) Close() { s.f.Close(websocket.StatusNormalClosure, "") }

// read reads one frame into v. A frame that does not decode into v closes
// the connection with StatusInvalidFramePayloadData, as wsjson.Read does.
func (s *Session) read(ctx context.Context, v any) error {
	frame, err := s.f.Read(ctx)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(frame, v); err != nil {
		s.f.Close(websocket.StatusInvalidFramePayloadData, "failed to unmarshal JSON")
		return err
	}
	return nil
}

// write sends v as one frame: a line of JSON, as wsjson.Write does.
func (s *Session) write(ctx context.Context, v any) error {
	frame, err := protocol.Encode(v)
	if err != nil {
		return err
	}
	return s.f.Write(ctx, frame)
}

// lost explains a connection that ended, or ran out of time, mid-exchange.
func (s *Session) lost(err error, limit time.Duration) error {
	var closed websocket.CloseError
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("the node at %s did not answer within %s", s.base, limit)
	case errors.As(err, &closed) && closed.Reason != "":
		return fmt.Errorf("the node at %s closed the connection: %s", s.base, Printable(closed.Reason))
	}
	return fmt.Errorf("lost the connection to the node at %s", s.base)
}

// nodeError is an error the node sent, safe to print: its text cannot drive
// the terminal.
func nodeError(e *protocol.Error) *protocol.Error {
	if e == nil || e.Code == "" {
		return &protocol.Error{Code: protocol.CodeInternal}
	}
	return &protocol.Error{Code: Printable(e.Code), Message: Printable(e.Message)}
}

// remoteError is the node's error for a request; a bare unauthorized (the
// node never says which check failed) gets the ways out.
func remoteError(e *protocol.Error) error {
	out := nodeError(e)
	if out.Code == protocol.CodeUnauthorized && out.Message == "" {
		out.Message = unauthorizedHint
	}
	return out
}

// Printable keeps line breaks and tabs and turns every other control
// character into U+FFFD, so text from a node cannot drive the terminal.
func Printable(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || !unicode.IsControl(r) {
			return r
		}
		return utf8.RuneError
	}, strings.ReplaceAll(s, "\r\n", "\n"))
}
