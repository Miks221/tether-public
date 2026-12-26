package rpc

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxRequest   = 256 << 10
	maxResponse  = 32 << 20
	maxFrame     = 8 << 20
	maxErrorBody = 64 << 10
	maxDelta     = 64 << 10 // one AttachSession text delta kept in memory

	// maxEventCursors is how many sessions keep a last event id. The map
	// is memory only. The oldest session is dropped past this.
	maxEventCursors = 64

	readTimeout      = 5 * time.Second
	writeTimeout     = 15 * time.Second
	handshakeTimeout = 5 * time.Second
	retryAfter       = 60 * time.Second
	dialTimeout      = 2 * time.Second
	connectTimeout   = dialTimeout + handshakeTimeout
)

// Config says which daemon to talk to.
type Config struct {
	Profile Profile
	// Root is the daemon root directory: its records, and on Unix its
	// socket. The caller has already chosen and checked it.
	Root string
	// Pipe is the daemon's pipe name on Windows, ignored elsewhere.
	Pipe string
	// Version is the installed Cursor version; the daemon must have been
	// started by it.
	Version string
	Logger  *slog.Logger
}

// Client holds at most one connection to the daemon. Every connection is
// made the same way: read the records, dial, check the peer, handshake;
// only then do calls go out on it. A dead connection is never redialed
// behind the caller's back: the next call starts that sequence over.
type Client struct {
	cfg   Config
	log   *slog.Logger
	path  [methodCount + 1]string
	paths map[string]Method

	readTimeout, writeTimeout, retryAfter time.Duration

	// lock holds the fields below; a caller waiting for it gives up when
	// its context ends.
	lock       chan struct{}
	cc         *http.ClientConn
	info       json.RawMessage
	failErr    error
	failUntil  time.Time
	lastReason string

	// owned is the sessions a successful CreateSession on this client
	// established. Permissions and titles are sent only for those.
	ownedMu sync.Mutex
	owned   map[string]struct{}

	// cursors is the last event id seen per session. It is not persisted.
	cursorMu  sync.Mutex
	cursorSeq uint64
	cursors   map[string]eventCursor
}

// eventCursor is one session's highest event id and when it was seen.
type eventCursor struct {
	id  string
	seq uint64
}

// New checks cfg and returns a client. It does not connect.
func New(cfg Config) (*Client, error) {
	cfg.Profile = cfg.Profile.clone()
	if err := cfg.Profile.Validate(); err != nil {
		return nil, err
	}
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	c := &Client{
		cfg: cfg, log: log, paths: make(map[string]Method, methodCount),
		readTimeout: readTimeout, writeTimeout: writeTimeout, retryAfter: retryAfter,
		lock: make(chan struct{}, 1), lastReason: "not-connected",
	}
	for m, name := range cfg.Profile.Methods {
		p := "/" + cfg.Profile.Service + "/" + name
		c.path[m.id] = p
		c.paths[p] = m
	}
	return c, nil
}

// InterruptRequest stops one turn for the user. It has no other fields:
// the client never stops a session tree or sends a stop reason, and the
// initiator is always the profile's user stop.
type InterruptRequest struct {
	SessionID string
	TurnID    string
}

var (
	reID   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)
	reTurn = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)
	reEnum = regexp.MustCompile(`^[A-Za-z0-9_]{1,64}$`)
)

func (c *Client) interruptBody(req any) (map[string]string, error) {
	var r InterruptRequest
	switch v := req.(type) {
	case InterruptRequest:
		r = v
	case *InterruptRequest:
		if v == nil {
			return nil, fmt.Errorf("%w: no interrupt request", ErrNotAllowed)
		}
		r = *v
	default:
		return nil, fmt.Errorf("%w: an interrupt takes an InterruptRequest", ErrNotAllowed)
	}
	if !reID.MatchString(r.SessionID) || !reTurn.MatchString(r.TurnID) {
		return nil, fmt.Errorf("%w: interrupt request", ErrNotAllowed)
	}
	f := c.cfg.Profile.Interrupt
	return map[string]string{f.Session: r.SessionID, f.Turn: r.TurnID, f.InitiatedBy: f.UserStop}, nil
}

// SendActionRequest is the only SendAction body. It is one user message
// delivered as send-now. Other action cases cannot be represented, and the
// delivery is the profile's now value, not a field of this request. The
// daemon answers with the steered value when it inserts the message.
type SendActionRequest struct {
	SessionID           string
	Text                string
	MessageID           string
	ReplaceQueuedTurnID string
	RequestedModel      map[string]any
	OmitFiles           bool
	HostHooks           bool
}

func (c *Client) sendActionBody(req any) (map[string]any, error) {
	var r SendActionRequest
	switch v := req.(type) {
	case SendActionRequest:
		r = v
	case *SendActionRequest:
		if v == nil {
			return nil, fmt.Errorf("%w: no send-action request", ErrNotAllowed)
		}
		r = *v
	default:
		return nil, fmt.Errorf("%w: a send-action takes a SendActionRequest", ErrNotAllowed)
	}
	if !reID.MatchString(r.SessionID) || !reID.MatchString(r.MessageID) {
		return nil, fmt.Errorf("%w: send-action request", ErrNotAllowed)
	}
	if r.ReplaceQueuedTurnID != "" && !reTurn.MatchString(r.ReplaceQueuedTurnID) {
		return nil, fmt.Errorf("%w: send-action queued turn", ErrNotAllowed)
	}
	if strings.TrimSpace(r.Text) == "" && r.ReplaceQueuedTurnID == "" {
		return nil, fmt.Errorf("%w: send-action needs text", ErrNotAllowed)
	}
	if strings.ContainsRune(r.Text, 0) || len(r.Text) > 64<<10 {
		return nil, fmt.Errorf("%w: send-action text", ErrNotAllowed)
	}
	a := c.cfg.Profile.Action
	user := map[string]any{a.MessageID: r.MessageID}
	if r.Text != "" {
		user[a.Text] = r.Text
	}
	msg := map[string]any{
		a.Session: r.SessionID,
		a.Action: map[string]any{
			a.User: map[string]any{a.Message: user},
		},
		a.Delivery: a.Now,
	}
	if r.ReplaceQueuedTurnID != "" {
		msg[a.Replace] = r.ReplaceQueuedTurnID
	}
	if r.RequestedModel != nil {
		model, err := screenModel(r.RequestedModel)
		if err != nil {
			return nil, err
		}
		msg[a.Requested] = model
	}
	opts := map[string]any{}
	if r.OmitFiles {
		opts[a.OmitFiles] = true
	}
	if r.HostHooks {
		opts[a.HostHooks] = true
	}
	if len(opts) > 0 {
		msg[a.Options] = opts
	}
	return msg, nil
}

