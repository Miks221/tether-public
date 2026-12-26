// Package rpctest is a fake agent-host daemon for tests: a private
// temporary root with the daemon's records and its socket (a named pipe on
// Windows), serving Connect-JSON over cleartext HTTP/2. It answers the
// thirteen methods of rpc.Method from configurable handlers, records every
// call, and fails the test on any other path, so every test that runs
// through it also guards the method allowlist.
package rpctest

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/molten/rpc"
)

// Version is the Cursor version the fake daemon says started it.
const Version = "0.0.0-rpctest"

// Profile is a synthetic profile: none of its names are a real daemon's.
// "Shutdown" and "Forbidden" are in its table but not mapped, standing in
// for the methods tether must never call.
func Profile() rpc.Profile {
	return rpc.Profile{
		Service: "fake.daemon.v1.FakeHostService",
		Methods: map[rpc.Method]string{
			rpc.GetDaemonInfo():            "Hello",
			rpc.ListSessions():             "Sessions",
			rpc.SendMessage():              "Post",
			rpc.InterruptTurn():            "Halt",
			rpc.CancelQueuedTurn():         "Unqueue",
			rpc.WatchSessionInteractions(): "Watch",
			rpc.RespondToInteraction():     "Answer",
			rpc.CreateSession():            "Open",
			rpc.ListModels():               "Catalog",
			rpc.SendAction():               "Steer",
			rpc.PushPermissions():          "Permit",
			rpc.SetSessionTitle():          "Retitle",
			rpc.AttachSession():            "Follow",
		},
		Table:      []string{"Hello", "Sessions", "Post", "Halt", "Unqueue", "Watch", "Answer", "Open", "Catalog", "Steer", "Permit", "Retitle", "Follow", "Shutdown", "Forbidden"},
		Socket:     "fake.sock",
		InfoFile:   "fake.json",
		PIDFile:    "fake.pid",
		PipePrefix: "fake-daemon-",
		Info:       rpc.InfoFields{PID: "procId", Start: "startedAt", Version: "appVersion"},
		Handshake: rpc.Handshake{
			RevisionField: "wantRevision", LocalLoopField: "wantLoop", Revision: "7", LocalLoop: false,
			RespRevision: "revision", RespPID: "procId", RespLocalLoop: "loop",
		},
		Interrupt: rpc.InterruptFields{Session: "sid", Turn: "tid", InitiatedBy: "who", UserStop: "HALT_BY_USER"},
		Action: rpc.ActionFields{
			Session: "sid", Action: "act", User: "userAct", Message: "msg",
			Text: "body", MessageID: "mid", Delivery: "how", Now: "NOW_SYNTH", Steered: "STEERED_SYNTH",
			Replace: "replaceId", Requested: "model", Options: "opts",
			OmitFiles: "omitFiles", HostHooks: "hostHooks",
		},
		Permit: rpc.PermitFields{
			Session: "sid", Client: "cid", Permissions: "perms",
			Allow: "allow", Deny: "deny", Approval: "mode", ReadBoundary: "bound",
			UserPolicy: "userPol", PolicyType: "kind", TeamPolicy: "teamPol",
			Network: "net", NetDefault: "netDef", ExtraReads: "extra", OverrideReads: "over",
			Ask: "ASK", Unrestricted: "OPEN", InsecureNone: "NONE", WorkspaceReadWrite: "RW",
			BoundaryWorkspace: "WS", TeamBoundary: "TEAM_WS", NetDeny: "DENY",
			NoneTool: "Mcp(none:none)", ComputerDeny: []string{"Mcp(cu:*)"},
			PendingAllow: "pending.invalid", Accepted: "ok",
		},
		Title: rpc.TitleFields{Session: "sid", Title: "name"},
		Attach: rpc.AttachFields{
			Session: "sid", Update: "update", Delta: "delta", Text: "text", Ended: "ended", Settled: "settled",
			Tool: "tool", Partial: "partial",
		},
		Created: "sid",
	}
}

// startLayout is how the daemon writes its start: UTC, whole seconds, the
// day of the month unpadded.
const startLayout = "Mon Jan 2 15:04:05 2006"

