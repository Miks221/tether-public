// Package protocol defines the wire frames shared by node, relay and clients.
//
// Every frame is one JSON object with a "kind" discriminator: hello, req, res, event.
// The package has no network dependency so relay and clients reuse it verbatim.
package protocol

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
)

// Version is the protocol version this build speaks. Hello frames carry every
// version a peer accepts so both sides can pick the highest common one.
//
// v2 requests name the node they are for and the signature covers it. v1
// ones did not, so a request for one node could be replayed to another node
// the device is paired with; v1 is refused for good (Retired).
const Version = 2

// A node closes the connection of a client that only speaks a retired
// version with CloseVersion and RetiredReason, before anything else, so an
// old page or CLI can show why.
const (
	CloseVersion  = 4409
	RetiredReason = "protocol: this node speaks v2; reload the page or update tether"
)

// Retired reports whether v is a protocol version this build refuses for
// good: v1 only, whatever Version is. From v2 on, a node of version N also
// speaks N-1, so the pages and CLIs of the version before keep working.
// Unknown and newer versions are not retired: a newer client gets the
// node's hello and can tell that the node is the older one.
func Retired(v int) bool { return v == 1 }

// Signing purposes: every byte string a key signs or a secret MACs starts
// with the prefix of its purpose, newline included, and no prefix starts
// another, so bytes made for one purpose never pass for another. One key
// signs for several purposes (a node's key is also its computer's CLI
// identity). Only PrefixRequest is in use so far; the others belong to the
// relay connection and the end-to-end session.
const (
	PrefixRequest    = "tether-req-v2\n"         // Request.SigningBytes; a device key
	PrefixRelayNode  = "tether-relay-node-v1\n"  // a node's answer to the relay's challenge; the node key
	PrefixRelayDial  = "tether-relay-dial-v1\n"  // a node's call back for a client session; HMAC with the control secret
	PrefixRelaySpare = "tether-relay-spare-v1\n" // a node's spare connection; HMAC with the control secret
	PrefixE2ENode    = "tether-e2e-v1/node\n"    // the node's end-to-end handshake; the node key
	PrefixE2EClient  = "tether-e2e-v1/client\n"  // the client's end-to-end handshake; a device key
	PrefixPair       = "tether-pair-v1\n"        // the proof of a pairing link's secret; HMAC with that secret
	PrefixShare      = "tether-share-v1\n"       // the proof of a share link's secret; HMAC with that secret
)

// Kinds of frames.
const (
	KindHello = "hello"
	KindReq   = "req"
	KindRes   = "res"
	KindEvent = "event"
)

// Error codes returned to clients. Authorization failures are deliberately
// collapsed into a single code so a caller cannot probe which check failed.
const (
	CodeUnauthorized = "unauthorized"
	CodeBadRequest   = "bad_request"
	CodeUnsupported  = "unsupported"
	CodeUnavailable  = "unavailable"
	CodeInternal     = "internal"
	CodeRateLimited  = "rate_limited"
)

// SendBridgeReconnecting is returned only before an idle send reaches the bridge.
// A CLI may retry this exact unavailable response; transport failures are ambiguous.
const SendBridgeReconnecting = "Cursor bridge reconnecting; try again shortly (桥在重连，稍后再发); nothing was sent or queued"

// Event types carried in Event.Type.
const (
	EventConversation         = "conversation.event"    // per-conversation progress, ui state, interrupts
	EventConversationsChanged = "conversations.changed" // data.ids; sent to every client
	EventQueueChanged         = "queue.changed"         // per-conversation send queue
	EventNodeRestarted        = "node.restarted"
	EventCursorStarted        = "cursor.started"
	EventCursorExited         = "cursor.exited"
	EventHostsChanged         = "hosts.changed"  // data.hosts: per host, how many conversations work and wait for an answer
	EventUpdateChanged        = "update.changed" // data.update: the self-update view; not written to the event store
)

var (
	ErrUnknownKind   = errors.New("protocol: unknown frame kind")
	ErrNoCommonVer   = errors.New("protocol: no common protocol version")
	ErrMissingFields = errors.New("protocol: required field missing")
	ErrBadNonce      = errors.New("protocol: nonce must be 16-64 characters of A-Z, a-z, 0-9, _ and -")
)

