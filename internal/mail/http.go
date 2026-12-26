package mail

// The participants' entry (the unix socket nginx brings
// mail.relay.example.com to): /mcp for the participants' keys, /mail/v1/ for
// the machines' watch tokens, /healthz for anyone. Every refused key gets
// the same 401 with the same body, and keys never reach a log.

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxMCPBody  = 256 << 10
	maxMarkBody = 64 << 10
)

// unauthorizedBody is the one answer to any refused key.
const unauthorizedBody = `{"error":"unauthorized"}`

// Entry serves the participants' socket.
type Entry struct {
	s    *Store
	mcp  http.Handler
	log  *slog.Logger
	rate *limiter
}

// NewEntry builds the participants' entry.
func NewEntry(s *Store, version string, log *slog.Logger) *Entry {
	if log == nil {
		log = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	return &Entry{s: s, mcp: newMCPHandler(s, version, log), log: log, rate: newLimiter(s.lim.RequestsPerMinute)}
}

func (e *Entry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/mcp":
		e.serveMCP(w, r)
	case "/healthz":
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		io.WriteString(w, "ok\n")
	default:
		if !strings.HasPrefix(r.URL.Path, "/mail/v1/") {
			http.NotFound(w, r)
			return
		}
		// every path under /mail/v1/ takes the watch token first: anything
		// else gets the same 401, whatever the path or the method
		machine, _, ok := e.machine(w, r)
		if !ok {
			return
		}
		switch r.URL.Path {
		case "/mail/v1/watch":
			e.serveWatch(w, r, machine)
		case "/mail/v1/mark":
			e.serveMark(w, r, machine)
		case "/mail/v1/pool":
			e.servePool(w, r, machine)
		default:
			http.NotFound(w, r)
		}
	}
}

func unauthorized(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("WWW-Authenticate", `Bearer`)
	w.WriteHeader(http.StatusUnauthorized)
	io.WriteString(w, unauthorizedBody)
}

// bearer returns the key of "Authorization: Bearer <key>" (the scheme in
// any case, as HTTP allows).
func bearer(r *http.Request) string {
	v := r.Header.Get("Authorization")
	if len(v) > len("Bearer ") && strings.EqualFold(v[:len("Bearer ")], "Bearer ") {
		return strings.TrimSpace(v[len("Bearer "):])
	}
	return ""
}

func (e *Entry) serveMCP(w http.ResponseWriter, r *http.Request) {
	if r.URL.RawQuery != "" || r.URL.ForceQuery {
		unauthorized(w)
		return
	}
	key, alt := bearer(r), strings.TrimSpace(r.Header.Get("X-Api-Key"))
	switch {
	case key == "" && alt == "":
		unauthorized(w)
		return
	case key != "" && alt != "" && key != alt:
		unauthorized(w)
		return
	case key == "":
		key = alt
	}
	if !ValidKey(KeyPrefix, key) {
		unauthorized(w)
		return
	}
	h := KeyHash(key)
	p, err := e.s.ByKey(h)
	if err != nil {
		if !errors.Is(err, ErrUnknown) {
			e.log.Error("mail entry: roster lookup failed", "err", err.Error())
		}
		unauthorized(w)
		return
	}
	if !e.rate.allow(h, e.s.now()) {
		http.Error(w, `{"error":"rate_limited"}`, http.StatusTooManyRequests)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxMCPBody)
	r.Header.Set("Authorization", "Bearer "+key)
	r.Header.Del("X-Api-Key")
	if a := r.Header.Get("Accept"); !strings.Contains(a, "application/json") || !strings.Contains(a, "text/event-stream") {
		r.Header.Set("Accept", "application/json, text/event-stream")
	}
	ctx := withCaller(r.Context(), caller{name: p.Name, keyHash: h, req: r.Context()})
	e.mcp.ServeHTTP(w, r.WithContext(ctx))
}

// machine returns the machine whose watch token the request carries, or
// answers 401.
func (e *Entry) machine(w http.ResponseWriter, r *http.Request) (string, string, bool) {
	key := bearer(r)
	if r.Header.Get("X-Api-Key") != "" || !ValidKey(WatchPrefix, key) {
		unauthorized(w)
		return "", "", false
	}
	h := KeyHash(key)
	m, err := e.s.MachineByToken(h)
	if err != nil {
		if !errors.Is(err, ErrUnknown) {
			e.log.Error("mail entry: token lookup failed", "err", err.Error())
		}
		unauthorized(w)
		return "", "", false
	}
	if !e.rate.allow(h, e.s.now()) {
		http.Error(w, `{"error":"rate_limited"}`, http.StatusTooManyRequests)
		return "", "", false
	}
	return m, h, true
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func badRequest(w http.ResponseWriter, msg string) {
	writeJSON(w, http.StatusBadRequest, map[string]string{"error": CodeBadRequest, "message": msg})
}

func (e *Entry) serveWatch(w http.ResponseWriter, r *http.Request, machine string) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	cursor := q.Get("cursor")
	wait := 0
	if v := q.Get("wait"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > 50 {
			badRequest(w, "wait is 0-50 seconds")
			return
		}
		wait = n
	}
	if len(cursor) > 64 {
		badRequest(w, "cursor is the one the last answer gave")
		return
	}
	view, err := e.s.Watch(r.Context(), machine, cursor, time.Duration(wait)*time.Second)
	if err != nil {
		if r.Context().Err() == nil {
			e.log.Error("mail watch failed", "machine", machine, "err", err.Error())
			http.Error(w, `{"error":"unavailable"}`, http.StatusServiceUnavailable)
		}
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (e *Entry) serveMark(w http.ResponseWriter, r *http.Request, machine string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var in struct {
		Action string   `json:"action"`
		Req    string   `json:"req"`
		IDs    []string `json:"ids"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxMarkBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		badRequest(w, "the body is {\"action\",\"req\",\"ids\"}")
		return
	}
	res, err := e.s.Mark(r.Context(), machine, in.Action, in.Req, in.IDs)
	if err != nil {
		var me *Error
		switch {
		case errors.As(err, &me):
			badRequest(w, me.Msg)
		case r.Context().Err() != nil:
		default:
			e.log.Error("mail mark failed", "machine", machine, "err", err.Error())
			http.Error(w, `{"error":"unavailable"}`, http.StatusServiceUnavailable)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": res})
}

// limiter allows n requests a minute per key (a token bucket).
type limiter struct {
	mu      sync.Mutex
	perMin  float64
	buckets map[string]*bucket
}

type bucket struct {
	tokens float64
	last   time.Time
}

func newLimiter(perMinute int) *limiter {
	return &limiter{perMin: float64(perMinute), buckets: map[string]*bucket{}}
}

func (l *limiter) allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.buckets[key]
	if b == nil {
		if len(l.buckets) >= 10000 {
			clear(l.buckets)
		}
		b = &bucket{tokens: l.perMin, last: now}
		l.buckets[key] = b
	}
	b.tokens = min(l.perMin, b.tokens+now.Sub(b.last).Minutes()*l.perMin)
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}