// screenModel keeps a requested-model object from carrying an action case.
func screenModel(v any) (any, error) {
	raw, err := json.Marshal(v)
	if err != nil || len(raw) > 16<<10 {
		return nil, fmt.Errorf("%w: model", ErrNotAllowed)
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("%w: model", ErrNotAllowed)
	}
	if err := modelAllowed(out); err != nil {
		return nil, err
	}
	return out, nil
}

func modelAllowed(v any) error {
	switch t := v.(type) {
	case map[string]any:
		for k, child := range t {
			if !reField.MatchString(k) || strings.HasSuffix(k, "Action") || k == "action" {
				return fmt.Errorf("%w: model field", ErrNotAllowed)
			}
			if err := modelAllowed(child); err != nil {
				return err
			}
		}
	case []any:
		for _, child := range t {
			if err := modelAllowed(child); err != nil {
				return err
			}
		}
	case string, bool, float64, nil:
		return nil
	default:
		return fmt.Errorf("%w: model value", ErrNotAllowed)
	}
	return nil
}

// Call sends one request and decodes the answer into resp (nil discards
// it). The daemon-info method is the handshake's alone; InterruptTurn takes
// an InterruptRequest; SendAction takes a SendActionRequest;
// PushPermissions takes a PermitRequest for a session this client opened;
// SetSessionTitle takes a TitleRequest for one of those sessions;
// WatchSessionInteractions returns the stream's first message and cancels
// the rest.

// ExecMode is which of the Agents window's permission pushes to send.
// Anything else is refused.
type ExecMode uint8

const (
	ExecAsk ExecMode = iota + 1
	ExecSandbox
	ExecUnrestricted
)

// PermitRequest pushes the window's permissions for one session this client
// opened. Mode selects the body. Allow and deny lists are not fields: the
// client fills the profile's fixed entries.
type PermitRequest struct {
	SessionID string
	ClientID  string
	Mode      ExecMode
}

// TitleRequest sets the title of a session this client opened.
type TitleRequest struct {
	SessionID string
	Title     string
}

// noteOwned records a session this client created. PushPermissions and
// SetSessionTitle refuse every other id. Call is the only writer.
func (c *Client) noteOwned(session string) {
	if !reID.MatchString(session) {
		return
	}
	c.ownedMu.Lock()
	defer c.ownedMu.Unlock()
	if c.owned == nil {
		c.owned = map[string]struct{}{}
	}
	if _, ok := c.owned[session]; !ok && len(c.owned) >= 4096 {
		for id := range c.owned {
			delete(c.owned, id)
			break
		}
	}
	c.owned[session] = struct{}{}
}

// noteCreated records the session a successful CreateSession established.
// The id is the answer's Created field when that answer names it. The
// daemon's answer message has no fields, so an answer that omits the field
// records the id this client sent under the same name. An answer that names
// the field without a session id records nothing, including an id the
// request carried.
func (c *Client) noteCreated(req []byte, resp any) {
	field := c.cfg.Profile.Created
	if field == "" {
		return
	}
	if resp != nil {
		if id, named := answerSession(resp, field); named {
			if id != "" {
				c.noteOwned(id)
			}
			return
		}
	}
	if id := requestSession(req, field); id != "" {
		c.noteOwned(id)
	}
}

func answerSession(resp any, field string) (id string, named bool) {
	switch v := resp.(type) {
	case *map[string]json.RawMessage:
		if v == nil || *v == nil {
			return "", false
		}
		raw, ok := (*v)[field]
		if !ok {
			return "", false
		}
		return sessionText(raw), true
	case map[string]json.RawMessage:
		raw, ok := v[field]
		if !ok {
			return "", false
		}
		return sessionText(raw), true
	case *map[string]any:
		if v == nil || *v == nil {
			return "", false
		}
		return anySession(*v, field)
	case map[string]any:
		return anySession(v, field)
	default:
		return "", false
	}
}

func anySession(m map[string]any, field string) (string, bool) {
	val, ok := m[field]
	if !ok {
		return "", false
	}
	s, _ := val.(string)
	if reID.MatchString(s) {
		return s, true
	}
	return "", true
}

func requestSession(req []byte, field string) string {
	var m map[string]json.RawMessage
	if json.Unmarshal(req, &m) != nil {
		return ""
	}
	raw, ok := m[field]
	if !ok {
		return ""
	}
	return sessionText(raw)
}

func sessionText(raw json.RawMessage) string {
	var s string
	if len(raw) == 0 || json.Unmarshal(raw, &s) != nil || !reID.MatchString(s) {
		return ""
	}
	return s
}

func (c *Client) owns(session string) bool {
	c.ownedMu.Lock()
	defer c.ownedMu.Unlock()
	_, ok := c.owned[session]
	return ok
}