// Nonce length bounds; the PWA sends 32 hex digits.
const (
	minNonce = 16
	maxNonce = 64
)

// Hello opens a connection; both sides send one and negotiate a version. A
// client names its device; the node names itself: the id every request to
// it carries in Request.Node.
type Hello struct {
	Kind     string `json:"kind"`
	Versions []int  `json:"versions"`
	Device   string `json:"device,omitempty"`
	Node     string `json:"node,omitempty"`
	Software string `json:"software,omitempty"`
}

// Request is a signed command from a device to one node.
//
// Sig covers SigningBytes(): everything except Sig itself, with args reduced to
// their SHA-256 so large payloads do not blow up the signed message.
type Request struct {
	Kind   string          `json:"kind"`
	V      int             `json:"v"`
	Node   string          `json:"node"` // id of the node the request is for (its hello's Node)
	ID     string          `json:"id"`
	TS     int64           `json:"ts"` // unix milliseconds
	Nonce  string          `json:"nonce"`
	Device string          `json:"device"`
	Action string          `json:"action"`
	Args   json.RawMessage `json:"args,omitempty"`
	Sig    string          `json:"sig,omitempty"` // base64 (std, padded) Ed25519 signature
}

// Response answers exactly one Request (matched by ID).
type Response struct {
	Kind   string          `json:"kind"`
	ID     string          `json:"id"`
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *Error          `json:"error,omitempty"`
}

// Error is the machine-readable failure attached to a Response. It also
// implements error so handlers can return it directly.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message,omitempty"`
}

func (e *Error) Error() string {
	if e.Message == "" {
		return e.Code
	}
	return e.Code + ": " + e.Message
}

// NewError builds an *Error with a formatted message.
func NewError(code, format string, a ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, a...)}
}

// Event is a server-pushed frame for subscriptions (conversation.event,
// queue.changed, conversations.changed, interrupt, ...).
type Event struct {
	Kind         string          `json:"kind"`
	Type         string          `json:"event"`
	Conversation string          `json:"conversation,omitempty"`
	TS           int64           `json:"ts"`
	Data         json.RawMessage `json:"data,omitempty"`
}

// Activity kinds: what a conversation that works is doing now.
const (
	ActivityTool        = "tool"        // a tool call runs: Name and Summary say which
	ActivityReplying    = "replying"    // live text deltas in this step
	ActivitySummarizing = "summarizing" // the host compacts its context
	ActivityThinking    = "thinking"    // the model reasons, where the host shows that
	ActivityWorking     = "working"     // it works, nothing more specific is known
	// ActivityBackground: its own turn ended and only subagents it started in
	// the background still run (Molten keeps such a conversation running).
	ActivityBackground = "background"
)

// Activity is what a conversation is doing now, as conversation.event
// {type:"activity", activity}, a conversation read and a working list row
// carry it (null: it does nothing). Name is the host's own tool name and
// Summary the one-line clip its tool rows carry; both only for a tool.
type Activity struct {
	Kind    string `json:"kind"`
	Name    string `json:"name,omitempty"`
	Summary string `json:"summary,omitempty"`
}

// MarshalJSON writes a tool with its name and summary (an empty summary
// included) and any other kind alone.
func (a Activity) MarshalJSON() ([]byte, error) {
	if a.Kind == ActivityTool {
		return json.Marshal(struct {
			Kind    string `json:"kind"`
			Name    string `json:"name"`
			Summary string `json:"summary"`
		}{a.Kind, a.Name, a.Summary})
	}
	return json.Marshal(struct {
		Kind string `json:"kind"`
	}{a.Kind})
}

// NewEvent builds an event frame; data is marshalled to JSON when not nil.
func NewEvent(typ, conversation string, ts int64, data any) (Event, error) {
	ev := Event{Kind: KindEvent, Type: typ, Conversation: conversation, TS: ts}
	if data != nil {
		raw, err := json.Marshal(data)
		if err != nil {
			return Event{}, fmt.Errorf("protocol: encode %s data: %w", typ, err)
		}
		ev.Data = raw
	}
	return ev, nil
}

