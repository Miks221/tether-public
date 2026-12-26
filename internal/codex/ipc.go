package codex

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"
)

// The desktop app's router frames every message as a 4-byte little-endian
// length and that many bytes of JSON. Requests without a target are offered
// to every other client (client-discovery-request); the first that answers
// canHandle gets them. tether never handles any.

// maxFrame is the largest frame decoded; bigger ones (stream snapshots of
// long conversations) are skipped unread.
const maxFrame = 16 << 20

// Follower request versions, as the desktop app's router expects them.
const (
	versionOwnerDiscovery = 1
	versionStartTurn      = 2
	versionInterrupt      = 3 // 4 when the request names the expected turn
	versionUpdateSettings = 2
	versionReadSettings   = 1
)

var (
	// ErrNoDesktop: the desktop app's router is not listening.
	ErrNoDesktop = errors.New("codex: the desktop app is not running")
	// ErrNoOwner: no window of the desktop app has the conversation loaded.
	ErrNoOwner = errors.New("codex: the desktop app has not loaded this conversation")
	// errPeer: the router endpoint belongs to another user.
	errPeer = errors.New("codex: the IPC endpoint is not owned by this user")
)

// RequestError is a failure the desktop app reported for a request.
type RequestError struct {
	Method string
	Reason string
}

func (e *RequestError) Error() string { return "codex: " + e.Method + ": " + e.Reason }

// IPC is one connection to the desktop app's router.
type IPC struct {
	conn   io.ReadWriteCloser
	client string
	stop   func() bool
	wmu    sync.Mutex
}

type frame struct {
	Type       string          `json:"type"`
	RequestID  string          `json:"requestId"`
	Method     string          `json:"method,omitempty"`
	ResultType string          `json:"resultType,omitempty"`
	Result     json.RawMessage `json:"result,omitempty"`
	Error      json.RawMessage `json:"error,omitempty"`
}

// DialIPC connects to the router of p's desktop app and registers as a
// client. The connection is closed when ctx ends.
func DialIPC(ctx context.Context, p Paths) (*IPC, error) {
	var conn io.ReadWriteCloser
	err := ErrNoDesktop
	for _, addr := range p.IPCAddrs() {
		c, derr := dialIPC(addr)
		if derr == nil {
			conn = c
			break
		}
		if !errors.Is(derr, os.ErrNotExist) && !errors.Is(derr, syscall.ECONNREFUSED) {
			// A refused/missing listener is different from a peer check,
			// timeout or permission failure. Only the former allows resume.
			err = derr
		}
	}
	if conn == nil {
		return nil, err
	}
	return newIPC(ctx, conn)
}

// newIPC registers with the router on conn.
func newIPC(ctx context.Context, conn io.ReadWriteCloser) (*IPC, error) {
	c := &IPC{conn: conn}
	c.stop = context.AfterFunc(ctx, func() { conn.Close() })
	res, err := c.request(ctx, "initialize", 1, map[string]string{"clientType": "tether"})
	if err != nil {
		c.Close()
		return nil, err
	}
	var init struct {
		ClientID string `json:"clientId"`
	}
	if json.Unmarshal(res, &init) != nil || init.ClientID == "" {
		c.Close()
		return nil, errors.New("codex: the desktop app did not register tether")
	}
	c.client = init.ClientID
	return c, nil
}

// Close ends the connection.
func (c *IPC) Close() error {
	c.stop()
	return c.conn.Close()
}

// Owner reports whether a window of the desktop app has the conversation
// loaded and will take follower requests for it.
func (c *IPC) Owner(ctx context.Context, id string) error {
	_, err := c.request(ctx, "thread-owner-discovery", versionOwnerDiscovery, map[string]string{"hostId": "local", "conversationId": id})
	return err
}