func (c *Client) permitBody(req any) (map[string]any, error) {
	var r PermitRequest
	switch v := req.(type) {
	case PermitRequest:
		r = v
	case *PermitRequest:
		if v == nil {
			return nil, fmt.Errorf("%w: no permissions request", ErrNotAllowed)
		}
		r = *v
	default:
		return nil, fmt.Errorf("%w: permissions take a PermitRequest", ErrNotAllowed)
	}
	if !c.owns(r.SessionID) || !reID.MatchString(r.SessionID) || !reID.MatchString(r.ClientID) {
		return nil, fmt.Errorf("%w: permissions session", ErrNotAllowed)
	}
	f := c.cfg.Profile.Permit
	var mode, policy string
	switch r.Mode {
	case ExecAsk:
		mode, policy = f.Ask, f.InsecureNone
	case ExecSandbox:
		mode, policy = f.Ask, f.WorkspaceReadWrite
	case ExecUnrestricted:
		mode, policy = f.Unrestricted, f.InsecureNone
	default:
		return nil, fmt.Errorf("%w: permissions mode", ErrNotAllowed)
	}
	allow := []string{f.NoneTool}
	deny := make([]string, 0, 1+len(f.ComputerDeny))
	deny = append(deny, f.NoneTool)
	deny = append(deny, f.ComputerDeny...)
	for _, s := range append(append([]string{}, allow...), deny...) {
		if hasShellRule(s) {
			return nil, fmt.Errorf("%w: permissions list", ErrNotAllowed)
		}
	}
	return map[string]any{
		f.Session: r.SessionID,
		f.Client:  r.ClientID,
		f.Permissions: map[string]any{
			f.Allow:        allow,
			f.Deny:         deny,
			f.Approval:     mode,
			f.ReadBoundary: f.BoundaryWorkspace,
			f.UserPolicy:   map[string]any{f.PolicyType: policy},
			f.TeamPolicy: map[string]any{
				f.Network: map[string]any{
					f.NetDefault: f.NetDeny,
					f.Allow:      []string{f.PendingAllow},
				},
				f.ReadBoundary:  f.TeamBoundary,
				f.ExtraReads:    []string{},
				f.OverrideReads: false,
			},
		},
	}, nil
}

func (c *Client) titleBody(req any) (map[string]any, error) {
	var r TitleRequest
	switch v := req.(type) {
	case TitleRequest:
		r = v
	case *TitleRequest:
		if v == nil {
			return nil, fmt.Errorf("%w: no title request", ErrNotAllowed)
		}
		r = *v
	default:
		return nil, fmt.Errorf("%w: a title takes a TitleRequest", ErrNotAllowed)
	}
	title := strings.TrimSpace(r.Title)
	if !c.owns(r.SessionID) || !reID.MatchString(r.SessionID) || title == "" || len([]rune(title)) > 64 {
		return nil, fmt.Errorf("%w: title session", ErrNotAllowed)
	}
	if strings.ContainsAny(title, "\r\n\x00") {
		return nil, fmt.Errorf("%w: title text", ErrNotAllowed)
	}
	f := c.cfg.Profile.Title
	return map[string]any{f.Session: r.SessionID, f.Title: title}, nil
}
func (c *Client) Call(ctx context.Context, m Method, req, resp any) (err error) {
	// AttachSession is not Call: a caller-supplied body could name a client
	// or another field. Follow builds the request itself.
	if !m.valid() || m.id == idDaemonInfo || m.id == idAttach {
		return fmt.Errorf("%w: method %s", ErrNotAllowed, m)
	}
	if m.id == idInterrupt {
		if req, err = c.interruptBody(req); err != nil {
			return err
		}
	}
	if m.id == idSendAction {
		if req, err = c.sendActionBody(req); err != nil {
			return err
		}
	}
	if m.id == idPushPermissions {
		if req, err = c.permitBody(req); err != nil {
			return err
		}
	}
	if m.id == idSetTitle {
		if req, err = c.titleBody(req); err != nil {
			return err
		}
	}
	body, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("%w: %s: request does not encode", ErrNotAllowed, m)
	}
	if len(body) > maxRequest {
		return fmt.Errorf("%w: %s request", ErrTooLarge, m)
	}
	started := time.Now()
	status := 0
	defer func() { c.logCall(ctx, m, status, err, time.Since(started)) }()
	cc, err := c.conn(ctx)
	if err != nil {
		return err
	}
	timeout := c.readTimeout
	if m.write() {
		timeout = c.writeTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if m.id == idWatchInteractions {
		status, err = c.stream(ctx, cc, m, body, resp)
	} else {
		status, err = c.unary(ctx, cc, m, body, resp)
	}
	if err == nil && m.id == idCreateSession {
		c.noteCreated(body, resp)
	}
	return err
}

// Interrupt stops one turn.
func (c *Client) Interrupt(ctx context.Context, r InterruptRequest) error {
	return c.Call(ctx, InterruptTurn(), r, nil)
}

// Ready connects if needed and reports whether the daemon passed its checks
// and handshake.
func (c *Client) Ready(ctx context.Context) error {
	_, err := c.conn(ctx)
	return err
}

// DaemonInfo returns the daemon's answer to the last handshake.
func (c *Client) DaemonInfo() json.RawMessage {
	c.lock <- struct{}{}
	defer c.unlock()
	return append(json.RawMessage(nil), c.info...)
}

// Endpoint reports whether the daemon's socket or pipe is there. It does
// not use the cached connection and it does not send a request: a
// connection whose error is still empty is not a live daemon.
func (c *Client) Endpoint(ctx context.Context) error {
	return c.endpoint(ctx)
}

// Close drops the connection.
func (c *Client) Close() error {
	c.lock <- struct{}{}
	defer c.unlock()
	if c.cc != nil {
		c.cc.Close()
		c.cc = nil
	}
	return nil
}

func (c *Client) unlock() { <-c.lock }

// conn returns the checked connection, making one if there is none or the
// last one died. After a failed handshake it does not try again until the
// retry delay has passed.
func (c *Client) conn(ctx context.Context) (*http.ClientConn, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("molten rpc: waiting for the connection: %w", err)
	}
	select {
	case c.lock <- struct{}{}:
	case <-ctx.Done():
		return nil, fmt.Errorf("molten rpc: waiting for the connection: %w", ctx.Err())
	}
	defer c.unlock()
	cc, err := c.connLocked(ctx)
	c.noteConn(err)
	return cc, err
}