// NewHello builds a client's hello frame for this build.
func NewHello(device, software string) Hello {
	return Hello{Kind: KindHello, Versions: []int{Version}, Device: device, Software: software}
}

// NewNodeHello builds a node's hello frame for this build.
func NewNodeHello(node, software string) Hello {
	return Hello{Kind: KindHello, Versions: []int{Version}, Node: node, Software: software}
}

// Negotiate picks the highest version present in both lists.
func Negotiate(ours, theirs []int) (int, error) {
	best := 0
	for _, o := range ours {
		for _, t := range theirs {
			if o == t && o > best {
				best = o
			}
		}
	}
	if best == 0 {
		return 0, ErrNoCommonVer
	}
	return best, nil
}

// SigningBytes is the canonical byte string a device signs:
//
//	tether-req-v2\n<node>\n<id>\n<ts>\n<nonce>\n<device>\n<action>\n<hex sha256(canonical args)>
//
// It names the node the request is for, so a request signed for one node
// does not verify on another. Field order is fixed; args are hashed so the
// signature is independent of JSON formatting.
func (r Request) SigningBytes() []byte {
	sum := sha256.Sum256(canonicalArgs(r.Args))
	var b bytes.Buffer
	b.WriteString(PrefixRequest)
	b.WriteString(r.Node)
	for _, part := range []string{r.ID, strconv.FormatInt(r.TS, 10), r.Nonce, r.Device, r.Action} {
		b.WriteByte('\n')
		b.WriteString(part)
	}
	b.WriteByte('\n')
	b.WriteString(fmt.Sprintf("%x", sum))
	return b.Bytes()
}

// canonicalArgs re-encodes args with Go's deterministic map ordering so two
// semantically equal argument objects sign identically. Invalid JSON is signed
// as-is (validation rejects it later anyway).
func canonicalArgs(raw json.RawMessage) []byte {
	if len(raw) == 0 {
		return []byte("null")
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return raw
	}
	out, err := json.Marshal(v)
	if err != nil {
		return raw
	}
	return out
}

// Validate checks the structural requirements of a request before any
// cryptographic work happens.
func (r Request) Validate() error {
	if r.Kind != KindReq || r.Node == "" || r.ID == "" || r.Nonce == "" || r.Device == "" || r.Action == "" || r.TS == 0 {
		return ErrMissingFields
	}
	if !validNonce(r.Nonce) {
		return ErrBadNonce
	}
	if r.V != Version {
		return fmt.Errorf("%w: v=%d", ErrNoCommonVer, r.V)
	}
	if len(r.Args) > 0 && !json.Valid(r.Args) {
		return fmt.Errorf("protocol: args is not valid JSON")
	}
	return nil
}

// validNonce: ^[A-Za-z0-9_-]{16,64}$. The node stores nonces one per line,
// so spaces, line breaks and unbounded lengths never reach the file.
func validNonce(s string) bool {
	if len(s) < minNonce || len(s) > maxNonce {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// OKResponse builds a success response for req.
func OKResponse(id string, result any) (Response, error) {
	raw, err := json.Marshal(result)
	if err != nil {
		return Response{}, err
	}
	return Response{Kind: KindRes, ID: id, OK: true, Result: raw}, nil
}

// ErrResponse builds a failure response.
func ErrResponse(id, code, message string) Response {
	return Response{Kind: KindRes, ID: id, OK: false, Error: &Error{Code: code, Message: message}}
}

// Encode marshals any frame as a single JSON line.
func Encode(frame any) ([]byte, error) {
	out, err := json.Marshal(frame)
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}

// Decode parses one frame and returns the typed struct (Hello, Request,
// Response or Event) according to its kind.
func Decode(data []byte) (any, error) {
	var probe struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return nil, err
	}
	switch probe.Kind {
	case KindHello:
		var f Hello
		return f, json.Unmarshal(data, &f)
	case KindReq:
		var f Request
		return f, json.Unmarshal(data, &f)
	case KindRes:
		var f Response
		return f, json.Unmarshal(data, &f)
	case KindEvent:
		var f Event
		return f, json.Unmarshal(data, &f)
	}
	return nil, fmt.Errorf("%w: %q", ErrUnknownKind, probe.Kind)
}
