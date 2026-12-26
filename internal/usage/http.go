package usage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const maxBody = 1 << 20

// httpClient refuses redirects so a token is not forwarded to another host.
func httpClient(c *http.Client) *http.Client {
	if c != nil {
		return c
	}
	return &http.Client{
		Timeout: 15 * time.Second,
		// no environment proxy: a TLS-intercepting proxy would see the bearer
		Transport:     &http.Transport{Proxy: nil},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

type statusError struct{ code int }

func (e *statusError) Error() string { return "http " + strconv.Itoa(e.code) }

// allowedEndpoint is https, or http on the loopback names tests use.
// A token is never sent anywhere else.
func allowedEndpoint(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return false
	}
	switch u.Scheme {
	case "https":
		return true
	case "http":
		switch u.Hostname() {
		case "127.0.0.1", "localhost", "::1":
			return true
		}
	}
	return false
}

func joinURL(base, path string) string {
	return strings.TrimRight(base, "/") + "/" + strings.TrimLeft(path, "/")
}

// doJSON sends body and decodes a JSON reply. The error is a status or a
// transport failure; the reply body is never part of it.
func doJSON(ctx context.Context, client *http.Client, method, rawURL, token string, headers map[string]string, body []byte, out any) error {
	if !allowedEndpoint(rawURL) {
		return errRefused
	}
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, rdr)
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := httpClient(client).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return err
	}
	if len(data) > maxBody {
		return errors.New("usage: reply too large")
	}
	if resp.StatusCode/100 != 2 {
		return &statusError{code: resp.StatusCode}
	}
	if out != nil && len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return err
		}
	}
	return nil
}

// errRefused is an endpoint this package will not call.
var errRefused = errors.New("usage: endpoint refused")

func faultOf(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, errRefused) {
		return ErrUnsupported
	}
	var se *statusError
	if errors.As(err, &se) {
		if se.code == http.StatusUnauthorized || se.code == http.StatusForbidden {
			return ErrRejected
		}
		return ErrNetwork
	}
	return ErrNetwork
}

// flex accepts a JSON number or a numeric string and ignores anything else.
type flex struct {
	V  float64
	OK bool
}

func (f *flex) UnmarshalJSON(b []byte) error {
	f.OK = false
	b = bytes.TrimSpace(b)
	if len(b) == 0 || string(b) == "null" {
		return nil
	}
	if b[0] == '"' {
		var s string
		if json.Unmarshal(b, &s) != nil {
			return nil
		}
		n, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
			return nil
		}
		f.V, f.OK = n, true
		return nil
	}
	var n float64
	if json.Unmarshal(b, &n) != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		return nil
	}
	f.V, f.OK = n, true
	return nil
}

// parseWhen accepts RFC3339, a numeric string, or a number. A value above
// 1e12 is milliseconds; anything smaller is seconds.
func parseWhen(b json.RawMessage) (time.Time, bool) {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || string(b) == "null" {
		return time.Time{}, false
	}
	if b[0] == '"' {
		var s string
		if json.Unmarshal(b, &s) != nil {
			return time.Time{}, false
		}
		s = strings.TrimSpace(s)
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return t.UTC(), true
		}
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			return t.UTC(), true
		}
		n, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return time.Time{}, false
		}
		return unixFlex(n)
	}
	var n float64
	if json.Unmarshal(b, &n) != nil {
		return time.Time{}, false
	}
	return unixFlex(n)
}

func unixFlex(n float64) (time.Time, bool) {
	if n <= 0 || math.IsNaN(n) || math.IsInf(n, 0) {
		return time.Time{}, false
	}
	if n > 1e12 {
		sec := int64(n / 1000)
		ms := int64(n) % 1000
		return time.Unix(sec, ms*int64(time.Millisecond)).UTC(), true
	}
	sec, frac := math.Modf(n)
	return time.Unix(int64(sec), int64(frac*1e9)).UTC(), true
}

func nowOf(fn func() time.Time) time.Time {
	if fn == nil {
		return time.Now().UTC()
	}
	return fn().UTC()
}