func (c *Client) connLocked(ctx context.Context) (*http.ClientConn, error) {
	if c.cc != nil {
		if c.cc.Err() == nil {
			return c.cc, nil
		}
		c.cc.Close()
		c.cc = nil
	}
	if time.Now().Before(c.failUntil) {
		return nil, c.failErr
	}
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	rec, err := readRecord(c.cfg.Root, &c.cfg.Profile)
	if err != nil {
		return nil, err
	}
	dctx, cancel := context.WithTimeout(ctx, dialTimeout)
	nc, err := c.dial(dctx, rec)
	cancel()
	if err != nil {
		return nil, err
	}
	cc, err := clientConn(ctx, nc)
	if err != nil {
		nc.Close()
		return nil, ErrUnavailable
	}
	info, err := c.handshake(ctx, cc, rec)
	if err != nil {
		cc.Close()
		if errors.Is(err, ErrHandshake) || errors.Is(err, ErrVersion) {
			c.failErr, c.failUntil = err, time.Now().Add(c.retryAfter)
		}
		return nil, err
	}
	c.cc, c.info, c.failErr, c.failUntil = cc, info, nil, time.Time{}
	return cc, nil
}

// clientConn runs HTTP/2 with prior knowledge on nc, the one connection the
// transport can ever have: its dialer hands out nc once and refuses after.
func clientConn(ctx context.Context, nc net.Conn) (*http.ClientConn, error) {
	var once sync.Once
	tr := &http.Transport{
		Proxy: nil,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			var conn net.Conn
			once.Do(func() { conn = nc })
			if conn == nil {
				return nil, errors.New("molten rpc: no second connection")
			}
			return conn, nil
		},
		DialTLSContext: func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("molten rpc: no TLS")
		},
		DisableCompression:     true,
		MaxResponseHeaderBytes: 64 << 10,
	}
	tr.Protocols = new(http.Protocols)
	tr.Protocols.SetUnencryptedHTTP2(true)
	return tr.NewClientConn(ctx, "http", "localhost:80")
}

func (c *Client) handshake(ctx context.Context, cc *http.ClientConn, rec record) (json.RawMessage, error) {
	if rec.version != c.cfg.Version {
		return nil, ErrVersion
	}
	h := c.cfg.Profile.Handshake
	body, _ := json.Marshal(map[string]any{h.RevisionField: h.Revision, h.LocalLoopField: h.LocalLoop})
	ctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	var ans json.RawMessage
	if _, err := c.unary(ctx, cc, GetDaemonInfo(), body, &ans); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrHandshake, err)
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(ans, &fields) != nil {
		return nil, fmt.Errorf("%w: answer", ErrHandshake)
	}
	if rev, ok := jsonText(fields[h.RespRevision]); !ok || rev != h.Revision {
		return nil, fmt.Errorf("%w: schema revision", ErrHandshake)
	}
	if pid, err := jsonInt(fields[h.RespPID]); err != nil || pid != rec.pid {
		return nil, fmt.Errorf("%w: process id", ErrHandshake)
	}
	if h.RespLocalLoop != "" {
		var loop bool
		if json.Unmarshal(fields[h.RespLocalLoop], &loop) != nil || loop != h.LocalLoop {
			return nil, fmt.Errorf("%w: local loop", ErrHandshake)
		}
	}
	return ans, nil
}

// postPath is a request with an empty message to path, as the tests reach
// the path check with.
func (c *Client) postPath(ctx context.Context, path string) error {
	cc, err := c.conn(ctx)
	if err != nil {
		return err
	}
	resp, err := c.post(ctx, cc, path, "application/json", []byte("{}"))
	if err == nil {
		resp.Body.Close()
	}
	return err
}

// post is the client's only way out: the path must be one of the thirteen
// fixed when the client was built.
// postOpen is post with a body whose end is not the end of the bytes.
// ContentLength -1 keeps the request stream open until r returns EOF,
// which a follow uses so the daemon does not abort the handler.
// followPost writes frame on a pipe and calls post with the read side.
// The request stream stays open until the returned close runs. post
// failing closes that side before followPost returns, so the writer
// does not block after the error.
func followPost(ctx context.Context, frame []byte, post func(context.Context, io.Reader) (*http.Response, error)) (*http.Response, func(), error) {
	pr, pw := io.Pipe()
	reqCtx, cancel := context.WithCancel(ctx)
	closeReq := func() {
		cancel()
		_ = pr.Close()
	}
	go func() {
		_, _ = pw.Write(frame)
		<-reqCtx.Done()
		_ = pw.Close()
	}()
	resp, err := post(reqCtx, pr)
	if err != nil {
		_ = pr.CloseWithError(err)
		cancel()
		return nil, func() {}, err
	}
	return resp, closeReq, nil
}

func (c *Client) postOpen(ctx context.Context, cc *http.ClientConn, path, ctype string, r io.Reader) (*http.Response, error) {
	if m, ok := c.paths[path]; !ok || c.path[m.id] != path {
		return nil, fmt.Errorf("%w: path outside the allowlist", ErrNotAllowed)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://localhost"+path, r)
	if err != nil {
		return nil, fmt.Errorf("%w: request", ErrNotAllowed)
	}
	req.ContentLength = -1
	req.Header.Set("Content-Type", ctype)
	req.Header.Set("Connect-Protocol-Version", "1")
	resp, err := cc.RoundTrip(req)
	if err != nil {
		return nil, transportErr(ctx)
	}
	return resp, nil
}

func (c *Client) post(ctx context.Context, cc *http.ClientConn, path, ctype string, body []byte) (*http.Response, error) {
	if m, ok := c.paths[path]; !ok || c.path[m.id] != path {
		return nil, fmt.Errorf("%w: path outside the allowlist", ErrNotAllowed)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://localhost"+path, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("%w: request", ErrNotAllowed)
	}
	req.Header.Set("Content-Type", ctype)
	req.Header.Set("Connect-Protocol-Version", "1")
	if dl, ok := ctx.Deadline(); ok {
		if ms := time.Until(dl).Milliseconds(); ms > 0 {
			req.Header.Set("Connect-Timeout-Ms", fmt.Sprint(ms))
		}
	}
	resp, err := cc.RoundTrip(req)
	if err != nil {
		return nil, transportErr(ctx)
	}
	return resp, nil
}

func transportErr(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w (%w)", ErrTransport, err)
	}
	return ErrTransport
}

