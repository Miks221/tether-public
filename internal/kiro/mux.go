package kiro

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
)

const (
	muxReadLimit = 32 << 20
	initTimeout  = 10 * time.Second
	listPages    = 20
	// muxProtocol is the Agent Client Protocol version Agent Focus speaks.
	muxProtocol = 1
)

var (
	// ErrResolved: the approval or question was already answered (in Agent
	// Focus, or it expired).
	ErrResolved = errors.New("kiro: the request was already answered")
	// ErrUnsupported: the window speaks another protocol than this build knows.
	ErrUnsupported = errors.New("kiro: this Kiro speaks an agent protocol tether does not know; upgrade tether")
	ErrMuxClosed   = errors.New("kiro: the connection to the Kiro window closed")
)

// Endpoint is one Kiro window's AgentMuxServer as the bridge reports it.
// Token stays in memory: LogValue leaves it out.
type Endpoint struct {
	Port     int      `json:"port"`
	Token    string   `json:"token"`
	WindowID int      `json:"window_id"`
	Folders  []string `json:"folders"`
	Headless bool     `json:"headless"`
}

var tokenPattern = regexp.MustCompile(`^[0-9A-Za-z-]{16,128}$`)

// Valid: a port above the privileged range, a token of Kiro's form and at
// most 32 absolute folders.
func (e Endpoint) Valid() bool {
	return e.Port >= 1024 && e.Port <= 65535 && tokenPattern.MatchString(e.Token) && ValidFolders(e.Folders)
}

// ValidFolders: at most 32 absolute paths on one line each.
func ValidFolders(folders []string) bool {
	if len(folders) > 32 {
		return false
	}
	for _, f := range folders {
		if len(f) > 4096 || strings.ContainsAny(f, "\x00\r\n") || !filepath.IsAbs(f) {
			return false
		}
	}
	return true
}

func (e Endpoint) LogValue() slog.Value {
	return slog.GroupValue(slog.Int("port", e.Port), slog.Int("window", e.WindowID))
}

// RPCError is an error answer from the window.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *RPCError) Error() string { return fmt.Sprintf("kiro: %s (%d)", e.Message, e.Code) }

// Incoming is a notification from the window, or a request it sends every
// client (approvals, questions); observers never answer those directly.
type Incoming struct {
	Method  string
	Request bool
	Params  json.RawMessage
}

// Mux is an observer connection to one window's AgentMuxServer. Agent
// Focus is another client of the same server, so a turn tether starts
// shows there as it runs.
type Mux struct {
	ws    *websocket.Conn
	on    func(Incoming)
	image bool // the agent takes image content blocks (set by DialMux)

	mu      sync.Mutex
	next    int64
	pending map[int64]chan reply
	closed  bool
	done    chan struct{}
}

type reply struct {
	result json.RawMessage
	err    error
}

// DialMux connects to ep as an observer and runs the handshake. on is
// called on the connection's read loop, one message at a time: it must not
// wait on the Mux.
func DialMux(ctx context.Context, ep Endpoint, version string, on func(Incoming)) (*Mux, error) {
	if !ep.Valid() {
		return nil, errors.New("kiro: invalid endpoint")
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(ep.Port))
	u := fmt.Sprintf("ws://%s/?token=%s&role=observer", addr, url.QueryEscape(ep.Token)) // alloc: a format, not a token
	ws, _, err := websocket.Dial(ctx, u, &websocket.DialOptions{CompressionMode: websocket.CompressionDisabled, HTTPClient: loopbackClient(addr)})
	if err != nil {
		return nil, fmt.Errorf("kiro: connect to the window on port %d: %s", ep.Port, scrub(err, ep.Token))
	}
	ws.SetReadLimit(muxReadLimit)
	m := &Mux{ws: ws, on: on, pending: map[int64]chan reply{}, done: make(chan struct{})}
	go m.readLoop(ep.Token)
	ictx, cancel := context.WithTimeout(ctx, initTimeout)
	defer cancel()
	var init struct {
		ProtocolVersion   int `json:"protocolVersion"`
		AgentCapabilities struct {
			PromptCapabilities struct {
				Image bool `json:"image"`
			} `json:"promptCapabilities"`
		} `json:"agentCapabilities"`
	}
	params := map[string]any{"protocolVersion": muxProtocol, "capabilities": map[string]any{}, "clientInfo": map[string]string{"name": "tether", "version": version}}
	if err := m.Call(ictx, "initialize", params, &init); err != nil {
		m.Close()
		if unknownMethod(err) {
			return nil, ErrUnsupported
		}
		return nil, err
	}
	if init.ProtocolVersion != muxProtocol {
		m.Close()
		return nil, ErrUnsupported
	}
	m.image = init.AgentCapabilities.PromptCapabilities.Image
	return m, nil
}