// StartTurn sends text to the conversation as a new turn, the way the
// desktop app's composer does; images are local picture files that go with
// it. It returns the new turn's id.
func (c *IPC) StartTurn(ctx context.Context, t Thread, text string, images []string, now time.Time) (string, error) {
	msg := newID()
	roots := []string{}
	if t.Cwd != "" {
		roots = []string{t.Cwd}
	}
	input := TurnInput(text, images)
	req := map[string]any{
		"threadId":            t.ID,
		"clientUserMessageId": msg,
		"input":               input,
	}
	if t.Cwd != "" {
		req["cwd"] = t.Cwd
	}
	// what the app keeps of a picture of the message, by its place in input
	attached := []any{}
	for i, p := range images {
		attached = append(attached, map[string]any{"id": fmt.Sprintf("%s:%d", msg, i+1), "src": p, "localPath": p})
	}
	restore := map[string]any{
		"id": msg, "text": text, "createdAt": now.UnixMilli(), "cwd": t.Cwd,
		"context": map[string]any{
			"prompt": text, "addedFiles": []any{}, "ideContext": nil, "imageAttachments": attached,
			"fileAttachments": []any{}, "commentAttachments": []any{}, "workspaceRoots": roots,
		},
	}
	res, err := c.request(ctx, "thread-follower-start-turn", versionStartTurn, map[string]any{
		"conversationId": t.ID,
		"turnStart":      map[string]any{"request": req, "context": map[string]any{"restoreMessage": restore}},
	})
	if err != nil {
		return "", err
	}
	return startedTurn(res)
}

// ContinueTurn starts a turn with no new message, the way the desktop app's
// Resume goes on with a turn that stopped midway (turnTrigger
// resume_interrupted_task). It returns the new turn's id.
func (c *IPC) ContinueTurn(ctx context.Context, t Thread) (string, error) {
	req := map[string]any{"threadId": t.ID, "input": []any{}, "turnTrigger": "resume_interrupted_task"}
	if t.Cwd != "" {
		req["cwd"] = t.Cwd
	}
	res, err := c.request(ctx, "thread-follower-start-turn", versionStartTurn, map[string]any{
		"conversationId": t.ID,
		"turnStart":      map[string]any{"request": req, "context": map[string]any{}},
	})
	if err != nil {
		return "", err
	}
	return startedTurn(res)
}

// startedTurn is the id of the turn a thread-follower-start-turn answer
// says started.
func startedTurn(res json.RawMessage) (string, error) {
	var out struct {
		Result struct {
			Turn struct {
				ID string `json:"id"`
			} `json:"turn"`
		} `json:"result"`
	}
	if json.Unmarshal(res, &out) != nil || strings.TrimSpace(out.Result.Turn.ID) == "" {
		return "", ErrUnconfirmed
	}
	return out.Result.Turn.ID, nil
}

// Interrupt stops the conversation's turn in progress; turn, when known,
// must be the one still running.
func (c *IPC) Interrupt(ctx context.Context, id, turn string) error {
	params := map[string]string{"conversationId": id, "mode": "user-stop"}
	version := versionInterrupt
	if turn != "" {
		params["expectedTurnId"] = turn
		version++
	}
	_, err := c.request(ctx, "thread-follower-interrupt-turn", version, params)
	return err
}

// ModelSettings are the model and reasoning effort of a conversation's next
// turn; "" where the app named none.
type ModelSettings struct {
	Model  string
	Effort string
}

// UpdateThreadSettings sets the model and reasoning effort of the
// conversation's next turns, as the desktop app's picker does right before
// it starts a turn; an empty one is left as it is. A window that does not
// apply them is an error.
func (c *IPC) UpdateThreadSettings(ctx context.Context, id, model, effort string) error {
	const method = "thread-follower-update-thread-settings"
	settings := map[string]string{}
	if model != "" {
		settings["model"] = model
	}
	if effort != "" {
		settings["effort"] = effort
	}
	res, err := c.request(ctx, method, versionUpdateSettings, map[string]any{"conversationId": id, "threadSettings": settings})
	if err != nil {
		return err
	}
	// some follower answers come wrapped in result, as start-turn's does
	var out struct {
		Applied *bool `json:"applied"`
		Result  *struct {
			Applied *bool `json:"applied"`
		} `json:"result"`
	}
	_ = json.Unmarshal(res, &out)
	applied := out.Applied
	if applied == nil && out.Result != nil {
		applied = out.Result.Applied
	}
	switch {
	case applied == nil:
		return &RequestError{Method: method, Reason: "unexpected answer"}
	case !*applied:
		return &RequestError{Method: method, Reason: "not applied"}
	}
	return nil
}

