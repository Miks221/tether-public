// Package local serves the loopback entry of a node: /healthz (open),
// /local/hook and /local/rpc (bearer token read from the 0600 local.token
// file), plus routes the node adds such as /bridge.
//
// Requests whose Host header is not a loopback name are refused, so a web
// page that rebinds its DNS name to 127.0.0.1 cannot reach the entry.
package local

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strings"

	"github.com/Miks221/tether-public/internal/protocol"
)

const (
	MaxHookBody = 32 << 20 // postToolUse payloads may carry large tool output
	MaxRPCBody  = 1 << 20
)

// Backend is what the entry needs from the node.
type Backend interface {
	Health() any
	Hook(ctx context.Context, event string, payload json.RawMessage) (json.RawMessage, error)
	RPC(ctx context.Context, action string, args json.RawMessage) (any, error)
}

// Server is the loopback HTTP handler.
type Server struct {
	token   []byte
	backend Backend
	log     *slog.Logger
	mux     *http.ServeMux
}

// New builds the handler. token is the hex string written to local.token.
func New(token string, b Backend, log *slog.Logger) *Server {
	s := &Server{token: []byte(token), backend: b, log: log, mux: http.NewServeMux()}
	s.mux.HandleFunc("/healthz", s.healthz)
	s.mux.HandleFunc("/local/hook", s.authed(s.hook))
	s.mux.HandleFunc("/local/rpc", s.authed(s.rpc))
	return s
}

// Handle adds a route (the node uses it for /bridge and /local/events).
func (s *Server) Handle(pattern string, h http.Handler) { s.mux.Handle(pattern, h) }

// Authorized reports whether r carries the loopback token.
func (s *Server) Authorized(r *http.Request) bool {
	got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return ok && len(s.token) > 0 && subtle.ConstantTimeCompare([]byte(got), s.token) == 1
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !LoopbackHost(r.Host) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	s.mux.ServeHTTP(w, r)
}

// LoopbackHost reports whether a Host header names this machine's loopback.
func LoopbackHost(host string) bool {
	h := host
	if hh, _, err := net.SplitHostPort(host); err == nil {
		h = hh
	}
	h = strings.Trim(h, "[]")
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func (s *Server) authed(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !s.Authorized(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, s.backend.Health())
}

func (s *Server) hook(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Event   string          `json:"event"`
		Payload json.RawMessage `json:"payload"`
	}
	if !decodeBody(w, r, MaxHookBody, &body) {
		return
	}
	if len(body.Payload) == 0 {
		http.Error(w, "payload required", http.StatusBadRequest)
		return
	}
	reply, err := s.backend.Hook(r.Context(), body.Event, body.Payload)
	if err != nil || !json.Valid(reply) {
		reply = json.RawMessage(`{}`)
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(reply)
}

type rpcReply struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *protocol.Error `json:"error,omitempty"`
}

func (s *Server) rpc(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Action string          `json:"action"`
		Args   json.RawMessage `json:"args"`
	}
	if !decodeBody(w, r, MaxRPCBody, &body) {
		return
	}
	if body.Action == "" {
		http.Error(w, "action required", http.StatusBadRequest)
		return
	}
	result, err := s.backend.RPC(r.Context(), body.Action, body.Args)
	writeJSON(w, s.envelope(body.Action, result, err))
}

func (s *Server) envelope(action string, result any, err error) rpcReply {
	if err == nil {
		raw, merr := json.Marshal(result)
		if merr == nil {
			return rpcReply{OK: true, Result: raw}
		}
		err = merr
	}
	var pe *protocol.Error
	if errors.As(err, &pe) {
		return rpcReply{Error: pe}
	}
	s.log.Error("local rpc failed", "action", action, "err", err.Error())
	return rpcReply{Error: &protocol.Error{Code: protocol.CodeInternal}}
}

func decodeBody(w http.ResponseWriter, r *http.Request, limit int64, v any) bool {
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit)).Decode(v)
	if err == nil {
		return true
	}
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
	} else {
		http.Error(w, "malformed body", http.StatusBadRequest)
	}
	return false
}

func writeJSON(w http.ResponseWriter, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		http.Error(w, "internal", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(raw)
}