// Image reports whether the window's agent said it takes pictures in a
// prompt (promptCapabilities.image); the mux hands every client the
// agent's own initialize answer.
func (m *Mux) Image() bool { return m.image }

// Picture is one image of a prompt: its type and bytes.
type Picture struct {
	Mime string
	Data []byte
}

// loopbackClient reaches addr and nothing else: no redirects, no proxy, and
// every connection dialled to addr whatever the request names.
func loopbackClient(addr string) *http.Client {
	return &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "tcp", addr)
			},
			DisableKeepAlives: true,
		},
	}
}

// scrub drops the URL (which carries the token) from a dial error.
func scrub(err error, token string) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return strings.ReplaceAll(err.Error(), token, "…")
}

func unknownMethod(err error) bool {
	var re *RPCError
	return errors.As(err, &re) && re.Code == -32601
}

func (m *Mux) readLoop(token string) {
	defer m.shut()
	for {
		_, data, err := m.ws.Read(context.Background())
		if err != nil {
			return
		}
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Result json.RawMessage `json:"result"`
			Error  *RPCError       `json:"error"`
		}
		if json.Unmarshal(data, &msg) != nil {
			continue
		}
		hasID := len(msg.ID) > 0 && string(msg.ID) != "null"
		if msg.Method != "" {
			if m.on != nil {
				m.on(Incoming{Method: msg.Method, Request: hasID, Params: msg.Params})
			}
			continue
		}
		var id int64
		if !hasID || json.Unmarshal(msg.ID, &id) != nil {
			continue
		}
		m.mu.Lock()
		ch := m.pending[id]
		delete(m.pending, id)
		m.mu.Unlock()
		if ch == nil {
			continue
		}
		r := reply{result: msg.Result}
		if msg.Error != nil {
			msg.Error.Message = strings.ReplaceAll(msg.Error.Message, token, "…")
			r.err = msg.Error
		}
		ch <- r
	}
}

func (m *Mux) shut() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.closed {
		m.closed = true
		close(m.done)
		m.ws.CloseNow()
	}
}

// Close ends the connection; calls in flight return ErrMuxClosed.
func (m *Mux) Close() { m.shut() }

// Done is closed once the connection has ended.
func (m *Mux) Done() <-chan struct{} { return m.done }

// Call sends one request and decodes its result into out (when not nil).
func (m *Mux) Call(ctx context.Context, method string, params, out any) error {
	ch := make(chan reply, 1)
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return ErrMuxClosed
	}
	m.next++
	id := m.next
	m.pending[id] = ch
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.pending, id)
		m.mu.Unlock()
	}()
	b, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if err != nil {
		return err
	}
	if err := m.ws.Write(ctx, websocket.MessageText, b); err != nil {
		return fmt.Errorf("kiro: %s: %w", method, ErrMuxClosed)
	}
	select {
	case r := <-ch:
		if r.err != nil {
			return r.err
		}
		if out != nil && len(r.result) > 0 {
			if err := json.Unmarshal(r.result, out); err != nil {
				return fmt.Errorf("kiro: %s: unexpected answer", method)
			}
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-m.done:
		return ErrMuxClosed
	}
}

