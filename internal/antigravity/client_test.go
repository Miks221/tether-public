package antigravity

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestClientLoopbackOnly(t *testing.T) {
	token := "tok-loop-xxxxxxxxxxxxxxx"
	var saw string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		saw = r.Header.Get(csrfHdr)
		if r.URL.Path != rpcPath+"GetStatus" {
			t.Errorf("path %s", r.URL.Path)
		}
		io.WriteString(w, `{}`)
	}))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	_, portStr, _ := net.SplitHostPort(u.Host)
	var port int
	for _, c := range portStr {
		port = port*10 + int(c-'0')
	}

	c := NewClient(port, token, time.Second)
	if err := c.Call(context.Background(), "GetStatus", map[string]any{}, &map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if saw != token {
		t.Fatalf("csrf header %q", saw)
	}
	if c.hc.Transport.(*http.Transport).Proxy != nil {
		t.Fatal("proxy must be nil")
	}

	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://example.com/", http.StatusFound)
	}))
	t.Cleanup(redir.Close)
	ru, _ := url.Parse(redir.URL)
	_, rp, _ := net.SplitHostPort(ru.Host)
	var rport int
	for _, c := range rp {
		rport = rport*10 + int(c-'0')
	}
	err := NewClient(rport, token, time.Second).Call(context.Background(), "GetStatus", struct{}{}, nil)
	if err == nil || strings.Contains(err.Error(), "example.com") {
		t.Fatalf("redirect: %v", err)
	}
}

func TestClientErrorsCarryNoBody(t *testing.T) {
	token := "tok-secret-csrf-xxxxxxxxx"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, `{"code":"internal","message":"the secret body `+token+` and user prompt"}`)
	}))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	_, portStr, _ := net.SplitHostPort(u.Host)
	port := 0
	for _, c := range portStr {
		port = port*10 + int(c-'0')
	}
	err := NewClient(port, token, time.Second).Call(context.Background(), "SendUserCascadeMessage", struct{}{}, nil)
	if err == nil {
		t.Fatal("expected error")
	}
	s := err.Error()
	if strings.Contains(s, token) || strings.Contains(s, "secret") || strings.Contains(s, "user prompt") || strings.Contains(s, "the secret") {
		t.Fatalf("error leaked body: %s", s)
	}
	if !strings.Contains(s, "SendUserCascadeMessage") || !strings.Contains(s, "500") {
		t.Fatalf("want method and status: %s", s)
	}
	if !strings.Contains(s, "internal") {
		t.Fatalf("want connect code: %s", s)
	}
	_ = json.RawMessage(nil)
}

func parsePort(t *testing.T, raw string) int {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	_, p, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, c := range p {
		n = n*10 + int(c-'0')
	}
	return n
}