func (c *Client) name(m Method) string { return c.cfg.Profile.Methods[m] }

func (c *Client) unary(ctx context.Context, cc *http.ClientConn, m Method, body []byte, out any) (int, error) {
	resp, err := c.post(ctx, cc, c.path[m.id], "application/json", body)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, c.daemonError(m, resp)
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		return resp.StatusCode, fmt.Errorf("%w: %s content type", ErrDecode, c.name(m))
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return resp.StatusCode, transportErr(ctx)
	}
	if len(raw) > maxResponse {
		// The request is already on the wire. The message still ends in
		// " answer", which is how a send tells this from a request that
		// was refused before it left.
		return resp.StatusCode, fmt.Errorf("%w: %s answer", ErrAnswerTooLarge, c.name(m))
	}
	if out != nil && json.Unmarshal(raw, out) != nil {
		return resp.StatusCode, fmt.Errorf("%w: %s", ErrDecode, c.name(m))
	}
	return resp.StatusCode, nil
}

// daemonError keeps the status and the Connect code of a failed call.
func (c *Client) daemonError(m Method, resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	var e struct {
		Code json.RawMessage `json:"code"`
	}
	code := ""
	if json.Unmarshal(raw, &e) == nil && len(e.Code) > 0 {
		s, _ := jsonText(e.Code)
		code = cleanCode(s)
	}
	return &Error{Method: c.name(m), Status: resp.StatusCode, Code: code}
}

const (
	flagCompressed = 0x01
	flagEndStream  = 0x02
)

// TextEvent is one AttachSession frame tether keeps: a text delta, a
// turn start, a segment boundary, progress, or a turn end. Truncated means the
// delta was longer than maxDelta and only its head was kept. Boundary
// means a tool call started, so the assistant text so far belongs to the
// history; Text is empty and only an allowed progress summary survives. Settled
// is the turn-settled snapshot when the profile names it. Its title and
// detail stay in memory for classification and are not logged.
type TextEvent struct {
	Text      string
	Started   bool
	Turn      string
	Progress  *Progress
	Ended     bool
	Truncated bool
	Boundary  bool
	Settled   *TurnSettled
}

// TurnSettled is the settled snapshot's outcome. Err is nil when the
// frame carried no error object.
type TurnSettled struct {
	Turn    string
	Outcome string
	Err     *TurnError
}

// TurnError is the settled error. Title and Detail are server text: a
// caller may match them in memory and must not log them or send them on.
type TurnError struct {
	Kind        string
	Action      string
	ConnectCode string
	Retryable   bool
	Title       string
	Detail      string
}

// Follow reads the AttachSession stream of sessionID until ctx ends, the
// stream ends, or on returns false. The request is the session id and,
// when this client has seen one, the last event id. on is called for a
// text delta, a turn start, a segment boundary, progress, or a turn end.
func (c *Client) Follow(ctx context.Context, sessionID string, on func(TextEvent) bool) (err error) {
	m := AttachSession()
	if !reID.MatchString(sessionID) || on == nil {
		return fmt.Errorf("%w: method %s", ErrNotAllowed, m)
	}
	body, err := c.attachBody(ctx, sessionID)
	if err != nil {
		return err
	}
	started := time.Now()
	status := 0
	var nFrame, nText int
	var sketch string
	var learned bool
	defer func() {
		c.logCall(ctx, m, status, err, time.Since(started))
		// A stream that ends without text is how a wrong frame shape shows
		// up. The sketch is key names only, never a value. A learn that
		// stopped once it had the event id was not looking for text.
		if err == nil && nText == 0 && !learned {
			id, _ := ctx.Value(sessionKey{}).(string)
			if !reID.MatchString(id) {
				id = ""
			}
			c.log.Info("molten follow had no text", "session", id, "frames", nFrame, "shape", sketch)
		}
	}()
	cc, err := c.conn(ctx)
	if err != nil {
		return err
	}
	env := make([]byte, 5, 5+len(body))
	binary.BigEndian.PutUint32(env[1:], uint32(len(body)))
	// The request message is the session id and, when one is known, the last
	// event id. The request stream stays open until this follow returns:
	// the daemon aborts the handler when that stream closes, which would
	// end the live tail after the checkpoint. A post that fails closes the
	// read side itself, so the writer is not left blocked.
	resp, closeReq, err := followPost(ctx, append(env, body...), func(ctx context.Context, r io.Reader) (*http.Response, error) {
		return c.postOpen(ctx, cc, c.path[m.id], "application/connect+json", r)
	})
	if err != nil {
		return err
	}
	defer closeReq()
	defer resp.Body.Close()
	status = resp.StatusCode
	if resp.StatusCode != http.StatusOK {
		return c.daemonError(m, resp)
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/connect+json") {
		return fmt.Errorf("%w: %s content type", ErrDecode, c.name(m))
	}
	noteFollowReady(ctx)
	for {
		if err := ctx.Err(); err != nil {
			if c.learnStopped(ctx, sessionID) {
				learned = true
				return nil
			}
			return err
		}
		var hdr [5]byte
		if _, err := io.ReadFull(resp.Body, hdr[:]); err != nil {
			// The daemon closes a finished stream without an end frame.
			// That is the end, not a failed call. So is the caller closing
			// a learn after the event id was stored.
			if errors.Is(err, io.EOF) && ctx.Err() == nil {
				return nil
			}
			if c.learnStopped(ctx, sessionID) {
				learned = true
				return nil
			}
			return transportErr(ctx)
		}
		n := binary.BigEndian.Uint32(hdr[1:])
		if hdr[0]&flagCompressed != 0 {
			return fmt.Errorf("%w: %s compressed frame", ErrDecode, c.name(m))
		}
		if n > maxFrame {
			return ErrSnapshotTooLarge
		}
		msg := make([]byte, n)
		if _, err := io.ReadFull(resp.Body, msg); err != nil {
			if c.learnStopped(ctx, sessionID) {
				learned = true
				return nil
			}
			return transportErr(ctx)
		}
		if hdr[0]&flagEndStream != 0 {
			var end struct {
				Error *struct {
					Code json.RawMessage `json:"code"`
				} `json:"error"`
			}
			if json.Unmarshal(msg, &end) == nil && end.Error != nil {
				s, _ := jsonText(end.Error.Code)
				return &Error{Method: c.name(m), Status: status, Code: cleanCode(s)}
			}
			return nil
		}
		nFrame++
		c.rememberEvent(sessionID, msg)
		ev, ok := c.attachEvent(msg)
		if !ok {
			if strings.Count(sketch, " | ") < 2 {
				if s := keySketch(msg); s != "" && !strings.Contains(sketch, s) {
					if sketch != "" {
						sketch += " | "
					}
					sketch += s
				}
			}
			continue
		}
		if ev.Text != "" {
			nText++
		}
		if !on(ev) {
			return nil
		}
	}
}