// Notify sends a notification.
func (m *Mux) Notify(ctx context.Context, method string, params any) error {
	b, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
	if err != nil {
		return err
	}
	if err := m.ws.Write(ctx, websocket.MessageText, b); err != nil {
		return fmt.Errorf("kiro: %s: %w", method, ErrMuxClosed)
	}
	return nil
}

// LiveSession is a conversation as a running window reports it.
type LiveSession struct {
	ID        string
	Title     string
	Status    string // in_progress, waiting_on_user, completed, idle, failed, provisioning
	UpdatedAt int64
}

type liveWire struct {
	SessionID string          `json:"sessionId"`
	Title     string          `json:"title"`
	Status    string          `json:"status"`
	UpdatedAt json.RawMessage `json:"updatedAt"`
	Meta      struct {
		Kiro struct {
			Status string `json:"status"`
		} `json:"kiro"`
	} `json:"_meta"`
}

func (w liveWire) session() (LiveSession, bool) {
	if !ValidID(w.SessionID) {
		return LiveSession{}, false
	}
	s := LiveSession{ID: w.SessionID, Status: w.Status}
	if s.Status == "" {
		s.Status = w.Meta.Kiro.Status
	}
	s.Title, _ = clip(oneLine(w.Title), maxTitle)
	var at string
	var n float64
	if json.Unmarshal(w.UpdatedAt, &at) == nil {
		s.UpdatedAt = millis(at)
	} else if json.Unmarshal(w.UpdatedAt, &n) == nil {
		s.UpdatedAt = int64(n)
	}
	return s, true
}

// Busy: the agent is working on a turn in that status.
func Busy(status string) bool {
	return status == "in_progress" || status == "provisioning"
}

// Waiting: the agent waits on the user in that status, either on a
// request it opened mid-turn or, after a turn that ended on a question in
// the chat, on a reply. Only the first is a running turn.
func Waiting(status string) bool {
	return status == "waiting_on_user"
}

func folderParams(folders []string) map[string]any {
	p := map[string]any{"cwd": "", "additionalDirectories": []string{}}
	if len(folders) > 0 {
		p["cwd"], p["additionalDirectories"] = folders[0], folders[1:]
	}
	return p
}

// List returns the conversations of the window's folders.
func (m *Mux) List(ctx context.Context, folders []string) ([]LiveSession, error) {
	var out []LiveSession
	cursor := ""
	for range listPages {
		p := folderParams(folders)
		if cursor != "" {
			p["cursor"] = cursor
		}
		var res struct {
			Sessions   []liveWire `json:"sessions"`
			NextCursor string     `json:"nextCursor"`
		}
		if err := m.Call(ctx, "session/list", p, &res); err != nil {
			return nil, err
		}
		for _, w := range res.Sessions {
			if s, ok := w.session(); ok {
				out = append(out, s)
			}
		}
		if res.NextCursor == "" || res.NextCursor == cursor {
			break
		}
		cursor = res.NextCursor
	}
	return out, nil
}

// Load subscribes the connection to a conversation without replaying it,
// and returns the conversation's settings.
func (m *Mux) Load(ctx context.Context, id string, folders []string) ([]ConfigOption, error) {
	p := folderParams(folders)
	p["sessionId"], p["mcpServers"] = id, []any{}
	p["_meta"] = map[string]any{"kiro": map[string]any{"noReplay": true}}
	var res json.RawMessage
	if err := m.Call(ctx, "session/load", p, &res); err != nil {
		return nil, err
	}
	return parseConfigOptions(res), nil
}

// ConfigOption is one of a conversation's settings (its model, its mode,
// ...) that the client picks from a list.
type ConfigOption struct {
	ID               string
	ApprovalRequired bool
	Category         string
	Current          string // "" when it is not one tether would pass back
	Values           []ConfigValue
}

// ConfigValue is one value a ConfigOption offers.
type ConfigValue struct {
	Value string
	Name  string // one line, cut short
}

