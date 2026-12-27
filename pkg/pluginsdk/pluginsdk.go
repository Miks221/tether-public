// Package pluginsdk is the stdio JSON-RPC loop a Go plugin uses to talk to
// tether. It has no dependencies beyond the standard library. A plugin in
// another language can speak the same newline-delimited JSON-RPC 2.0.
//
// To receive live state, declare this in plugin.toml alongside the usual
// id, name, version and platform-specific [exec] table:
//
//	mode = "service"
//	permissions = ["cursor.activity"]
//	[requires]
//	capabilities = ["cursor.activity.live", "cursor.activity.tools", "cursor.activity.thinking"]
//
// Register Plugin.OnActivity before Run. The wire method is cursor.activity
// (notification, no id). Omitting tools or thinking maps that detail to
// working. Availability depends on the real event source, not the plugin.
//
// Separately, cursor.patch grants a service permission to request the host
// features cursor.model.shortcode and cursor.model.chip (includes shortcode).
// Both respect the bridge and extension switches. The host owns signing and
// rollback; the manifest cannot specify a certificate or signing command.
package pluginsdk

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"sync"
	"time"
)

const maxLine = 1 << 20

// Handler runs one action. Args is the object tether checked against the
// manifest; numbers arrive as float64. Host is how the action calls back.
type Handler func(ctx context.Context, call Call) (any, error)

// Call is one invoke.
type Call struct {
	Args   map[string]any
	Remote bool
	Device string
	Host   *Host
}

// TransformFile is one file in patch.transform. Stage A does not send it;
// the registration is here so a service plugin can own the callback.
type TransformFile struct {
	Path string `json:"path"`
	In   string `json:"in"`
	Out  string `json:"out"`
}

// TransformFunc rewrites the files of one patch unit in place.
type TransformFunc func(ctx context.Context, files []TransformFile) error

// Result is the shape tether's clients know how to render.
type Result struct {
	Message string           `json:"message,omitempty"`
	Fields  map[string]any   `json:"fields,omitempty"`
	Rows    []map[string]any `json:"rows,omitempty"`
	Columns []string         `json:"columns,omitempty"`
}

// Message is a result that is only a sentence.
func Message(text string) Result { return Result{Message: text} }

// Fields is a sentence plus a small map of values.
func Fields(text string, fields map[string]any) Result {
	return Result{Message: text, Fields: fields}
}

// Table is a result the client can render as rows.
func Table(columns []string, rows []map[string]any) Result {
	return Result{Columns: columns, Rows: rows}
}

// CursorInfo is what cursor.info returns. It has no token.
type CursorInfo struct {
	InstallDir string         `json:"install_dir"`
	Version    string         `json:"version"`
	Running    bool           `json:"running"`
	StateDB    string         `json:"state_db"`
	Account    *CursorAccount `json:"account,omitempty"`
}

// CursorAccount is the desktop sign-in reported by cursor.info.
type CursorAccount struct {
	Sub   string `json:"sub"`
	Email string `json:"email"`
}

// Session is the sign-in cursor.session.apply asks the host to switch to.
type Session struct {
	AccessToken  string   `json:"access_token"`
	RefreshToken string   `json:"refresh_token"`
	Email        string   `json:"email,omitempty"`
	Targets      []string `json:"targets,omitempty"`
}