// attachBody is the only AttachSession request. The session id, and the
// last event id when this client has seen one. screenAttach refuses
// anything else.
func (c *Client) attachBody(ctx context.Context, sessionID string) ([]byte, error) {
	f := c.cfg.Profile.Attach
	body := map[string]string{f.Session: sessionID}
	// A stored cursor resumes after that event, so the settled snapshot
	// that arrived with it is not sent again. The short read that wants
	// the snapshot omits the cursor.
	if cur := c.lastCursor(sessionID); cur != "" && f.Cursor != "" && !settledRead(ctx) {
		body[f.Cursor] = cur
	}
	if err := screenAttach(body, f.Session, f.Cursor); err != nil {
		return nil, fmt.Errorf("%w: method %s", ErrNotAllowed, AttachSession())
	}
	raw, err := json.Marshal(body)
	if err != nil || len(raw) > maxRequest {
		return nil, fmt.Errorf("%w: method %s", ErrNotAllowed, AttachSession())
	}
	return raw, nil
}

// screenAttach allows the session id and, when present, one uint64
// lastEventId. Any other field is refused.
func screenAttach(body map[string]string, sessionKey, cursorKey string) error {
	if len(body) == 0 || len(body) > 2 {
		return ErrNotAllowed
	}
	sid, ok := body[sessionKey]
	if !ok || !reID.MatchString(sid) {
		return ErrNotAllowed
	}
	for k, v := range body {
		switch k {
		case sessionKey:
			continue
		case cursorKey:
			if cursorKey == "" || cursorKey == sessionKey || !reField.MatchString(cursorKey) {
				return ErrNotAllowed
			}
			if _, ok := canonicalUint(v); !ok {
				return ErrNotAllowed
			}
		default:
			return ErrNotAllowed
		}
	}
	return nil
}

func (c *Client) rememberEvent(sessionID string, msg []byte) {
	key := c.cfg.Profile.Attach.Event
	if key == "" || len(msg) == 0 || msg[0] != '{' {
		return
	}
	var frame map[string]json.RawMessage
	if json.Unmarshal(msg, &frame) != nil {
		return
	}
	id, ok := eventID(frame[key])
	if !ok {
		return
	}
	c.noteCursor(sessionID, id)
}

func eventID(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", false
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return canonicalUint(s)
	}
	var n uint64
	if json.Unmarshal(raw, &n) == nil {
		return strconv.FormatUint(n, 10), true
	}
	return "", false
}

func canonicalUint(s string) (string, bool) {
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return "", false
	}
	canon := strconv.FormatUint(n, 10)
	if canon != s {
		return "", false
	}
	return canon, true
}

func (c *Client) noteCursor(session, id string) {
	if !reID.MatchString(session) {
		return
	}
	if _, ok := canonicalUint(id); !ok {
		return
	}
	c.cursorMu.Lock()
	defer c.cursorMu.Unlock()
	if c.cursors == nil {
		c.cursors = map[string]eventCursor{}
	}
	if prev, ok := c.cursors[session]; ok {
		pn, _ := strconv.ParseUint(prev.id, 10, 64)
		nn, _ := strconv.ParseUint(id, 10, 64)
		if nn < pn {
			return
		}
	}
	c.cursorSeq++
	c.cursors[session] = eventCursor{id: id, seq: c.cursorSeq}
	for len(c.cursors) > maxEventCursors {
		var old string
		var seq uint64 = ^uint64(0)
		for k, v := range c.cursors {
			if v.seq < seq {
				seq = v.seq
				old = k
			}
		}
		delete(c.cursors, old)
	}
}

func (c *Client) lastCursor(session string) string {
	c.cursorMu.Lock()
	defer c.cursorMu.Unlock()
	return c.cursors[session].id
}

// HasEventCursor reports whether this client has seen an event id for the
// session. The id stays in memory only.
func (c *Client) HasEventCursor(session string) bool {
	return c.lastCursor(session) != ""
}

