package mail

// Webhook wakes (design D10): a cloud participant with a webhook is sent
// one HTTPS POST when it has new mail and no wake it has not answered. The
// request names message ids and how many wait, never who wrote or what.
// Ten minutes later, if the mail is still not taken, it is woken once more;
// then not again until it calls inbox. A message is in at most two wakes,
// and mail that came back after a lease ran out wakes nobody. Failures are
// not retried; the log names the host and a fixed category only.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Miks221/tether-public/internal/config"
)

// Webhook is one participant's webhook, read from its credential file.
type Webhook struct {
	Participant string
	URL         string
	Bearer      string
	Proxy       string
}

// rewakeAfter is how long after a wake an untaken mail wakes again.
const rewakeAfter = 10 * time.Minute

// LoadWebhooks reads each webhook's credential file from dir (the
// systemd credentials directory, or credentials_dir): JSON {"url",
// "bearer"}, readable by its owner only. Any other mode refuses them all.
func LoadWebhooks(cfg []config.MailboxWebhook, dir string) ([]Webhook, error) {
	var out []Webhook
	for _, w := range cfg {
		if dir == "" {
			return nil, errors.New("mail: webhooks are configured but there is no credentials directory ($CREDENTIALS_DIRECTORY or credentials_dir)")
		}
		p := filepath.Join(dir, w.Credential)
		fi, err := os.Stat(p)
		if err != nil {
			return nil, fmt.Errorf("mail: webhook credential %s: %w", w.Credential, err)
		}
		if fi.Mode().Perm()&0o077 != 0 {
			return nil, fmt.Errorf("mail: webhook credential %s may be read by others (mode %v); make it 0600 or 0400", w.Credential, fi.Mode().Perm())
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return nil, fmt.Errorf("mail: webhook credential %s: %w", w.Credential, err)
		}
		var c struct {
			URL    string `json:"url"`
			Bearer string `json:"bearer"`
		}
		if err := json.Unmarshal(raw, &c); err != nil {
			return nil, fmt.Errorf("mail: webhook credential %s is not JSON {\"url\",\"bearer\"}", w.Credential)
		}
		u, err := url.Parse(c.URL)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
			return nil, fmt.Errorf("mail: webhook credential %s: url must be https:// with a host", w.Credential)
		}
		out = append(out, Webhook{Participant: w.Participant, URL: c.URL, Bearer: c.Bearer, Proxy: w.Proxy})
	}
	return out, nil
}

// Waker sends the wakes, one at a time.
type Waker struct {
	s      *Store
	hooks  map[string]Webhook
	client func(w Webhook) *http.Client
	logf   func(msg string, args ...any)
}

// NewWaker prepares the webhook wakes. client, when set, replaces the HTTP
// client (tests); otherwise each webhook gets one with its proxy, a 10
// second timeout and no redirects.
func NewWaker(s *Store, hooks []Webhook, client *http.Client, logf func(string, ...any)) *Waker {
	w := &Waker{s: s, hooks: map[string]Webhook{}, logf: logf}
	for _, h := range hooks {
		w.hooks[h.Participant] = h
	}
	if client != nil {
		w.client = func(Webhook) *http.Client { return client }
	} else {
		w.client = webhookClient
	}
	if w.logf == nil {
		w.logf = func(string, ...any) {}
	}
	return w
}

func webhookClient(w Webhook) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil // never the environment's
	if w.Proxy != "" {
		if u, err := url.Parse(w.Proxy); err == nil {
			tr.Proxy = http.ProxyURL(u)
		}
	}
	return &http.Client{
		Transport:     tr,
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// Has reports whether name has a webhook.
func (w *Waker) Has(name string) bool {
	_, ok := w.hooks[name]
	return ok
}

// Run sends wakes until ctx ends: whenever the store changes, and every
// tick for the second wake.
func (w *Waker) Run(ctx context.Context, tick time.Duration) {
	if len(w.hooks) == 0 {
		return
	}
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		w.Once(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-w.s.kick:
		}
	}
}

// Once looks at every webhook participant and sends what is due.
func (w *Waker) Once(ctx context.Context) {
	for name, h := range w.hooks {
		ids, pending, err := w.s.dueWake(name)
		if err != nil {
			w.logf("mail wake: reading failed", "participant", name, "err", err.Error())
			continue
		}
		if len(ids) == 0 {
			continue
		}
		status := w.send(ctx, h, ids, pending)
		if err := w.s.setWakeStatus(name, status); err != nil {
			w.logf("mail wake: recording failed", "participant", name, "err", err.Error())
		}
	}
}