// Call is one request the daemon received.
type Call struct {
	Method      rpc.Method
	Name        string // the profile's name for it
	ContentType string
	Protocol    string // Connect-Protocol-Version
	Body        []byte // the JSON message (unwrapped from its envelope on streams)
	Raw         []byte // the request body as received
	// Ctx is the request context. It ends when the client closes the stream.
	Ctx context.Context
}

// Reply is how the daemon answers one call.
type Reply struct {
	// Body is the answer message: JSON-encoded unless it is []byte or
	// json.RawMessage. nil is {}.
	Body any
	// Code makes the answer a Connect error: a non-200 status for unary
	// calls, an end-stream error for streams.
	Code string
	// Message is the Connect error's message.
	Message string
	// Status overrides the HTTP status.
	Status int
	// Location is sent as a header (for redirects).
	Location string
	// ContentType overrides the answer's Content-Type.
	ContentType string
	// Delay holds the answer back (until the client gives up).
	Delay time.Duration
	// Drop closes the connection instead of answering.
	Drop bool
	// Frames are the stream's messages; nil sends Body as the only one.
	Frames []any
	// FrameLen announces a first stream frame of this many bytes and then
	// sends nothing more.
	FrameLen int
	// Hold writes Frames and then keeps the stream open until the request
	// ends, so another call can run on the same connection.
	Hold bool
	// Bare writes Frames and then closes the body with no end frame.
	Bare bool
}

// Info is what the daemon's records say.
type Info struct {
	PID int
	// Start is written in UTC cut to the second, in both files.
	Start   time.Time
	Version string
	// PIDText overrides the pid file's content.
	PIDText string
}

// Daemon is a running fake daemon.
type Daemon struct {
	t       testing.TB
	Profile rpc.Profile
	Root    string

	mu       sync.Mutex
	paths    map[string]rpc.Method
	handlers map[rpc.Method]func(Call) Reply
	calls    []Call
	conns    int
	info     Info
	ln       net.Listener
	srv      *http.Server
	live     map[net.Conn]struct{}
	pipe     string
}

// New starts a fake daemon for profile p (Profile() if p is nil) whose
// records name this test process, so the real peer checks pass.
func New(t testing.TB, p *rpc.Profile) *Daemon {
	t.Helper()
	prof := Profile()
	if p != nil {
		prof = *p
	}
	root := tempRoot(t)
	start, err := rpc.ProcessStart(os.Getpid())
	if err != nil {
		t.Fatalf("rpctest: own process start: %v", err)
	}
	d := &Daemon{
		t:        t,
		Profile:  prof,
		Root:     root,
		paths:    map[string]rpc.Method{},
		handlers: map[rpc.Method]func(Call) Reply{},
		info:     Info{PID: os.Getpid(), Start: start.UTC().Truncate(time.Second), Version: Version},
		live:     map[net.Conn]struct{}{},
	}
	for m, name := range prof.Methods {
		d.paths["/"+prof.Service+"/"+name] = m
	}
	d.writeInfo()
	d.listen()
	t.Cleanup(d.Stop)
	return d
}

// Config is a client config for this daemon.
func (d *Daemon) Config() rpc.Config {
	return rpc.Config{Profile: d.Profile, Root: d.Root, Pipe: d.pipe, Version: Version}
}

// On sets the handler for m.
func (d *Daemon) On(m rpc.Method, fn func(Call) Reply) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.handlers[m] = fn
}

// Calls returns every call so far.
func (d *Daemon) Calls() []Call {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]Call(nil), d.calls...)
}

// CallsTo returns the calls to m.
func (d *Daemon) CallsTo(m rpc.Method) []Call {
	var out []Call
	for _, c := range d.Calls() {
		if c.Method == m {
			out = append(out, c)
		}
	}
	return out
}

// Conns is how many connections the daemon has accepted.
func (d *Daemon) Conns() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.conns
}

// SetInfo changes the records and rewrites them.
func (d *Daemon) SetInfo(fn func(*Info)) {
	d.mu.Lock()
	fn(&d.info)
	d.mu.Unlock()
	d.writeInfo()
}

