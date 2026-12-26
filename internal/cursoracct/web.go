package cursoracct

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Endpoints are the hosts a web login and a health check talk to; tests
// point them at a local server.
type Endpoints struct {
	Web string // https://cursor.com
	API string // https://api2.cursor.sh
}

// DefaultEndpoints are the real hosts.
func DefaultEndpoints() Endpoints {
	return Endpoints{Web: "https://cursor.com", API: "https://api2.cursor.sh"}
}

const browserUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0.0.0 Safari/537.36"

// Client runs web logins and health checks.
type Client struct {
	HTTP  *http.Client
	EP    Endpoints
	Sleep func(context.Context, time.Duration) error
}

// NewClient talks to the real hosts.
func NewClient() *Client {
	return &Client{HTTP: &http.Client{Timeout: 30 * time.Second}, EP: DefaultEndpoints()}
}

func (c *Client) sleep(ctx context.Context, d time.Duration) error {
	if c.Sleep != nil {
		return c.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (c *Client) http() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 30 * time.Second}
}

// Pending is a web login waiting for approval in the browser. The verifier
// stays in this process.
type Pending struct {
	URL      string // open this in a browser signed in to the account
	uuid     string
	verifier string
}

// Begin prepares Cursor's own login page (the one `agent login` opens):
// approving it in a browser signed in to cursor.com hands this process a new
// session through the poll endpoint.
func (c *Client) Begin() (Pending, error) {
	verifier, challenge, err := pkce()
	if err != nil {
		return Pending{}, err
	}
	id, err := newUUID()
	if err != nil {
		return Pending{}, err
	}
	u := strings.TrimRight(c.EP.Web, "/") + "/loginDeepControl?challenge=" + url.QueryEscape(challenge) +
		"&uuid=" + url.QueryEscape(id) + "&mode=login&redirectTarget=cli"
	return Pending{URL: u, uuid: id, verifier: verifier}, nil
}

// ErrLoginTimeout: nobody approved the login in time.
var ErrLoginTimeout = errors.New("cursoracct: the login was not approved in time")

// Wait polls until the login is approved, ctx ends or limit passes.
func (c *Client) Wait(ctx context.Context, p Pending, limit time.Duration) (Session, error) {
	deadline := time.Now().Add(limit)
	delay := 1200 * time.Millisecond
	for time.Now().Before(deadline) {
		if err := c.sleep(ctx, delay); err != nil {
			return Session{}, err
		}
		if delay < 3*time.Second {
			delay += 400 * time.Millisecond
		}
		s, done, err := c.poll(ctx, p)
		if err != nil || done {
			return s, err
		}
	}
	return Session{}, ErrLoginTimeout
}

func (c *Client) poll(ctx context.Context, p Pending) (Session, bool, error) {
	u := strings.TrimRight(c.EP.API, "/") + "/auth/poll?uuid=" + url.QueryEscape(p.uuid) + "&verifier=" + url.QueryEscape(p.verifier)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return Session{}, false, err
	}
	req.Header.Set("User-Agent", browserUA)
	res, err := c.http().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return Session{}, false, ctx.Err()
		}
		return Session{}, false, nil // a dropped poll is retried
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusNotFound:
		return Session{}, false, nil // not approved yet
	case http.StatusOK:
	default:
		return Session{}, false, fmt.Errorf("cursoracct: the login poll answered %d", res.StatusCode)
	}
	var b struct {
		AccessToken  string `json:"accessToken"`
		RefreshToken string `json:"refreshToken"`
	}
	if json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&b) != nil || b.AccessToken == "" || b.RefreshToken == "" {
		return Session{}, false, errors.New("cursoracct: the login poll answered without a session")
	}
	s := Session{AccessToken: b.AccessToken, RefreshToken: b.RefreshToken}
	if err := s.Check(); err != nil {
		return Session{}, false, err
	}
	return s, true, nil
}

// Health is a token-free check of a session.
type Health struct {
	Status     string `json:"status"` // ok | rejected | expired | unknown
	Membership string `json:"membership,omitempty"`
	Email      string `json:"email,omitempty"`
}

// Check asks Cursor whether the session works and what plan it has; the
// email comes along when Cursor tells it.
func (c *Client) Check(ctx context.Context, s Session) Health {
	if s.Check() != nil {
		return Health{Status: "rejected"}
	}
	if exp := s.Expires(); !exp.IsZero() && !exp.After(time.Now()) {
		return Health{Status: "expired"}
	}
	h := Health{Status: "unknown"}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(c.EP.API, "/")+"/auth/full_stripe_profile", nil)
	if err != nil {
		return h
	}
	req.Header.Set("Authorization", "Bearer "+s.AccessToken)
	res, err := c.http().Do(req)
	if err != nil {
		return h
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return Health{Status: "rejected"}
	case http.StatusOK:
		var b struct {
			Membership string `json:"membershipType"`
		}
		_ = json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&b)
		h.Status, h.Membership = "ok", b.Membership
	default:
		return h
	}
	h.Email = c.email(ctx, s)
	return h
}

// email asks Cursor's auth service for the session's email, best-effort.
func (c *Client) email(ctx context.Context, s Session) string {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.EP.API, "/")+"/aiserver.v1.AuthService/GetEmail", strings.NewReader("{}"))
	if err != nil {
		return ""
	}
	req.Header.Set("Authorization", "Bearer "+s.AccessToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connect-Protocol-Version", "1")
	res, err := c.http().Do(req)
	if err != nil {
		return ""
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return ""
	}
	var b struct {
		Email string `json:"email"`
	}
	if json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&b) != nil || !strings.Contains(b.Email, "@") {
		return ""
	}
	return strings.TrimSpace(b.Email)
}

func pkce() (verifier, challenge string, err error) {
	buf := make([]byte, 32)
	if _, err = rand.Read(buf); err != nil {
		return "", "", err
	}
	verifier = base64.RawURLEncoding.EncodeToString(buf)
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:]), nil
}

func newUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:]), nil
}
