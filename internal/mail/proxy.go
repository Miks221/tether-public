package mail

// The local MCP proxy (tether mail mcp --seat NAME): a host on this computer
// (Kiro, Cursor, Codex) talks MCP over stdio; the proxy answers initialize
// and tools/list itself from the built-in tool list, so what the agent
// reads about the tools never comes from the network, and forwards only
// tools/call and ping to the mailbox with the seat's key. send is checked
// here first (characters that do not show, key shapes), so a pasted key
// never leaves this computer.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

// legacyVersion is what initialize settles on when the host asks for a
// version the proxy does not know, or for the per-request protocol (which
// has no initialize).
const legacyVersion = "2025-11-25"

// newProtocolVersion carries the protocol version in each request's _meta.
const newProtocolVersion = "2026-07-28"

const metaProtocolVersion = "io.modelcontextprotocol/protocolVersion"

// maxProxyLine bounds one message from the host.
const maxProxyLine = 1 << 20

// Proxy is one stdio session.
type Proxy struct {
	URL     string // the mailbox: https://host (http only to a loopback address)
	Key     string // the seat's key
	Version string // tether's version, in serverInfo
	Client  *http.Client
	Logf    func(msg string, args ...any)

	out     io.Writer
	outMu   sync.Mutex
	mu      sync.Mutex
	version string // negotiated in initialize
	cancels map[string]context.CancelFunc
	wg      sync.WaitGroup
}

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// CheckProxyURL accepts https:// with a host, or http:// to a loopback
// address.
func CheckProxyURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return errors.New("mail: the mailbox URL must be https:// with a host")
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		host := u.Hostname()
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() || host == "localhost" {
			return nil
		}
	}
	return errors.New("mail: the mailbox URL must be https:// (http:// only to a loopback address)")
}

// Run serves the host on in and out until in ends or ctx does; in-flight
// requests are cancelled then.
func (p *Proxy) Run(ctx context.Context, in io.Reader, out io.Writer) error {
	if err := CheckProxyURL(p.URL); err != nil {
		return err
	}
	if p.Client == nil {
		p.Client = &http.Client{Timeout: ProxyTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	if p.Logf == nil {
		p.Logf = func(string, ...any) {}
	}
	p.out, p.cancels, p.version = out, map[string]context.CancelFunc{}, legacyVersion
	ctx, cancel := context.WithCancel(ctx)
	defer func() {
		cancel()
		p.wg.Wait()
	}()
	// stdin is read on its own goroutine so that the end of ctx (a signal)
	// ends Run even while the host keeps stdin open
	lines, done := make(chan []byte), make(chan error, 1)
	go func() {
		sc := bufio.NewScanner(in)
		sc.Buffer(make([]byte, 64<<10), maxProxyLine)
		for sc.Scan() {
			line := bytes.TrimSpace(sc.Bytes())
			if len(line) == 0 {
				continue
			}
			select {
			case lines <- append([]byte(nil), line...):
			case <-ctx.Done():
				return
			}
		}
		done <- sc.Err()
	}()
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-done:
			return err
		case line := <-lines:
			p.handle(ctx, line)
		}
	}
}

func (p *Proxy) write(v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		return
	}
	p.writeRaw(raw)
}

func (p *Proxy) writeRaw(raw []byte) {
	p.outMu.Lock()
	defer p.outMu.Unlock()
	p.out.Write(append(bytes.TrimSpace(raw), '\n'))
}