// TargetResult is one store's outcome from cursor.session.apply.
type TargetResult struct {
	Target string `json:"target"`
	Action string `json:"action"`
	Method string `json:"method,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// Plugin is a set of action handlers served over stdin and stdout.
type Plugin struct {
	mu       sync.Mutex
	handlers map[string]Handler
	units    map[string]TransformFunc
	after    func(context.Context)
	activity func(context.Context, Activity)
	retry    func(CodexFailure) time.Duration
}

type CodexFailure struct {
	Kind         string `json:"kind"`
	Attempt      int    `json:"attempt"`
	RetryAfterMS int64  `json:"retry_after_ms"`
}

func (p *Plugin) OnCodexFailure(fn func(CodexFailure) time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.retry = fn
}

// Activity is a transient state replacement, not an audit log. Sequence
// increases during one node run; slow subscribers may see gaps. Idle clears
// a conversation. No replies, paths, arguments or summaries are included.
type Activity struct {
	Conversation string `json:"conversation"`
	Sequence     uint64 `json:"sequence"`
	Kind         string `json:"kind"`
	Tool         string `json:"tool,omitempty"`
}

// OnActivity registers a serial callback before Run. It should return
// promptly and observe cancellation. No request or reply is required.
func (p *Plugin) OnActivity(fn func(context.Context, Activity)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.activity = fn
}

// New returns an empty plugin.
func New() *Plugin {
	return &Plugin{handlers: map[string]Handler{}, units: map[string]TransformFunc{}}
}

// Handle registers an action. The name must be the one in plugin.toml.
// Registering the same name again replaces the handler.
func (p *Plugin) Handle(action string, fn Handler) {
	p.mu.Lock()
	p.handlers[action] = fn
	p.mu.Unlock()
}

// Transform registers the callback for one patch unit.
func (p *Plugin) Transform(unit string, fn TransformFunc) {
	p.mu.Lock()
	p.units[unit] = fn
	p.mu.Unlock()
}

// AfterInitialize runs after the handshake reply is written. A test plugin
// uses it to exit immediately so the supervisor can observe a crash loop.
func (p *Plugin) AfterInitialize(fn func(context.Context)) {
	p.mu.Lock()
	p.after = fn
	p.mu.Unlock()
}

// Run serves os.Stdin and os.Stdout until shutdown or the pipes close.
func (p *Plugin) Run() error { return p.RunIO(os.Stdin, os.Stdout) }

// RunIO is Run against the given streams.
func (p *Plugin) RunIO(in io.Reader, out io.Writer) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &loop{
		out: out, pending: map[int64]chan rpcResult{},
		ctx: ctx, cancel: cancel, plugin: p,
	}
	s.host = &Host{call: s.call}
	br := bufio.NewReaderSize(in, 64<<10)
	var wg sync.WaitGroup
	p.mu.Lock()
	onActivity := p.activity
	p.mu.Unlock()
	var notifications chan Activity
	if onActivity != nil {
		notifications = make(chan Activity, 64)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case a := <-notifications:
					func() {
						defer func() { _ = recover() }()
						onActivity(ctx, a)
					}()
				}
			}
		}()
	}
	for {
		line, err := readLine(br, maxLine)
		if err != nil {
			cancel()
			wg.Wait()
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe) {
				return nil
			}
			return err
		}
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var msg rpcMessage
		if json.Unmarshal(line, &msg) != nil || msg.JSONRPC != "2.0" {
			s.reply(msg.ID, nil, errors.New("invalid request"))
			continue
		}
		if msg.Method == "" {
			s.deliver(msg)
			continue
		}
		switch msg.Method {
		case "codex.failure":
			var failure CodexFailure
			p.mu.Lock()
			handler := p.retry
			p.mu.Unlock()
			if handler == nil || json.Unmarshal(msg.Params, &failure) != nil || failure.Attempt < 1 {
				s.reply(msg.ID, nil, errors.New("invalid codex.failure"))
				continue
			}
			s.reply(msg.ID, handler(failure).Milliseconds(), nil)
		case "cursor.activity":
			if notifications == nil || len(msg.ID) != 0 {
				continue
			}
			var a Activity
			if json.Unmarshal(msg.Params, &a) != nil || a.Conversation == "" || a.Sequence == 0 || a.Kind == "" {
				continue
			}
			select {
			case notifications <- a:
			default:
				// Never block replies to the plugin's own pending host calls.
				select {
				case <-notifications:
				default:
				}
				notifications <- a
			}
		case "initialize":
			if err := s.initialize(msg); err != nil {
				return err
			}
		case "shutdown":
			s.reply(msg.ID, map[string]any{}, nil)
			cancel()
			wg.Wait()
			return nil
		case "invoke":
			wg.Add(1)
			go func(id json.RawMessage, params json.RawMessage) {
				defer wg.Done()
				s.invoke(ctx, id, params)
			}(append([]byte{}, msg.ID...), append([]byte{}, msg.Params...))
		case "patch.transform":
			wg.Add(1)
			go func(id json.RawMessage, params json.RawMessage) {
				defer wg.Done()
				s.transform(ctx, id, params)
			}(append([]byte{}, msg.ID...), append([]byte{}, msg.Params...))
		default:
			s.reply(msg.ID, nil, errors.New("method not found"))
		}
	}
}

func (p *Plugin) actionNames() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, 0, len(p.handlers))
	for name := range p.handlers {
		out = append(out, name)
	}
	sortStrings(out)
	return out
}

// Host is the plugin's client for tether's methods.
type Host struct {
	call func(ctx context.Context, method string, params any) (json.RawMessage, error)
}

// Log asks the host to record a line. The host truncates it and drops
// sensitive field names; this method does not write the line itself.
func (h *Host) Log(ctx context.Context, level, msg string, fields map[string]any) error {
	params := map[string]any{"level": level, "msg": msg}
	if fields != nil {
		params["fields"] = fields
	}
	_, err := h.call(ctx, "log", params)
	return err
}

// Emit sends an event the host broadcasts as plugin.event.
func (h *Host) Emit(ctx context.Context, typ string, data any) error {
	params := map[string]any{"type": typ}
	if data != nil {
		raw, err := json.Marshal(data)
		if err != nil {
			return err
		}
		params["data"] = json.RawMessage(raw)
	}
	_, err := h.call(ctx, "event.emit", params)
	return err
}

// CursorInfo reads the host's cursor.info snapshot.
func (h *Host) CursorInfo(ctx context.Context) (CursorInfo, error) {
	raw, err := h.call(ctx, "cursor.info", map[string]any{})
	if err != nil {
		return CursorInfo{}, err
	}
	var info CursorInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return CursorInfo{}, err
	}
	return info, nil
}

// SessionApply asks the host to switch Cursor's desktop and CLI sign-in.
func (h *Host) SessionApply(ctx context.Context, s Session) ([]TargetResult, error) {
	raw, err := h.call(ctx, "cursor.session.apply", s)
	if err != nil {
		return nil, err
	}
	var body struct {
		Targets []TargetResult `json:"targets"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, err
	}
	return body.Targets, nil
}

