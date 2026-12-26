// Package kirotest plays a Kiro window's AgentMuxServer for tests: token
// check, observer and primary roles, the session methods tether uses, and
// approval requests broadcast to every client.
package kirotest

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Miks221/tether-public/internal/kiro"
)

// Call is one request or notification the server received.
type Call struct {
	Method string
	Role   string
	Params json.RawMessage
}

// Server is a fake window.
type Server struct {
	Token string
	Port  int

	// Prompt decides how a session/prompt ends; it runs on its own goroutine
	// and gets the session's cancel channel. Nil ends the turn at once.
	Prompt func(id, text string, cancel <-chan struct{}) string
	// Images is what the agent says of pictures in initialize
	// (promptCapabilities.image); set it before a client connects.
	Images bool

	t   *testing.T
	srv *http.Server
	ln  net.Listener

	mu       sync.Mutex
	conns    map[*websocket.Conn]string // role
	calls    []Call
	sessions []map[string]any
	cancels  map[string]chan struct{}
	pending  map[string]bool // toolCallId of open approvals and questions
	nextID   int
	before   func(method, sessionID string) (code int, message string)
}

// SetBefore makes f see every request first (it may Notify); a non-zero
// code answers the request with that error instead of handling it.
func (s *Server) SetBefore(f func(method, sessionID string) (code int, message string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.before = f
}

// Start runs a fake window on a loopback port.
func Start(t *testing.T, token string) *Server {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Token: token, Port: ln.Addr().(*net.TCPAddr).Port, t: t, ln: ln,
		conns: map[*websocket.Conn]string{}, cancels: map[string]chan struct{}{}, pending: map[string]bool{}}
	s.srv = &http.Server{Handler: http.HandlerFunc(s.serve), ReadHeaderTimeout: 5 * time.Second}
	go s.srv.Serve(ln)
	t.Cleanup(s.Close)
	return s
}

// Endpoint is how the bridge would report this window.
func (s *Server) Endpoint(window int, folders ...string) kiro.Endpoint {
	return kiro.Endpoint{Port: s.Port, Token: s.Token, WindowID: window, Folders: folders}
}

// SetSessions sets what session/list returns.
func (s *Server) SetSessions(list ...map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions = list
}

// Close ends every connection and stops listening, as a closed window.
func (s *Server) Close() {
	s.mu.Lock()
	for c := range s.conns {
		c.CloseNow()
	}
	s.mu.Unlock()
	s.srv.Close()
}

// Clients is the number of connected clients by role.
func (s *Server) Clients() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]int{}
	for _, r := range s.conns {
		out[r]++
	}
	return out
}

// Calls returns what the server has received so far.
func (s *Server) Calls() []Call {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Call(nil), s.calls...)
}