func (p *Proxy) reply(id json.RawMessage, result any) {
	p.write(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func (p *Proxy) fail(id json.RawMessage, code int, msg string) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	p.write(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": msg}})
}

func (p *Proxy) handle(ctx context.Context, line []byte) {
	if line[0] == '[' {
		p.fail(nil, -32600, "batches are not supported")
		return
	}
	var msg rpcMessage
	if err := json.Unmarshal(line, &msg); err != nil || msg.JSONRPC != "2.0" {
		p.fail(nil, -32700, "not a JSON-RPC 2.0 message")
		return
	}
	if len(msg.ID) == 0 { // a notification: nothing is written back
		if msg.Method == "notifications/cancelled" {
			var c struct {
				RequestID json.RawMessage `json:"requestId"`
			}
			if json.Unmarshal(msg.Params, &c) == nil {
				p.mu.Lock()
				if cancel := p.cancels[string(c.RequestID)]; cancel != nil {
					cancel()
				}
				p.mu.Unlock()
			}
		}
		return
	}
	if msg.Method == "" {
		return // a response to a request the proxy never sent
	}
	switch msg.Method {
	case "initialize":
		var in struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(msg.Params, &in)
		v := legacyVersion
		if in.ProtocolVersion != "" && in.ProtocolVersion < newProtocolVersion && slices.Contains(supportedVersions(), in.ProtocolVersion) {
			v = in.ProtocolVersion
		}
		p.mu.Lock()
		p.version = v
		p.mu.Unlock()
		p.reply(msg.ID, map[string]any{
			"protocolVersion": v,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": ServerName, "version": p.Version},
		})
	case "tools/list":
		p.reply(msg.ID, map[string]any{"tools": Tools})
	case "resources/list":
		p.reply(msg.ID, map[string]any{"resources": []any{}})
	case "resources/templates/list":
		p.reply(msg.ID, map[string]any{"resourceTemplates": []any{}})
	case "prompts/list":
		p.reply(msg.ID, map[string]any{"prompts": []any{}})
	case "tools/call":
		if refused := localSendCheck(msg.Params); refused != "" {
			p.reply(msg.ID, map[string]any{"content": []any{map[string]any{"type": "text", "text": refused}}, "isError": true})
			return
		}
		p.forward(ctx, msg, line)
	case "ping":
		p.forward(ctx, msg, line)
	default:
		p.fail(msg.ID, -32601, "method not found")
	}
}

// localSendCheck returns the refusal a send carrying a key shape gets, as
// the mailbox would word it; "" for anything else.
func localSendCheck(params json.RawMessage) string {
	var c struct {
		Name      string `json:"name"`
		Arguments struct {
			Subject string `json:"subject"`
			Body    string `json:"body"`
		} `json:"arguments"`
	}
	if json.Unmarshal(params, &c) != nil || c.Name != "send" {
		return ""
	}
	for what, s := range map[string]string{"subject": c.Arguments.Subject, "body": c.Arguments.Body} {
		cleaned, _ := Clean(strings.ToValidUTF8(s, ""))
		if rule := SecretShape(cleaned); rule != "" {
			return CodeRefusedSecret + ": the " + what + " looks like a key or token (" + rule + "); nothing was stored"
		}
	}
	return ""
}

func (p *Proxy) forward(ctx context.Context, msg rpcMessage, line []byte) {
	rctx, cancel := context.WithCancel(ctx)
	key := string(msg.ID)
	p.mu.Lock()
	p.cancels[key] = cancel
	version := p.version
	p.mu.Unlock()
	var params struct {
		Name string                     `json:"name"`
		Meta map[string]json.RawMessage `json:"_meta"`
	}
	json.Unmarshal(msg.Params, &params)
	if raw, ok := params.Meta[metaProtocolVersion]; ok {
		var v string
		if json.Unmarshal(raw, &v) == nil && v != "" {
			version = v
		}
	}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		defer func() {
			cancel()
			p.mu.Lock()
			delete(p.cancels, key)
			p.mu.Unlock()
		}()
		req, err := http.NewRequestWithContext(rctx, http.MethodPost, strings.TrimRight(p.URL, "/")+"/mcp", bytes.NewReader(line))
		if err != nil {
			p.fail(msg.ID, -32603, "the request could not be made")
			return
		}
		req.Header.Set("Authorization", "Bearer "+p.Key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("MCP-Protocol-Version", version)
		if version >= newProtocolVersion {
			req.Header.Set("Mcp-Method", msg.Method)
			if params.Name != "" {
				req.Header.Set("Mcp-Name", params.Name)
			}
		}
		resp, err := p.Client.Do(req)
		if err != nil {
			if rctx.Err() != nil {
				return // cancelled by the host: nothing is written back
			}
			p.Logf("mail proxy: the mailbox is unreachable")
			p.fail(msg.ID, -32000, "the mailbox is unreachable; try again later")
			return
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		if err != nil {
			if rctx.Err() == nil {
				p.fail(msg.ID, -32000, "the mailbox's answer was cut off")
			}
			return
		}
		// only a response goes back: rebuilt with the host's own id from the
		// mailbox's result or error, never the mailbox's bytes as they came
		answer, isAnswer := rebuildResponse(msg.ID, body)
		switch {
		case (resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusBadRequest) && isAnswer:
			p.writeRaw(answer) // a result, or a JSON-RPC error from the mailbox
		case resp.StatusCode == http.StatusUnauthorized:
			p.fail(msg.ID, -32000, "the mailbox refused this seat's key")
		case resp.StatusCode == http.StatusTooManyRequests:
			p.fail(msg.ID, -32000, "too many requests; wait a minute")
		case resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusBadRequest:
			p.fail(msg.ID, -32000, "the mailbox's answer was not the response to this call")
		default:
			p.fail(msg.ID, -32000, fmt.Sprintf("the mailbox answered %d", resp.StatusCode))
		}
	}()
}

// rebuildResponse checks that raw is a JSON-RPC response and returns it on
// one line with the host's id. A response has exactly the keys jsonrpc
// ("2.0"), id (not null) and one of result and error, compared byte for
// byte (encoding/json would match keys in any case and keep the last of
// two); anything else, a request or a notification for one, is refused.
func rebuildResponse(id json.RawMessage, raw []byte) ([]byte, bool) {
	var r map[string]json.RawMessage
	if json.Unmarshal(raw, &r) != nil || !rawKeysUnique(raw) {
		return nil, false
	}
	for k := range r {
		if k != "jsonrpc" && k != "id" && k != "result" && k != "error" {
			return nil, false
		}
	}
	if string(r["jsonrpc"]) != `"2.0"` || len(r["id"]) == 0 || string(r["id"]) == "null" {
		return nil, false
	}
	res, hasRes := r["result"]
	errv, hasErr := r["error"]
	if hasRes == hasErr {
		return nil, false
	}
	// every answer the mailbox gives (a tool result, ping's {}, an error)
	// is an object; null or a bare value would leave the host waiting
	if v := bytes.TrimSpace(res); hasRes && (len(v) == 0 || v[0] != '{') {
		return nil, false
	}
	if v := bytes.TrimSpace(errv); hasErr && (len(v) == 0 || v[0] != '{') {
		return nil, false
	}
	var out bytes.Buffer
	out.WriteString(`{"jsonrpc":"2.0","id":`)
	if json.Compact(&out, id) != nil {
		return nil, false
	}
	key, val := "result", res
	if hasErr {
		key, val = "error", errv
	}
	out.WriteString(`,"` + key + `":`)
	if json.Compact(&out, val) != nil {
		return nil, false
	}
	out.WriteByte('}')
	return out.Bytes(), true
}

// rawKeysUnique: the top-level object in raw names no key twice.
func rawKeysUnique(raw []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return false
	}
	seen := map[string]bool{}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return false
		}
		k, ok := t.(string)
		if !ok || seen[k] {
			return false
		}
		seen[k] = true
		var skip json.RawMessage
		if dec.Decode(&skip) != nil {
			return false
		}
	}
	return true
}

// ProxyTimeout is how long one forwarded request may take: the longest wait
// and some.
const ProxyTimeout = 75 * time.Second
