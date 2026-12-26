package mail

// The MCP side of the participants' entry, the only file that uses the MCP
// SDK. The entry in http.go has already checked the key and put the caller
// in the request's context; the SDK runs stateless and answers JSON, and
// each tool decodes and checks its own arguments, so a refusal is always
// one of our codes and never repeats what was sent.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type callerKey struct{}

// caller is who the entry let in, with the original request's context
// (which ends when the client goes, whatever the protocol version).
type caller struct {
	name    string
	keyHash string
	req     context.Context
}

func withCaller(ctx context.Context, c caller) context.Context {
	return context.WithValue(ctx, callerKey{}, c)
}

func callerFrom(ctx context.Context) (caller, bool) {
	c, ok := ctx.Value(callerKey{}).(caller)
	return c, ok
}

// supportedVersions are the MCP protocol versions the mailbox (and so the
// proxy) speaks: the SDK's own list.
func supportedVersions() []string { return mcp.SupportedProtocolVersions() }

type toolSet struct {
	s   *Store
	log *slog.Logger
}

// newMCPHandler is the SDK's streamable HTTP handler for the six tools,
// behind RequireBearerToken whose verifier only reads what the entry put
// in the context.
func newMCPHandler(s *Store, version string, log *slog.Logger) http.Handler {
	sdkLog := slog.New(warnOnly{log.Handler()}) // the SDK logs every stateless request's session at Info
	srv := mcp.NewServer(&mcp.Implementation{Name: ServerName, Version: version}, &mcp.ServerOptions{Logger: sdkLog})
	ts := &toolSet{s: s, log: log}
	handlers := map[string]mcp.ToolHandler{
		"whoami": ts.whoami, "peers": ts.peers, "send": ts.send, "inbox": ts.inbox, "ack": ts.ack, "thread": ts.thread,
	}
	for _, d := range Tools {
		srv.AddTool(&mcp.Tool{Name: d.Name, Description: d.Description, InputSchema: d.InputSchema}, handlers[d.Name])
	}
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{
		Stateless: true, JSONResponse: true, PropagateRequestCancellation: true, Logger: sdkLog,
	})
	verify := func(ctx context.Context, _ string, r *http.Request) (*auth.TokenInfo, error) {
		c, ok := callerFrom(r.Context())
		if !ok {
			return nil, auth.ErrInvalidToken
		}
		return &auth.TokenInfo{UserID: c.name}, nil
	}
	return auth.RequireBearerToken(verify, &auth.RequireBearerTokenOptions{AllowMissingExpiration: true})(h)
}

// warnOnly passes on warnings and errors only.
type warnOnly struct{ slog.Handler }

func (w warnOnly) Enabled(ctx context.Context, l slog.Level) bool {
	return l >= slog.LevelWarn && w.Handler.Enabled(ctx, l)
}

func (w warnOnly) WithAttrs(a []slog.Attr) slog.Handler { return warnOnly{w.Handler.WithAttrs(a)} }

func (w warnOnly) WithGroup(name string) slog.Handler { return warnOnly{w.Handler.WithGroup(name)} }

// decodeArgs decodes a tool's arguments into dst, refusing unknown fields,
// wrong types and trailing data.
func decodeArgs(raw json.RawMessage, dst any) error {
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		raw = json.RawMessage("{}")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("trailing data")
	}
	return nil
}

func textResult(v any) *mcp.CallToolResult {
	raw, _ := json.Marshal(v)
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}}}
}

func toolError(code, msg string) *mcp.CallToolResult {
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: code + ": " + msg}}}
}

// fail turns a store error into the tool's answer; internal errors are
// logged and answered without their text.
func (ts *toolSet) fail(tool string, err error) (*mcp.CallToolResult, error) {
	var e *Error
	switch {
	case errors.As(err, &e):
		return toolError(e.Code, e.Msg), nil
	case errors.Is(err, ErrRevoked):
		return toolError(CodeNotAllowed, "this key is no longer valid"), nil
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return toolError("cancelled", "the request ended before it was answered"), nil
	}
	ts.log.Error("mail tool failed", "tool", tool, "err", err.Error())
	return toolError("unavailable", "the mailbox could not do that; try again later"), nil
}

// waitCtx ends when the handler's context or the original request's does.
func waitCtx(ctx context.Context, c caller) (context.Context, context.CancelFunc) {
	wctx, cancel := context.WithCancel(ctx)
	if c.req != nil {
		stop := context.AfterFunc(c.req, cancel)
		return wctx, func() { stop(); cancel() }
	}
	return wctx, cancel
}