// Info returns what the records say now.
func (d *Daemon) Info() Info {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.info
}

// Restart drops every connection and listens again at the same place, as a
// restarted daemon would.
func (d *Daemon) Restart() {
	d.Stop()
	d.listen()
}

// Stop closes the listener and every connection.
func (d *Daemon) Stop() {
	d.mu.Lock()
	srv, ln := d.srv, d.ln
	d.srv, d.ln = nil, nil
	for c := range d.live {
		c.Close()
	}
	d.mu.Unlock()
	if srv != nil {
		srv.Close()
	}
	if ln != nil {
		ln.Close()
	}
}

func (d *Daemon) writeInfo() {
	d.mu.Lock()
	in := d.info
	d.mu.Unlock()
	start := in.Start.UTC().Format(startLayout)
	rec := map[string]any{
		d.Profile.Info.PID:     in.PID,
		d.Profile.Info.Start:   start,
		d.Profile.Info.Version: in.Version,
	}
	raw, _ := json.Marshal(rec)
	pid := in.PIDText
	if pid == "" {
		pid = strconv.Itoa(in.PID) + " " + start
	}
	for name, body := range map[string][]byte{d.Profile.InfoFile: raw, d.Profile.PIDFile: []byte(pid)} {
		path := filepath.Join(d.Root, name)
		if fi, err := os.Lstat(path); err == nil && !fi.Mode().IsRegular() {
			continue // a test replaced it on purpose
		}
		if err := os.WriteFile(path, body, 0o600); err != nil {
			d.t.Fatalf("rpctest: %v", err)
		}
	}
}

type connKey struct{}

func (d *Daemon) listen() {
	ln, err := d.listener()
	if err != nil {
		d.t.Fatalf("rpctest: listen: %v", err)
	}
	srv := &http.Server{
		Handler:     d,
		ConnContext: func(ctx context.Context, c net.Conn) context.Context { return context.WithValue(ctx, connKey{}, c) },
		ConnState: func(c net.Conn, s http.ConnState) {
			d.mu.Lock()
			defer d.mu.Unlock()
			switch s {
			case http.StateNew:
				d.conns++
				d.live[c] = struct{}{}
			case http.StateClosed, http.StateHijacked:
				delete(d.live, c)
			}
		},
		ReadHeaderTimeout: 10 * time.Second,
	}
	srv.Protocols = new(http.Protocols)
	srv.Protocols.SetUnencryptedHTTP2(true)
	d.mu.Lock()
	d.ln, d.srv = ln, srv
	d.mu.Unlock()
	go srv.Serve(ln)
}