// AccountAdded is what account.add returns. It has no token.
type AccountAdded struct {
	ID    string `json:"id"`
	Email string `json:"email,omitempty"`
}

// AccountAdd asks the host to seal one structured sign-in into the pool.
// The host does not switch this computer and does not return a token.
func (h *Host) AccountAdd(ctx context.Context, app string, payload any) (AccountAdded, error) {
	raw, err := h.call(ctx, "account.add", map[string]any{"app": app, "payload": payload})
	if err != nil {
		return AccountAdded{}, err
	}
	var out AccountAdded
	if err := json.Unmarshal(raw, &out); err != nil {
		return AccountAdded{}, err
	}
	return out, nil
}

// PatchSetResult is what cursor.patch.set returns. Needs is empty when the
// call did not change what is on disk. Reason is set when the host refused.
type PatchSetResult struct {
	Unit    string `json:"unit"`
	Enabled bool   `json:"enabled"`
	Applied bool   `json:"applied"`
	Needs   string `json:"needs"`
	Reason  string `json:"reason,omitempty"`
}

// PatchUnitStatus is one unit in cursor.patch.status.
type PatchUnitStatus struct {
	Unit    string `json:"unit"`
	Enabled bool   `json:"enabled"`
	Applied bool   `json:"applied"`
	Needs   string `json:"needs"`
	Reason  string `json:"reason,omitempty"`
}

// PatchStatus is what cursor.patch.status returns for this plugin.
type PatchStatus struct {
	CursorVersion string            `json:"cursor_version"`
	Applied       bool              `json:"applied"`
	Units         []PatchUnitStatus `json:"units"`
}

// PatchSet asks the host to enable or disable one of this plugin's units.
// A refusal is a result with Reason set, not an error. An error means the
// host call itself failed.
func (h *Host) PatchSet(ctx context.Context, unit string, enabled bool) (PatchSetResult, error) {
	raw, err := h.call(ctx, "cursor.patch.set", map[string]any{"unit": unit, "enabled": enabled})
	if err != nil {
		return PatchSetResult{}, err
	}
	var res PatchSetResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return PatchSetResult{}, err
	}
	return res, nil
}