// ConfigModel is the ID and category of the setting that picks the model.
const ConfigModel = "model"

const (
	maxConfigOptions = 32
	maxConfigValues  = 200
	maxConfigName    = 100
)

var configValuePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`)

// ValidConfigValue: a setting's ID or value of the form tether passes to
// Kiro.
func ValidConfigValue(v string) bool { return configValuePattern.MatchString(v) }

// ModelOption is the setting among opts that picks the model.
func ModelOption(opts []ConfigOption) (ConfigOption, bool) {
	i := slices.IndexFunc(opts, func(o ConfigOption) bool { return o.ID == ConfigModel })
	if i < 0 {
		i = slices.IndexFunc(opts, func(o ConfigOption) bool { return o.Category == ConfigModel })
	}
	if i < 0 {
		return ConfigOption{}, false
	}
	return opts[i], true
}

// parseConfigOptions reads the configOptions of a session/load or
// session/new answer. Values come flat or in groups; only those of
// ValidConfigValue's form are kept, each once.
func parseConfigOptions(result json.RawMessage) []ConfigOption {
	var res struct {
		ConfigOptions []json.RawMessage `json:"configOptions"`
	}
	if json.Unmarshal(result, &res) != nil {
		return nil
	}
	var out []ConfigOption
	for _, raw := range res.ConfigOptions {
		var w struct {
			ID           string            `json:"id"`
			Category     string            `json:"category"`
			CurrentValue json.RawMessage   `json:"currentValue"`
			Options      []json.RawMessage `json:"options"`
			Meta         struct {
				Kiro struct {
					ApproveForMe struct {
						Required bool `json:"required"`
					} `json:"approveForMe"`
				} `json:"kiro"`
			} `json:"_meta"`
		}
		if len(out) == maxConfigOptions {
			break
		}
		if json.Unmarshal(raw, &w) != nil || !ValidConfigValue(w.ID) {
			continue
		}
		o := ConfigOption{ID: w.ID, Values: configValues(w.Options)}
		o.ApprovalRequired = w.Meta.Kiro.ApproveForMe.Required
		o.Category, _ = clip(oneLine(w.Category), maxWord)
		if json.Unmarshal(w.CurrentValue, &o.Current) != nil || !ValidConfigValue(o.Current) {
			o.Current = ""
		}
		out = append(out, o)
	}
	return out
}

type configValueWire struct {
	Value   string            `json:"value"`
	Name    string            `json:"name"`
	Options []json.RawMessage `json:"options"` // a group's values
}

func configValues(raws []json.RawMessage) []ConfigValue {
	var flat []configValueWire
	for _, raw := range raws {
		var w configValueWire
		if json.Unmarshal(raw, &w) != nil {
			continue
		}
		if w.Value != "" {
			flat = append(flat, w)
			continue
		}
		for _, g := range w.Options {
			var v configValueWire
			if json.Unmarshal(g, &v) == nil {
				flat = append(flat, v)
			}
		}
	}
	out := []ConfigValue{}
	seen := map[string]bool{}
	for _, w := range flat {
		if len(out) == maxConfigValues {
			break
		}
		if !ValidConfigValue(w.Value) || seen[w.Value] {
			continue
		}
		seen[w.Value] = true
		v := ConfigValue{Value: w.Value}
		if v.Name, _ = clip(oneLine(w.Name), maxConfigName); v.Name == "" {
			v.Name = w.Value
		}
		out = append(out, v)
	}
	return out
}

// SetConfigOption sets one of a conversation's settings, as Agent Focus's
// pickers do; it holds for the turns after.
func (m *Mux) SetConfigOption(ctx context.Context, id, configID, value string) error {
	return m.Call(ctx, "session/set_config_option", map[string]string{"sessionId": id, "configId": configID, "value": value}, nil)
}

// Prompt runs one turn; it returns when the turn ends, with Kiro's stop
// reason (end_turn, cancelled, ...). pictures follow the text as ACP image
// blocks (base64 data and mimeType); a window whose agent does not take
// them is ErrNoPictures, and nothing is sent.
func (m *Mux) Prompt(ctx context.Context, id, text string, pictures ...Picture) (string, error) {
	if len(pictures) > 0 && !m.image {
		return "", ErrNoPictures
	}
	prompt := []map[string]string{{"type": "text", "text": text}}
	for _, p := range pictures {
		prompt = append(prompt, map[string]string{"type": "image", "mimeType": p.Mime, "data": base64.StdEncoding.EncodeToString(p.Data)})
	}
	var res struct {
		StopReason string `json:"stopReason"`
	}
	err := m.Call(ctx, "session/prompt", map[string]any{"sessionId": id, "prompt": prompt}, &res)
	return res.StopReason, err
}

// ErrNoPictures: the window's agent does not take pictures.
var ErrNoPictures = errors.New("kiro: this agent does not take pictures")

// Cancel stops the running turn of a conversation.
func (m *Mux) Cancel(ctx context.Context, id string) error {
	return m.Notify(ctx, "session/cancel", map[string]string{"sessionId": id})
}

// AnswerPermission picks one of an approval request's options.
func (m *Mux) AnswerPermission(ctx context.Context, toolCallID, optionID string) error {
	return resolved(m.Call(ctx, "_kiro/permission/respond", map[string]string{"toolCallId": toolCallID, "optionId": optionID}, nil))
}

// AnswerInput answers the agent's question, or dismisses it.
func (m *Mux) AnswerInput(ctx context.Context, toolCallID, answer string, dismiss bool) error {
	p := map[string]string{"toolCallId": toolCallID, "action": "answered", "answer": answer}
	if dismiss {
		p = map[string]string{"toolCallId": toolCallID, "action": "dismissed"}
	}
	return resolved(m.Call(ctx, "_kiro/userInput/respond", p, nil))
}

func resolved(err error) error {
	var re *RPCError
	if errors.As(err, &re) && re.Code == -32001 {
		return ErrResolved
	}
	return err
}

// SessionsChanged reads a _kiro/sessions/changed notification.
func SessionsChanged(params json.RawMessage) (upserted []LiveSession, deleted []string) {
	var p struct {
		Upserted []liveWire        `json:"upserted"`
		Deleted  []json.RawMessage `json:"deleted"`
	}
	if json.Unmarshal(params, &p) != nil {
		return nil, nil
	}
	for _, w := range p.Upserted {
		if s, ok := w.session(); ok {
			upserted = append(upserted, s)
		}
	}
	for _, d := range p.Deleted {
		var id string
		var w liveWire
		if json.Unmarshal(d, &id) != nil && json.Unmarshal(d, &w) == nil {
			id = w.SessionID
		}
		if ValidID(id) {
			deleted = append(deleted, id)
		}
	}
	return upserted, deleted
}

// Ask is an approval request or a question the agent waits on.
type Ask struct {
	Session    string   `json:"-"`
	ToolCallID string   `json:"tool_call_id"`
	Kind       string   `json:"kind"`           // permission | question
	Tool       string   `json:"tool,omitempty"` // a permission's tool kind: execute, edit, read, fetch, ...
	Title      string   `json:"title"`
	Detail     string   `json:"detail,omitempty"` // the command or path to approve
	Oversize   bool     `json:"oversize,omitempty"`
	Shortened  bool     `json:"shortened,omitempty"` // the title or detail was cut to fit: only a refusal may answer it
	Options    []Option `json:"options"`
}

// Option is one answer an Ask offers; a question's options are suggestions.
type Option struct {
	ID   string `json:"id,omitempty"`
	Name string `json:"name"`
	Kind string `json:"kind,omitempty"` // allow_once, allow_always, reject_once, reject_always
}

// Ask kinds.
const (
	AskPermission = "permission"
	AskQuestion   = "question"
)

const (
	maxDetail  = 500
	maxOptions = 16
	maxWord    = 32
	// A question (not a permission) keeps its text. Past this it is oversize:
	// no title and no options. Same outer bound as a Cursor ask form.
	askFormMax    = 96 << 10
	askOptionsMax = 256
)

var toolCallPattern = regexp.MustCompile(`^[0-9A-Za-z_.:\-]{1,128}$`)

// ParseAsk reads session/request_permission and _kiro/userInput requests.
// Only the tool kind, title, the command or path it wants and the options
// are kept: never file content or tool output.
func ParseAsk(in Incoming) (Ask, bool) {
	if !in.Request {
		return Ask{}, false
	}
	var a Ask
	switch in.Method {
	case "session/request_permission":
		var p struct {
			SessionID string `json:"sessionId"`
			ToolCall  struct {
				ToolCallID string `json:"toolCallId"`
				Title      string `json:"title"`
				Kind       string `json:"kind"`
				RawInput   struct {
					Command    string `json:"command"`
					Path       string `json:"path"`
					TargetFile string `json:"targetFile"`
					URL        string `json:"url"`
				} `json:"rawInput"`
				Locations []struct {
					Path string `json:"path"`
				} `json:"locations"`
			} `json:"toolCall"`
			Options []struct {
				OptionID string `json:"optionId"`
				Name     string `json:"name"`
				Kind     string `json:"kind"`
			} `json:"options"`
		}
		if json.Unmarshal(in.Params, &p) != nil {
			return Ask{}, false
		}
		tc := p.ToolCall
		a = Ask{Session: p.SessionID, ToolCallID: tc.ToolCallID, Kind: AskPermission, Title: tc.Title}
		a.Tool, _ = clip(oneLine(tc.Kind), maxWord)
		detail := tc.RawInput.Command
		for _, d := range []string{tc.RawInput.Path, tc.RawInput.TargetFile, tc.RawInput.URL} {
			if detail == "" {
				detail = d
			}
		}
		if detail == "" && len(tc.Locations) > 0 {
			detail = tc.Locations[0].Path
		}
		a.Detail, a.Shortened = clip(oneLine(detail), maxDetail)
		for _, o := range p.Options {
			if toolCallPattern.MatchString(o.OptionID) && len(a.Options) < maxOptions {
				name, _ := clip(oneLine(o.Name), maxTitle)
				kind, _ := clip(oneLine(o.Kind), maxWord)
				a.Options = append(a.Options, Option{ID: o.OptionID, Name: name, Kind: kind})
			}
		}
	case "_kiro/userInput":
		var p struct {
			SessionID  string `json:"sessionId"`
			ToolCallID string `json:"toolCallId"`
			Question   string `json:"question"`
			Options    []struct {
				Title string `json:"title"`
			} `json:"options"`
		}
		if json.Unmarshal(in.Params, &p) != nil {
			return Ask{}, false
		}
		a = Ask{Session: p.SessionID, ToolCallID: p.ToolCallID, Kind: AskQuestion, Title: p.Question}
		for _, o := range p.Options {
			if o.Title == "" {
				continue
			}
			a.Options = append(a.Options, Option{Name: o.Title})
		}
		if len(a.Options) > askOptionsMax || askBytes(a) > askFormMax {
			a = Ask{Session: a.Session, ToolCallID: a.ToolCallID, Kind: AskQuestion, Oversize: true}
		}
	default:
		return Ask{}, false
	}
	if a.Kind != AskQuestion {
		var cut bool
		a.Title, cut = clip(oneLine(a.Title), maxDetail)
		a.Shortened = a.Shortened || cut
	}
	if a.Options == nil {
		a.Options = []Option{}
	}
	if !ValidID(a.Session) || !toolCallPattern.MatchString(a.ToolCallID) {
		return Ask{}, false
	}
	return a, true
}

func askBytes(a Ask) int {
	if !utf8.ValidString(a.Title) {
		return askFormMax + 1
	}
	n := len(a.Title)
	for _, o := range a.Options {
		if !utf8.ValidString(o.Name) {
			return askFormMax + 1
		}
		n += len(o.Name)
	}
	return n
}