func (w *Waker) send(ctx context.Context, h Webhook, ids []string, pending int) string {
	body, _ := json.Marshal(map[string]any{"event": "tether.mail", "ids": ids, "pending": pending})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.URL, bytes.NewReader(body))
	if err != nil {
		return "other"
	}
	req.Header.Set("Content-Type", "application/json")
	if h.Bearer != "" {
		req.Header.Set("Authorization", "Bearer "+h.Bearer)
	}
	host := req.URL.Hostname()
	resp, err := w.client(h).Do(req)
	status := "ok"
	switch {
	case err != nil:
		status = errorCategory(err)
	default:
		io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		switch {
		case resp.StatusCode >= 500:
			status = "status_5xx"
		case resp.StatusCode >= 400:
			status = "status_4xx"
		case resp.StatusCode >= 300:
			status = "other"
		}
	}
	if status == "ok" {
		w.logf("mail wake sent", "participant", h.Participant, "host", host, "ids", len(ids))
	} else {
		w.logf("mail wake failed", "participant", h.Participant, "host", host, "error", status)
	}
	return status
}

// errorCategory names what went wrong without the error's text.
func errorCategory(err error) string {
	var ne net.Error
	switch {
	case errors.As(err, &ne) && ne.Timeout(), errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case strings.Contains(err.Error(), "connection refused"):
		return "refused"
	case strings.Contains(err.Error(), "tls") || strings.Contains(err.Error(), "x509") || strings.Contains(err.Error(), "certificate"):
		return "tls"
	}
	return "other"
}

// dueWake decides one participant's wake and, when one is due, records it
// (the messages' wakes, the day's count, the state) before it is sent: a
// wake goes out once even if sending fails. It returns the ids to name and
// how many messages can be taken.
func (s *Store) dueWake(name string) ([]string, int, error) {
	now := s.now()
	var ids []string
	pending := 0
	err := s.tx(func(tx *sql.Tx) error {
		var state string
		var sent sql.NullInt64
		err := tx.QueryRow(`SELECT state, sent_at FROM wake WHERE participant = ?`, name).Scan(&state, &sent)
		if errors.Is(err, sql.ErrNoRows) {
			state = "idle"
		} else if err != nil {
			return err
		}
		next := ""
		switch state {
		case "idle":
			next = "woken"
		case "woken":
			if sent.Valid && now.UnixMilli()-sent.Int64 >= rewakeAfter.Milliseconds() {
				next = "awaiting"
			}
		}
		if next == "" {
			return nil
		}
		ms := now.UnixMilli()
		rows, err := tx.Query(`SELECT id FROM messages WHERE to_name = ? AND held = 0 AND first_delivered_at IS NULL AND wakes < 2
		    AND (state = 'pending' OR (state = 'claimed' AND lease_until <= ?)) ORDER BY created_at, id LIMIT 50`, name, ms)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		rows.Close()
		if len(ids) == 0 {
			return nil
		}
		day := s.day(now)
		var wakes int
		if err := tx.QueryRow(`SELECT COALESCE((SELECT wakes FROM counters WHERE participant = ? AND day = ?), 0)`, name, day).Scan(&wakes); err != nil {
			return err
		}
		if wakes >= s.lim.WakesPerDay {
			ids = nil
			return nil
		}
		if err := tx.QueryRow(`SELECT COUNT(*) FROM messages WHERE to_name = ? AND held = 0 AND (state = 'pending' OR (state = 'claimed' AND lease_until <= ?))`, name, ms).Scan(&pending); err != nil {
			return err
		}
		for _, id := range ids {
			if _, err := tx.Exec(`UPDATE messages SET wakes = wakes + 1 WHERE id = ?`, id); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(`INSERT INTO counters(participant, day, wakes) VALUES(?, ?, 1) ON CONFLICT(participant, day) DO UPDATE SET wakes = wakes + 1`, name, day); err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO wake(participant, state, sent_at) VALUES(?, ?, ?) ON CONFLICT(participant) DO UPDATE SET state = excluded.state, sent_at = excluded.sent_at`, name, next, ms)
		return err
	})
	if err != nil {
		return nil, 0, err
	}
	return ids, pending, nil
}

func (s *Store) setWakeStatus(name, status string) error {
	return s.tx(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE wake SET last_status = ? WHERE participant = ?`, status, name)
		return err
	})
}