func (c *Client) attachEvent(msg []byte) (TextEvent, bool) {
	f := c.cfg.Profile.Attach
	var frame map[string]json.RawMessage
	if json.Unmarshal(msg, &frame) != nil {
		return TextEvent{}, false
	}
	if f.Started != "" && attachPresent(frame[f.Started]) {
		ev := TextEvent{Started: true}
		if f.Progress.Completed != "" && f.Failure.Turn != "" {
			var start map[string]json.RawMessage
			if json.Unmarshal(frame[f.Started], &start) == nil {
				ev.Turn = progressID(start[f.Failure.Turn])
			}
		}
		return ev, true
	}
	if raw, ok := frame[f.Settled]; ok && len(raw) > 0 && string(raw) != "null" {
		return TextEvent{Ended: true, Settled: c.decodeSettled(raw)}, true
	}
	up, ok := frame[f.Update]
	if !ok {
		return TextEvent{}, false
	}
	var inner map[string]json.RawMessage
	if json.Unmarshal(up, &inner) != nil {
		return TextEvent{}, false
	}
	if raw, ok := inner[f.Ended]; ok && len(raw) > 0 && string(raw) != "null" {
		return TextEvent{Ended: true}, true
	}
	if attachPresent(inner[f.Tool]) {
		return TextEvent{Boundary: true, Progress: f.Progress.tool(inner[f.Tool], ToolStarted)}, true
	}
	if attachPresent(inner[f.Partial]) {
		return TextEvent{Boundary: true, Progress: f.Progress.tool(inner[f.Partial], ToolPartial)}, true
	}
	if p := f.Progress; p.Completed != "" {
		switch {
		case attachPresent(inner[p.Completed]):
			progress := p.tool(inner[p.Completed], ToolCompleted)
			return TextEvent{Progress: progress}, progress != nil
		case attachPresent(inner[p.Thinking]):
			return TextEvent{Progress: &Progress{Kind: ThinkingStarted}}, true
		case attachPresent(inner[p.Thought]):
			return TextEvent{Progress: &Progress{Kind: ThinkingCompleted}}, true
		case attachPresent(inner[p.SummaryStarted]):
			return TextEvent{Progress: &Progress{Kind: SummaryStarted}}, true
		case attachPresent(inner[p.SummaryCompleted]):
			return TextEvent{Progress: &Progress{Kind: SummaryCompleted}}, true
		case attachPresent(inner[p.StepCompleted]):
			return TextEvent{Progress: &Progress{Kind: StepCompleted}}, true
		}
	}
	delta, ok := inner[f.Delta]
	if !ok {
		return TextEvent{}, false
	}
	var body map[string]json.RawMessage
	if json.Unmarshal(delta, &body) != nil {
		return TextEvent{}, false
	}
	raw, ok := body[f.Text]
	if !ok {
		return TextEvent{}, false
	}
	var text string
	if json.Unmarshal(raw, &text) != nil || text == "" {
		return TextEvent{}, false
	}
	ev := TextEvent{Text: text}
	if len(text) > maxDelta {
		cut := maxDelta
		for cut > 0 && text[cut]&0xC0 == 0x80 {
			cut--
		}
		ev.Text = text[:cut]
		ev.Truncated = true
	}
	return ev, true
}

// attachPresent reports a boundary key that is there. null is absent.
// The value is not decoded.
func attachPresent(raw json.RawMessage) bool {
	return len(raw) > 0 && string(raw) != "null"
}