// PatchStatus asks the host for this plugin's patch units.
func (h *Host) PatchStatus(ctx context.Context) (PatchStatus, error) {
	raw, err := h.call(ctx, "cursor.patch.status", map[string]any{})
	if err != nil {
		return PatchStatus{}, err
	}
	var st PatchStatus
	if err := json.Unmarshal(raw, &st); err != nil {
		return PatchStatus{}, err
	}
	if st.Units == nil {
		st.Units = []PatchUnitStatus{}
	}
	return st, nil
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcResult struct {
	result json.RawMessage
	err    error
}

type loop struct {
	plugin  *Plugin
	host    *Host
	out     io.Writer
	writeMu sync.Mutex
	mu      sync.Mutex
	next    int64
	pending map[int64]chan rpcResult
	ctx     context.Context
	cancel  context.CancelFunc
}

func (s *loop) initialize(msg rpcMessage) error {
	var params struct {
		Protocol int `json:"protocol"`
	}
	if json.Unmarshal(msg.Params, &params) != nil || params.Protocol != 1 {
		s.reply(msg.ID, nil, errors.New("unsupported protocol"))
		return errors.New("unsupported protocol")
	}
	s.reply(msg.ID, map[string]any{"protocol": 1, "actions": s.plugin.actionNames()}, nil)
	s.plugin.mu.Lock()
	after := s.plugin.after
	s.plugin.mu.Unlock()
	if after != nil {
		after(s.ctx)
	}
	return nil
}

func (s *loop) invoke(ctx context.Context, id, params json.RawMessage) {
	var body struct {
		Action string         `json:"action"`
		Args   map[string]any `json:"args"`
		Caller struct {
			Remote bool   `json:"remote"`
			Device string `json:"device"`
		} `json:"caller"`
	}
	if json.Unmarshal(params, &body) != nil || body.Action == "" {
		s.reply(id, nil, errors.New("invoke takes action, args and caller"))
		return
	}
	s.plugin.mu.Lock()
	fn := s.plugin.handlers[body.Action]
	s.plugin.mu.Unlock()
	if fn == nil {
		s.reply(id, nil, errors.New("unknown action"))
		return
	}
	if body.Args == nil {
		body.Args = map[string]any{}
	}
	var result any
	var err error
	func() {
		defer func() {
			if rec := recover(); rec != nil {
				err = errors.New("plugin panic")
				result = nil
			}
		}()
		result, err = fn(ctx, Call{Args: body.Args, Remote: body.Caller.Remote, Device: body.Caller.Device, Host: s.host})
	}()
	s.reply(id, result, err)
}

func (s *loop) transform(ctx context.Context, id, params json.RawMessage) {
	var body struct {
		Unit  string          `json:"unit"`
		Files []TransformFile `json:"files"`
	}
	if json.Unmarshal(params, &body) != nil || body.Unit == "" {
		s.reply(id, nil, errors.New("patch.transform takes unit and files"))
		return
	}
	s.plugin.mu.Lock()
	fn := s.plugin.units[body.Unit]
	s.plugin.mu.Unlock()
	if fn == nil {
		s.reply(id, nil, errors.New("unknown patch unit"))
		return
	}
	err := fn(ctx, body.Files)
	if err != nil {
		s.reply(id, nil, err)
		return
	}
	s.reply(id, map[string]any{"ok": true}, nil)
}

func (s *loop) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	body, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.next++
	id := s.next
	ch := make(chan rpcResult, 1)
	s.pending[id] = ch
	s.mu.Unlock()
	req := map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": json.RawMessage(body)}
	if err := s.write(req); err != nil {
		s.mu.Lock()
		delete(s.pending, id)
		s.mu.Unlock()
		return nil, err
	}
	select {
	case <-ctx.Done():
		s.mu.Lock()
		delete(s.pending, id)
		s.mu.Unlock()
		return nil, ctx.Err()
	case <-s.ctx.Done():
		return nil, errors.New("plugin stopped")
	case res := <-ch:
		return res.result, res.err
	}
}

func (s *loop) deliver(msg rpcMessage) {
	var id int64
	if len(msg.ID) == 0 || json.Unmarshal(msg.ID, &id) != nil {
		return
	}
	s.mu.Lock()
	ch := s.pending[id]
	delete(s.pending, id)
	s.mu.Unlock()
	if ch == nil {
		return
	}
	res := rpcResult{result: msg.Result}
	if msg.Error != nil {
		res.err = errors.New(msg.Error.Message)
	}
	ch <- res
}

func (s *loop) reply(id json.RawMessage, result any, err error) {
	if len(id) == 0 || string(id) == "null" {
		return
	}
	msg := map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(id)}
	if err != nil {
		msg["error"] = map[string]any{"code": -32000, "message": err.Error()}
	} else {
		if result == nil {
			result = map[string]any{}
		}
		msg["result"] = result
	}
	_ = s.write(msg)
}

func (s *loop) write(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err = s.out.Write(append(b, '\n'))
	return err
}

func readLine(r *bufio.Reader, max int) ([]byte, error) {
	var buf []byte
	for {
		frag, err := r.ReadSlice('\n')
		buf = append(buf, frag...)
		payload := bytes.TrimSuffix(bytes.TrimSuffix(buf, []byte("\n")), []byte("\r"))
		if len(payload) > max {
			return nil, errors.New("line too long")
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil {
			if err == io.EOF && len(buf) == 0 {
				return nil, io.EOF
			}
			if err == io.EOF {
				return nil, io.ErrUnexpectedEOF
			}
			return nil, err
		}
		return payload, nil
	}
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