// ReadModelSettings reads the model and reasoning effort of the
// conversation's next turn from the window that has it loaded.
func (c *IPC) ReadModelSettings(ctx context.Context, id string) (ModelSettings, error) {
	const method = "thread-follower-read-model-settings"
	res, err := c.request(ctx, method, versionReadSettings, map[string]string{"conversationId": id})
	if err != nil {
		return ModelSettings{}, err
	}
	type settings struct {
		Model           string `json:"model"`
		ReasoningEffort string `json:"reasoningEffort"`
	}
	var out struct {
		Settings *settings `json:"settings"`
		Result   *struct {
			Settings *settings `json:"settings"`
		} `json:"result"`
	}
	_ = json.Unmarshal(res, &out)
	s := out.Settings
	if s == nil && out.Result != nil {
		s = out.Result.Settings
	}
	if s == nil {
		return ModelSettings{}, &RequestError{Method: method, Reason: "unexpected answer"}
	}
	return ModelSettings{Model: s.Model, Effort: s.ReasoningEffort}, nil
}

func (c *IPC) request(ctx context.Context, method string, version int, params any) (json.RawMessage, error) {
	id := newID()
	m := map[string]any{"type": "request", "requestId": id, "method": method, "params": params, "version": version}
	if c.client != "" {
		m["sourceClientId"] = c.client
	}
	// a read blocks until the router writes; a request given up on leaves
	// the connection out of step, so it ends with it
	defer context.AfterFunc(ctx, func() { c.conn.Close() })()
	if err := c.write(m); err != nil {
		return nil, c.failed(ctx, err)
	}
	for {
		f, err := c.read()
		if err != nil {
			return nil, c.failed(ctx, err)
		}
		switch f.Type {
		case "client-discovery-request":
			err = c.write(map[string]any{"type": "client-discovery-response", "requestId": f.RequestID, "response": map[string]bool{"canHandle": false}})
		case "request":
			err = c.write(map[string]any{"type": "response", "requestId": f.RequestID, "resultType": "error", "error": "unsupported"})
		case "response":
			if f.RequestID != id {
				continue
			}
			if f.ResultType == "success" {
				return f.Result, nil
			}
			if method == "thread-follower-start-turn" && f.ResultType != "error" {
				return nil, ErrUnconfirmed
			}
			reason := errorText(f.Error)
			if method == "thread-owner-discovery" || strings.HasPrefix(reason, "no-client-found") {
				return nil, ErrNoOwner
			}
			return nil, &RequestError{Method: method, Reason: reason}
		}
		if err != nil {
			return nil, c.failed(ctx, err)
		}
	}
}

// failed prefers the context's error over the read error it caused.
func (c *IPC) failed(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return fmt.Errorf("codex: ipc: %w", err)
}

func (c *IPC) write(m any) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	out := make([]byte, 4+len(b))
	binary.LittleEndian.PutUint32(out, uint32(len(b)))
	copy(out[4:], b)
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_, err = c.conn.Write(out)
	return err
}

// read returns the next frame small enough to decode.
func (c *IPC) read() (frame, error) {
	var head [4]byte
	for {
		if _, err := io.ReadFull(c.conn, head[:]); err != nil {
			return frame{}, err
		}
		n := binary.LittleEndian.Uint32(head[:])
		if n > maxFrame {
			if _, err := io.CopyN(io.Discard, c.conn, int64(n)); err != nil {
				return frame{}, err
			}
			continue
		}
		body := make([]byte, n)
		if _, err := io.ReadFull(c.conn, body); err != nil {
			return frame{}, err
		}
		var f frame
		if json.Unmarshal(body, &f) != nil {
			continue
		}
		return f, nil
	}
}

func errorText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var o struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &o) == nil && o.Message != "" {
		return o.Message
	}
	return "failed"
}

// newID is a random uuid (version 4).
func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}