// decodeSettled reads the settled object when the profile names it.
// An empty Failure, or a frame that is not an object, leaves Settled nil.
// Code fields are cut short. Title and detail are cut to a head the
// classifier can match; they are not logged.
func (c *Client) decodeSettled(raw json.RawMessage) *TurnSettled {
	names := c.cfg.Profile.Attach.Failure
	if names.Outcome == "" {
		return nil
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil {
		return nil
	}
	st := &TurnSettled{
		Turn:    progressID(obj[names.Turn]),
		Outcome: clipASCII(settledText(obj[names.Outcome]), 80),
	}
	eraw := obj[names.Error]
	if !attachPresent(eraw) {
		return st
	}
	var errObj map[string]json.RawMessage
	if json.Unmarshal(eraw, &errObj) != nil {
		return st
	}
	st.Err = &TurnError{
		Kind:        clipASCII(settledText(errObj[names.Kind]), 64),
		Action:      clipASCII(settledText(errObj[names.Action]), 64),
		ConnectCode: clipASCII(settledText(errObj[names.Connect]), 64),
		Retryable:   settledBool(errObj[names.Retryable]),
		Title:       clipRunes(settledText(errObj[names.Title]), 1024),
		Detail:      clipRunes(settledText(errObj[names.Detail]), 1024),
	}
	return st
}

func settledText(raw json.RawMessage) string {
	s, ok := jsonText(raw)
	if !ok {
		return ""
	}
	return s
}

func settledBool(raw json.RawMessage) bool {
	var v bool
	return json.Unmarshal(raw, &v) == nil && v
}

func clipASCII(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func clipRunes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && s[cut]&0xC0 == 0x80 {
		cut--
	}
	return s[:cut]
}

// reSketchKey is a protobuf JSON name. Anything else is left out of a sketch.
var reSketchKey = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,40}$`)

// keySketch names the keys of one frame, and one level under an object,
// so a stream that carries no text can be told apart from an empty one.
// Values are not read.
func keySketch(msg []byte) string {
	if len(msg) == 0 || msg[0] != '{' {
		return "not-object"
	}
	var frame map[string]json.RawMessage
	if json.Unmarshal(msg, &frame) != nil {
		return "not-json"
	}
	keys := make([]string, 0, len(frame))
	for k := range frame {
		if reSketchKey.MatchString(k) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var b strings.Builder
	for i, k := range keys {
		if b.Len() > 160 {
			break
		}
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(k)
		raw := bytes.TrimSpace(frame[k])
		if len(raw) == 0 || raw[0] != '{' {
			continue
		}
		var inner map[string]json.RawMessage
		if json.Unmarshal(raw, &inner) != nil || len(inner) == 0 || len(inner) > 8 {
			continue
		}
		ik := make([]string, 0, len(inner))
		for name := range inner {
			if reSketchKey.MatchString(name) {
				ik = append(ik, name)
			}
		}
		sort.Strings(ik)
		if len(ik) == 0 {
			continue
		}
		b.WriteByte('{')
		for j, name := range ik {
			if j > 0 {
				b.WriteByte(',')
			}
			b.WriteString(name)
		}
		b.WriteByte('}')
	}
	if b.Len() == 0 {
		return "no-keys"
	}
	return b.String()
}

// stream sends one enveloped message and reads the first message back,
// then drops the stream. A first message over maxFrame is not read.
func (c *Client) stream(ctx context.Context, cc *http.ClientConn, m Method, body []byte, out any) (int, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	env := make([]byte, 5, 5+len(body))
	binary.BigEndian.PutUint32(env[1:], uint32(len(body)))
	resp, err := c.post(ctx, cc, c.path[m.id], "application/connect+json", append(env, body...))
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, c.daemonError(m, resp)
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/connect+json") {
		return resp.StatusCode, fmt.Errorf("%w: %s content type", ErrDecode, c.name(m))
	}
	var hdr [5]byte
	if _, err := io.ReadFull(resp.Body, hdr[:]); err != nil {
		return resp.StatusCode, transportErr(ctx)
	}
	n := binary.BigEndian.Uint32(hdr[1:])
	if hdr[0]&flagCompressed != 0 {
		return resp.StatusCode, fmt.Errorf("%w: %s compressed frame", ErrDecode, c.name(m))
	}
	if n > maxFrame {
		if hdr[0]&flagEndStream != 0 {
			return resp.StatusCode, fmt.Errorf("%w: %s end of stream", ErrTooLarge, c.name(m))
		}
		return resp.StatusCode, ErrSnapshotTooLarge
	}
	msg := make([]byte, n)
	if _, err := io.ReadFull(resp.Body, msg); err != nil {
		return resp.StatusCode, transportErr(ctx)
	}
	if hdr[0]&flagEndStream != 0 {
		var end struct {
			Error *struct {
				Code json.RawMessage `json:"code"`
			} `json:"error"`
		}
		if json.Unmarshal(msg, &end) == nil && end.Error != nil {
			s, _ := jsonText(end.Error.Code)
			return resp.StatusCode, &Error{Method: c.name(m), Status: resp.StatusCode, Code: cleanCode(s)}
		}
		return resp.StatusCode, fmt.Errorf("%w: %s ended without a message", ErrDecode, c.name(m))
	}
	if out != nil && json.Unmarshal(msg, out) != nil {
		return resp.StatusCode, fmt.Errorf("%w: %s", ErrDecode, c.name(m))
	}
	return resp.StatusCode, nil
}

type sessionKey struct{}

// WithSession names the session a call is about, for the log line.
func WithSession(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, sessionKey{}, id)
}

type settledReadKey struct{}

// WithSettledRead marks Follow as the short attach that reads the settled
// snapshot. The request omits a stored event cursor, which would resume
// past that snapshot.
func WithSettledRead(ctx context.Context) context.Context {
	return context.WithValue(ctx, settledReadKey{}, true)
}

func settledRead(ctx context.Context) bool {
	on, _ := ctx.Value(settledReadKey{}).(bool)
	return on
}

type cursorLearnKey struct{}

// WithCursorLearn marks Follow as the short attach that learns a session's
// event id. Once a frame has carried one, the caller closing that attach
// (its timeout or cancel) ends the call successfully. A transport failure
// while the context is still live is still an error.
func WithCursorLearn(ctx context.Context) context.Context {
	return context.WithValue(ctx, cursorLearnKey{}, true)
}

func cursorLearn(ctx context.Context) bool {
	on, _ := ctx.Value(cursorLearnKey{}).(bool)
	return on
}

// learnStopped reports that this short attach already stored an event id
// and the caller has closed it. That cancel is the end of the learn.
func (c *Client) learnStopped(ctx context.Context, sessionID string) bool {
	return ctx.Err() != nil && cursorLearn(ctx) && c.HasEventCursor(sessionID)
}

type followReadyKey struct{}

// WithFollowReady asks Follow to close ready once the stream response has
// started. ready is closed at most once. A nil ready is ignored.
func WithFollowReady(ctx context.Context, ready chan struct{}) context.Context {
	if ready == nil {
		return ctx
	}
	return context.WithValue(ctx, followReadyKey{}, ready)
}

func noteFollowReady(ctx context.Context) {
	ch, _ := ctx.Value(followReadyKey{}).(chan struct{})
	if ch == nil {
		return
	}
	select {
	case <-ch:
	default:
		close(ch)
	}
}

// logCall writes the one line a call gets: method, session, status or
// code, duration. Never a body.
func (c *Client) logCall(ctx context.Context, m Method, status int, err error, took time.Duration) {
	attrs := []any{"method", c.name(m)}
	if id, ok := ctx.Value(sessionKey{}).(string); ok {
		if !reID.MatchString(id) {
			id = "invalid"
		}
		attrs = append(attrs, "session", id)
	}
	if status != 0 {
		attrs = append(attrs, "status", status)
	}
	var de *Error
	if errors.As(err, &de) && de.Code != "" {
		attrs = append(attrs, "code", de.Code)
	}
	attrs = append(attrs, "ms", took.Milliseconds())
	switch {
	case err == nil:
		c.log.Debug("molten daemon call", attrs...)
	case Reason(err) != "" || errors.Is(err, ErrSnapshotTooLarge):
		// connection failures are logged once per change by conn
		c.log.Debug("molten daemon call", append(attrs, "err", class(err))...)
	default:
		c.log.Warn("molten daemon call failed", append(attrs, "err", class(err))...)
	}
}

// noteConn logs the connection state when its reason changes, so a daemon
// that stays down does not fill the log.
func (c *Client) noteConn(err error) {
	r := Reason(err)
	if err != nil && r == "" {
		r = class(err)
	}
	if r == c.lastReason {
		return
	}
	switch {
	case r == "":
		c.log.Info("molten daemon connected")
	case r == "daemon-missing":
		c.log.Debug("molten daemon unavailable", "reason", r)
	default:
		c.log.Warn("molten daemon unavailable", "reason", r)
	}
	c.lastReason = r
}