func (d *Daemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	m, ok := d.paths[r.URL.Path]
	d.mu.Unlock()
	if !ok || r.Method != http.MethodPost {
		// t.Fatalf cannot run on a handler goroutine; Errorf fails the test
		// just the same.
		d.t.Errorf("rpctest: request outside the thirteen methods: %s %s", r.Method, r.URL.Path)
		http.Error(w, "", http.StatusNotFound)
		return
	}
	stream := m == rpc.WatchSessionInteractions() || m == rpc.AttachSession()
	var raw []byte
	var err error
	if stream {
		// One frame, then leave the body open. A follow keeps its request
		// stream open so the handler is not aborted; reading to EOF would wait
		// until that follow returns.
		raw, err = readOneEnvelope(r.Body)
	} else {
		raw, err = io.ReadAll(io.LimitReader(r.Body, 1<<20))
	}
	if err != nil {
		return
	}
	body := raw
	if stream {
		body = unwrap(raw)
	}
	call := Call{Method: m, Name: d.Profile.Methods[m], ContentType: r.Header.Get("Content-Type"),
		Protocol: r.Header.Get("Connect-Protocol-Version"), Body: body, Raw: raw, Ctx: r.Context()}
	d.mu.Lock()
	d.calls = append(d.calls, call)
	fn := d.handlers[m]
	d.mu.Unlock()
	var rep Reply
	switch {
	case fn != nil:
		rep = fn(call)
	case m == rpc.GetDaemonInfo():
		rep = d.hello()
	case m == rpc.PushPermissions():
		name := d.Profile.Permit.Accepted
		rep = Reply{Body: map[string]any{name: true}}
	}
	if rep.Delay > 0 {
		select {
		case <-time.After(rep.Delay):
		case <-r.Context().Done():
			return
		}
	}
	if rep.Drop {
		if c, ok := r.Context().Value(connKey{}).(net.Conn); ok {
			c.Close()
		}
		return
	}
	if rep.Location != "" {
		w.Header().Set("Location", rep.Location)
	}
	if stream {
		d.serveStream(w, r, rep)
		return
	}
	status := rep.Status
	if rep.Code != "" {
		if status == 0 {
			status = http.StatusBadRequest
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(map[string]string{"code": rep.Code, "message": rep.message()})
		return
	}
	if status == 0 {
		status = http.StatusOK
	}
	w.Header().Set("Content-Type", rep.contentType("application/json"))
	w.WriteHeader(status)
	w.Write(encode(rep.Body))
}

// hello is the default daemon-info answer: the profile's revision and local
// loop, and the recorded pid.
func (d *Daemon) hello() Reply {
	h := d.Profile.Handshake
	ans := map[string]any{h.RespRevision: h.Revision, h.RespPID: d.Info().PID}
	if h.RespLocalLoop != "" {
		ans[h.RespLocalLoop] = h.LocalLoop
	}
	return Reply{Body: ans}
}

func (d *Daemon) serveStream(w http.ResponseWriter, r *http.Request, rep Reply) {
	w.Header().Set("Content-Type", rep.contentType("application/connect+json"))
	w.WriteHeader(http.StatusOK)
	fl, _ := w.(http.Flusher)
	if rep.FrameLen > 0 {
		var hdr [5]byte
		binary.BigEndian.PutUint32(hdr[1:], uint32(rep.FrameLen))
		w.Write(hdr[:])
		if fl != nil {
			fl.Flush()
		}
		<-r.Context().Done()
		return
	}
	frames := rep.Frames
	if frames == nil && rep.Code == "" {
		frames = []any{rep.Body}
	}
	for _, f := range frames {
		w.Write(Envelope(0, encode(f)))
	}
	if fl != nil {
		fl.Flush()
	}
	if rep.Hold {
		<-r.Context().Done()
		return
	}
	if rep.Bare {
		return
	}
	end := map[string]any{}
	if rep.Code != "" {
		end["error"] = map[string]string{"code": rep.Code, "message": rep.message()}
	}
	raw, _ := json.Marshal(end)
	w.Write(Envelope(2, raw))
	if fl != nil {
		fl.Flush()
	}
}

// Connections is how many connections are open now.
func (d *Daemon) Connections() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.live)
}

func (r Reply) contentType(def string) string {
	if r.ContentType == "" {
		return def
	}
	return r.ContentType
}

func (r Reply) message() string {
	if r.Message == "" {
		return "rpctest error"
	}
	return r.Message
}

// Envelope frames msg the way Connect streams do: one flag byte, a
// big-endian length, the message.
func Envelope(flags byte, msg []byte) []byte {
	out := make([]byte, 5, 5+len(msg))
	out[0] = flags
	binary.BigEndian.PutUint32(out[1:], uint32(len(msg)))
	return append(out, msg...)
}

// readOneEnvelope reads one Connect frame and leaves the rest of the body.
func readOneEnvelope(r io.Reader) ([]byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(hdr[1:])
	if n > 1<<20 {
		return nil, fmt.Errorf("rpctest: frame %d", n)
	}
	msg := make([]byte, 5+n)
	copy(msg, hdr[:])
	if _, err := io.ReadFull(r, msg[5:]); err != nil {
		return nil, err
	}
	return msg, nil
}

func unwrap(b []byte) []byte {
	if len(b) < 5 || int(binary.BigEndian.Uint32(b[1:5])) != len(b)-5 {
		return b
	}
	return b[5:]
}

func encode(v any) []byte {
	switch b := v.(type) {
	case nil:
		return []byte("{}")
	case []byte:
		return b
	case json.RawMessage:
		return b
	}
	raw, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("rpctest: %v", err))
	}
	return bytes.TrimSpace(raw)
}
