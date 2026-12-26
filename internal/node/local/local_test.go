package local

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/protocol"
)

// token is a fixture bearer value of the real shape (64 hex chars).
var token = strings.Repeat("0123456789abcdef", 4)

type fakeBackend struct {
	hookEvent   string
	hookPayload string
	rpcAction   string
	rpcArgs     string
	rpcResult   any
	rpcErr      error
}

func (f *fakeBackend) Health() any { return map[string]any{"ok": true, "version": "t"} }

func (f *fakeBackend) Hook(_ context.Context, event string, payload json.RawMessage) (json.RawMessage, error) {
	f.hookEvent, f.hookPayload = event, string(payload)
	if event == "stop" {
		return json.RawMessage(`{"followup_message":"继续"}`), nil
	}
	return json.RawMessage(`{}`), nil
}

func (f *fakeBackend) RPC(_ context.Context, action string, args json.RawMessage) (any, error) {
	f.rpcAction, f.rpcArgs = action, string(args)
	return f.rpcResult, f.rpcErr
}

func do(t *testing.T, h http.Handler, method, path, auth, body string, mutate ...func(*http.Request)) (int, string) {
	t.Helper()
	req := httptest.NewRequest(method, "http://127.0.0.1:7421"+path, strings.NewReader(body))
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	for _, m := range mutate {
		m(req)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	raw, _ := io.ReadAll(rec.Body)
	return rec.Code, string(raw)
}

func newServer(b Backend) *Server {
	return New(token, b, slog.New(slog.NewJSONHandler(io.Discard, nil)))
}

func TestHealthzNeedsNoToken(t *testing.T) {
	code, body := do(t, newServer(&fakeBackend{}), "GET", "/healthz", "", "")
	if code != 200 || !strings.Contains(body, `"ok":true`) {
		t.Fatalf("%d %s", code, body)
	}
}

func TestTokenIsRequired(t *testing.T) {
	s := newServer(&fakeBackend{})
	for _, auth := range []string{"", "Bearer nope", "Bearer " + token[:63], "Basic " + token, token} {
		if code, _ := do(t, s, "POST", "/local/hook", auth, `{"event":"stop","payload":{}}`); code != http.StatusUnauthorized {
			t.Fatalf("auth %q: want 401, got %d", auth, code)
		}
		if code, _ := do(t, s, "POST", "/local/rpc", auth, `{"action":"cursor.status"}`); code != http.StatusUnauthorized {
			t.Fatalf("rpc auth %q: want 401, got %d", auth, code)
		}
	}
}

func TestHookForwardsEventAndReturnsReplyVerbatim(t *testing.T) {
	b := &fakeBackend{}
	code, body := do(t, newServer(b), "POST", "/local/hook", "Bearer "+token, `{"event":"stop","payload":{"conversation_id":"c1","status":"completed"}}`)
	if code != 200 || body != `{"followup_message":"继续"}` {
		t.Fatalf("%d %s", code, body)
	}
	if b.hookEvent != "stop" || !strings.Contains(b.hookPayload, `"conversation_id":"c1"`) {
		t.Fatalf("backend saw %q %q", b.hookEvent, b.hookPayload)
	}
	if code, _ := do(t, newServer(b), "POST", "/local/hook", "Bearer "+token, `{"event":"stop","payload":`); code != http.StatusBadRequest {
		t.Fatalf("malformed hook body: %d", code)
	}
}

func TestRPCEnvelope(t *testing.T) {
	b := &fakeBackend{rpcResult: map[string]bool{"running": true}}
	s := newServer(b)
	code, body := do(t, s, "POST", "/local/rpc", "Bearer "+token, `{"action":"cursor.status","args":{"x":1}}`)
	if code != 200 || body != `{"ok":true,"result":{"running":true}}` {
		t.Fatalf("%d %s", code, body)
	}
	if b.rpcAction != "cursor.status" || b.rpcArgs != `{"x":1}` {
		t.Fatalf("backend saw %q %q", b.rpcAction, b.rpcArgs)
	}
	b.rpcErr = protocol.NewError(protocol.CodeUnavailable, "bridge not connected")
	_, body = do(t, s, "POST", "/local/rpc", "Bearer "+token, `{"action":"conversation.send","args":{"text":"x"}}`)
	if body != `{"ok":false,"error":{"code":"unavailable","message":"bridge not connected"}}` {
		t.Fatalf("protocol error: %s", body)
	}
	b.rpcErr = errors.New("disk on fire at /secret/path")
	_, body = do(t, s, "POST", "/local/rpc", "Bearer "+token, `{"action":"conversation.send"}`)
	if body != `{"ok":false,"error":{"code":"internal"}}` || strings.Contains(body, "secret") {
		t.Fatalf("internal errors must not leak details: %s", body)
	}
	if code, _ := do(t, s, "POST", "/local/rpc", "Bearer "+token, `{"args":{}}`); code != http.StatusBadRequest {
		t.Fatalf("missing action: %d", code)
	}
}

func TestOnlyLoopbackHostsAndRightMethods(t *testing.T) {
	s := newServer(&fakeBackend{})
	rebind := func(r *http.Request) { r.Host = "evil.example:7421" }
	if code, _ := do(t, s, "POST", "/local/rpc", "Bearer "+token, `{"action":"x"}`, rebind); code != http.StatusForbidden {
		t.Fatalf("foreign Host header: want 403, got %d", code)
	}
	for _, host := range []string{"localhost:7421", "[::1]:7421", "127.0.0.1"} {
		h := host
		if code, _ := do(t, s, "GET", "/healthz", "", "", func(r *http.Request) { r.Host = h }); code != 200 {
			t.Fatalf("host %s refused: %d", h, code)
		}
	}
	if code, _ := do(t, s, "GET", "/local/hook", "Bearer "+token, ""); code != http.StatusMethodNotAllowed {
		t.Fatalf("GET hook: %d", code)
	}
	if code, _ := do(t, s, "GET", "/nope", "", ""); code != http.StatusNotFound {
		t.Fatalf("unknown path: %d", code)
	}
}

func TestBodyLimit(t *testing.T) {
	s := newServer(&fakeBackend{})
	big := `{"action":"x","args":{"t":"` + strings.Repeat("a", MaxRPCBody) + `"}}`
	if code, _ := do(t, s, "POST", "/local/rpc", "Bearer "+token, big); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized rpc body: %d", code)
	}
}

func TestExtraRoutes(t *testing.T) {
	s := newServer(&fakeBackend{})
	s.Handle("/bridge", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(299) }))
	if code, _ := do(t, s, "GET", "/bridge", "", ""); code != 299 {
		t.Fatalf("extra route not served: %d", code)
	}
}