// WaitCall waits for a call of method and returns it.
func (s *Server) WaitCall(t *testing.T, method string) Call {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, c := range s.Calls() {
			if c.Method == method {
				return c
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no %s call; got %v", method, s.Calls())
	return Call{}
}

// Notify sends a notification to every client.
func (s *Server) Notify(method string, params any) {
	s.broadcast(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

// Ask broadcasts an approval request or question, like the agent, and
// keeps it open until a client answers it through the respond methods.
func (s *Server) Ask(method, toolCallID string, params any) {
	s.mu.Lock()
	s.nextID++
	id := s.nextID
	s.pending[toolCallID] = true
	s.mu.Unlock()
	s.broadcast(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
}

// Resolve answers an open request as Agent Focus would.
func (s *Server) Resolve(toolCallID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.pending, toolCallID)
}

func (s *Server) broadcast(msg any) {
	b, _ := json.Marshal(msg)
	s.mu.Lock()
	conns := make([]*websocket.Conn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	s.mu.Unlock()
	for _, c := range conns {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = c.Write(ctx, websocket.MessageText, b)
		cancel()
	}
}

func (s *Server) changed(id, status string) {
	s.Notify("_kiro/sessions/changed", map[string]any{
		"upserted": []map[string]any{{"sessionId": id, "status": status, "title": "t", "updatedAt": time.Now().UTC().Format(time.RFC3339Nano)}},
		"deleted":  []string{},
	})
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	q := r.URL.Query()
	if q.Get("token") != s.Token {
		c.Close(4001, "Invalid token")
		return
	}
	role := "observer"
	if q.Get("role") == "primary" {
		role = "primary"
	}
	s.mu.Lock()
	s.conns[c] = role
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.conns, c)
		s.mu.Unlock()
		c.CloseNow()
	}()
	for {
		_, data, err := c.Read(context.Background())
		if err != nil {
			return
		}
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(data, &msg) != nil || msg.Method == "" {
			continue
		}
		s.mu.Lock()
		s.calls = append(s.calls, Call{Method: msg.Method, Role: role, Params: msg.Params})
		s.mu.Unlock()
		s.handle(c, msg.ID, msg.Method, msg.Params)
	}
}

func (s *Server) reply(c *websocket.Conn, id json.RawMessage, result any, code int, text string) {
	if len(id) == 0 {
		return
	}
	msg := map[string]any{"jsonrpc": "2.0", "id": id}
	if code != 0 {
		msg["error"] = map[string]any{"code": code, "message": text}
	} else {
		msg["result"] = result
	}
	b, _ := json.Marshal(msg)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = c.Write(ctx, websocket.MessageText, b)
}

func (s *Server) handle(c *websocket.Conn, id json.RawMessage, method string, params json.RawMessage) {
	var p struct {
		SessionID  string `json:"sessionId"`
		ToolCallID string `json:"toolCallId"`
		Prompt     []struct {
			Text string `json:"text"`
		} `json:"prompt"`
	}
	_ = json.Unmarshal(params, &p)
	s.mu.Lock()
	before := s.before
	s.mu.Unlock()
	if before != nil {
		if code, text := before(method, p.SessionID); code != 0 {
			s.reply(c, id, nil, code, text)
			return
		}
	}
	switch method {
	case "initialize":
		s.reply(c, id, map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{"loadSession": true, "promptCapabilities": map[string]any{"image": s.Images}}}, 0, "")
	case "session/list":
		s.mu.Lock()
		list := append([]map[string]any{}, s.sessions...)
		s.mu.Unlock()
		s.reply(c, id, map[string]any{"sessions": list}, 0, "")
	case "session/load":
		s.reply(c, id, map[string]any{}, 0, "")
	case "session/prompt":
		cancel := make(chan struct{})
		s.mu.Lock()
		s.cancels[p.SessionID] = cancel
		s.mu.Unlock()
		text := ""
		if len(p.Prompt) > 0 {
			text = p.Prompt[0].Text
		}
		go func() {
			s.changed(p.SessionID, "in_progress")
			stop := "end_turn"
			if s.Prompt != nil {
				stop = s.Prompt(p.SessionID, text, cancel)
			}
			s.changed(p.SessionID, "idle")
			s.reply(c, id, map[string]any{"stopReason": stop}, 0, "")
		}()
	case "session/cancel":
		s.mu.Lock()
		if ch := s.cancels[p.SessionID]; ch != nil {
			close(ch)
			delete(s.cancels, p.SessionID)
		}
		s.mu.Unlock()
	case "_kiro/permission/respond", "_kiro/userInput/respond":
		s.mu.Lock()
		open := s.pending[p.ToolCallID]
		delete(s.pending, p.ToolCallID)
		s.mu.Unlock()
		if !open {
			s.reply(c, id, nil, -32001, "No pending permission for toolCallId: "+p.ToolCallID)
			return
		}
		s.reply(c, id, map[string]any{"success": true, "toolCallId": p.ToolCallID}, 0, "")
	default:
		s.reply(c, id, nil, -32601, "Method not found: "+strconv.Quote(method))
	}
}