func (ts *toolSet) who(ctx context.Context) (caller, *mcp.CallToolResult) {
	c, ok := callerFrom(ctx)
	if !ok {
		return caller{}, toolError(CodeNotAllowed, "not allowed")
	}
	return c, nil
}

func (ts *toolSet) whoami(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	c, refused := ts.who(ctx)
	if refused != nil {
		return refused, nil
	}
	var a struct{}
	if decodeArgs(req.Params.Arguments, &a) != nil {
		return toolError(CodeBadRequest, "whoami takes no arguments"), nil
	}
	res, err := ts.s.Who(c.name)
	if err != nil {
		return ts.fail("whoami", err)
	}
	return textResult(res), nil
}

func (ts *toolSet) peers(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	c, refused := ts.who(ctx)
	if refused != nil {
		return refused, nil
	}
	var a struct{}
	if decodeArgs(req.Params.Arguments, &a) != nil {
		return toolError(CodeBadRequest, "peers takes no arguments"), nil
	}
	res, err := ts.s.Peers(c.name)
	if err != nil {
		return ts.fail("peers", err)
	}
	return textResult(map[string]any{"peers": res}), nil
}

func (ts *toolSet) send(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	c, refused := ts.who(ctx)
	if refused != nil {
		return refused, nil
	}
	var in SendInput
	if decodeArgs(req.Params.Arguments, &in) != nil {
		return toolError(CodeBadRequest, "send takes to or reply_to, subject and body, all strings"), nil
	}
	res, err := ts.s.SendAs(c.name, c.keyHash, in)
	if err != nil {
		if codeOf(err) == CodeRefusedSecret {
			ts.log.Info("mail refused a key-like message", "from", c.name)
		}
		return ts.fail("send", err)
	}
	return textResult(res), nil
}

func (ts *toolSet) inbox(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	c, refused := ts.who(ctx)
	if refused != nil {
		return refused, nil
	}
	a := struct {
		Limit *int `json:"limit"`
		Wait  *int `json:"wait"`
	}{}
	if decodeArgs(req.Params.Arguments, &a) != nil {
		return toolError(CodeBadRequest, "inbox takes limit (1-20) and wait (0-50 seconds)"), nil
	}
	limit, wait := 10, 0
	if a.Limit != nil {
		limit = *a.Limit
	}
	if a.Wait != nil {
		wait = *a.Wait
	}
	if limit < 1 || limit > 20 || wait < 0 || wait > 50 {
		return toolError(CodeBadRequest, "inbox takes limit (1-20) and wait (0-50 seconds)"), nil
	}
	wctx, cancel := waitCtx(ctx, c)
	defer cancel()
	res, err := ts.s.Inbox(wctx, c.name, c.keyHash, limit, time.Duration(wait)*time.Second)
	if err != nil {
		return ts.fail("inbox", err)
	}
	return textResult(res), nil
}

func (ts *toolSet) ack(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	c, refused := ts.who(ctx)
	if refused != nil {
		return refused, nil
	}
	var a struct {
		IDs []string `json:"ids"`
	}
	if decodeArgs(req.Params.Arguments, &a) != nil || len(a.IDs) == 0 || len(a.IDs) > 50 {
		return toolError(CodeBadRequest, "ack takes ids: 1-50 message ids"), nil
	}
	done, unknown, err := ts.s.AckAs(c.name, c.keyHash, a.IDs)
	if err != nil {
		return ts.fail("ack", err)
	}
	return textResult(map[string]any{"done": done, "unknown": unknown}), nil
}

func (ts *toolSet) thread(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	c, refused := ts.who(ctx)
	if refused != nil {
		return refused, nil
	}
	a := struct {
		ID    string `json:"id"`
		After string `json:"after"`
		Limit *int   `json:"limit"`
		Wait  *int   `json:"wait"`
	}{}
	usage := "thread takes id, after (message ids), limit (1-50) and wait (0-50 seconds)"
	if decodeArgs(req.Params.Arguments, &a) != nil || a.ID == "" {
		return toolError(CodeBadRequest, usage), nil
	}
	limit, wait := 20, 0
	if a.Limit != nil {
		limit = *a.Limit
	}
	if a.Wait != nil {
		wait = *a.Wait
	}
	if limit < 1 || limit > 50 || wait < 0 || wait > 50 {
		return toolError(CodeBadRequest, usage), nil
	}
	wctx, cancel := waitCtx(ctx, c)
	defer cancel()
	res, err := ts.s.Thread(wctx, c.name, c.keyHash, a.ID, a.After, limit, time.Duration(wait)*time.Second)
	if err != nil {
		return ts.fail("thread", err)
	}
	if res == nil {
		res = []Delivered{}
	}
	return textResult(map[string]any{"messages": res}), nil
}
