// Package webpush sends Web Push messages from the node to the push services
// of the PWA's browsers: the VAPID key pair (vapid.json, 0600; besides the
// public key it leaves the config directory only sealed in the account pool,
// when the account roster shares it among the owner's computers), the subscriptions
// devices registered (push.json, 0600), and the sender. A confirmation's
// payload carries a type, a request id, a state and a count; a
// conversation's (done, error, ask) adds its host, id and title and the
// computer's name and id, never a message, a card's words or an error.
// Payloads are encrypted for the subscribing browser (RFC 8291).
package webpush

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	wp "github.com/SherClockHolmes/webpush-go"

	"github.com/Miks221/tether-public/internal/fsutil"
)

// Keys is the VAPID key pair, base64url as the push services expect.
type Keys struct {
	Public  string `json:"public"`
	Private string `json:"private"`
}

// ErrNoKeys: push is enabled but `tether push init` was never run.
var ErrNoKeys = errors.New("webpush: no VAPID keys (run tether push init)")

// Init returns the key pair at path, creating it (0600) when missing.
func Init(path string) (Keys, bool, error) {
	if k, err := LoadKeys(path); err == nil {
		return k, false, nil
	} else if !errors.Is(err, ErrNoKeys) {
		return Keys{}, false, err
	}
	priv, pub, err := wp.GenerateVAPIDKeys()
	if err != nil {
		return Keys{}, false, fmt.Errorf("webpush: generate keys: %w", err)
	}
	k := Keys{Public: pub, Private: priv}
	raw, err := json.Marshal(k)
	if err != nil {
		return Keys{}, false, fmt.Errorf("webpush: encode keys: %w", err)
	}
	if err := fsutil.WriteFileAtomic(path, raw, 0o600); err != nil {
		return Keys{}, false, fmt.Errorf("webpush: save keys: %w", err)
	}
	return k, true, nil
}

// Replace writes k at path (0600) in place of the key pair there, which is
// kept beside it as <path>.bak-<unix seconds>; nothing changes when the
// pair there is k already.
func Replace(path string, k Keys, now time.Time) error {
	if !ValidPair(k) {
		return errors.New("webpush: not a key pair")
	}
	if old, err := LoadKeys(path); err == nil {
		if old == k {
			return nil
		}
		raw, _ := json.Marshal(old)
		if err := fsutil.WriteFileAtomic(fmt.Sprintf("%s.bak-%d", path, now.Unix()), raw, 0o600); err != nil {
			return fmt.Errorf("webpush: back up keys: %w", err)
		}
	}
	raw, err := json.Marshal(k)
	if err != nil {
		return fmt.Errorf("webpush: encode keys: %w", err)
	}
	if err := fsutil.WriteFileAtomic(path, raw, 0o600); err != nil {
		return fmt.Errorf("webpush: save keys: %w", err)
	}
	return nil
}

// ValidPair reports whether k is a P-256 key pair: the private key, base64url,
// gives the public key, uncompressed and base64url.
func ValidPair(k Keys) bool {
	priv, err1 := base64.RawURLEncoding.DecodeString(strings.TrimRight(k.Private, "="))
	pub, err2 := base64.RawURLEncoding.DecodeString(strings.TrimRight(k.Public, "="))
	if err1 != nil || err2 != nil {
		return false
	}
	key, err := ecdh.P256().NewPrivateKey(priv)
	return err == nil && bytes.Equal(key.PublicKey().Bytes(), pub)
}

// LoadKeys reads the key pair.
func LoadKeys(path string) (Keys, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Keys{}, ErrNoKeys
	}
	if err != nil {
		return Keys{}, fmt.Errorf("webpush: read keys: %w", err)
	}
	if runtime.GOOS != "windows" {
		if info, err := os.Stat(path); err == nil && info.Mode().Perm()&0o077 != 0 {
			return Keys{}, fmt.Errorf("webpush: %s is readable by others (mode %v); chmod 600 it", path, info.Mode().Perm())
		}
	}
	var k Keys
	if err := json.Unmarshal(raw, &k); err != nil || k.Public == "" || k.Private == "" {
		return Keys{}, fmt.Errorf("webpush: %s is not a key pair", path)
	}
	return k, nil
}

// Subscription is one browser's registration for one device.
type Subscription struct {
	Device   string `json:"device"`
	Endpoint string `json:"endpoint"`
	P256dh   string `json:"p256dh"`
	Auth     string `json:"auth"`
	Added    int64  `json:"added"` // unix ms
	// Mute are the pushes this browser turned off (Kinds).
	Mute []string `json:"mute,omitempty"`
}

// The kinds of push a subscription can turn off.
const (
	KindDone   = "done"   // a turn ended normally and nothing waits in the queue
	KindError  = "error"  // a stop automatic handling did not take care of
	KindAsk    = "ask"    // a question, an approval or a model's terms wait
	KindNotice = "notice" // a read-only notice was added
)

// Kinds are those pushes, in their order: conversation kinds, then notice.
var Kinds = []string{KindDone, KindError, KindAsk, KindNotice}

// Muted reports whether s turned off pushes of kind.
func (s Subscription) Muted(kind string) bool {
	for _, k := range s.Mute {
		if k == kind {
			return true
		}
	}
	return false
}

// NormMute is mute checked and in Kinds order without repeats; an unknown
// word is an error.
func NormMute(mute []string) ([]string, error) {
	if len(mute) > len(Kinds)*2 {
		return nil, errors.New("too many muted kinds")
	}
	on := map[string]bool{}
	for _, k := range mute {
		known := false
		for _, kind := range Kinds {
			known = known || k == kind
		}
		if !known {
			return nil, fmt.Errorf("unknown push kind %q", k)
		}
		on[k] = true
	}
	var out []string
	for _, kind := range Kinds {
		if on[kind] {
			out = append(out, kind)
		}
	}
	return out, nil
}

// MaxPerDevice bounds the subscriptions one device keeps (one per browser).
const MaxPerDevice = 4

// pushHosts are the push services a subscription may point at; anything
// else is refused so a device cannot make the node post to arbitrary hosts.
var pushHosts = []string{"push.apple.com", "fcm.googleapis.com", "push.services.mozilla.com", "notify.windows.com"}

// CheckEndpoint accepts https URLs on a known push service, default port.
func CheckEndpoint(raw string) error {
	if len(raw) > 2048 {
		return errors.New("endpoint too long")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" || u.Host == "" {
		return errors.New("endpoint must be an https URL without port or user")
	}
	host := strings.ToLower(u.Hostname())
	if net.ParseIP(host) != nil {
		return errors.New("endpoint host must be a name")
	}
	for _, h := range pushHosts {
		if host == h || strings.HasSuffix(host, "."+h) {
			return nil
		}
	}
	return fmt.Errorf("endpoint host %s is not a known push service", host)
}

func checkKey(name, v string, min, max int) error {
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(v, "="))
	if err != nil || len(b) < min || len(b) > max {
		return fmt.Errorf("%s is not a valid key", name)
	}
	return nil
}

// Subs is the subscription store.
type Subs struct {
	path string
	mu   sync.Mutex
	list []Subscription
}

// OpenSubs loads path (missing = empty).
func OpenSubs(path string) (*Subs, error) {
	s := &Subs{path: path}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("webpush: read subscriptions: %w", err)
	}
	if err := json.Unmarshal(raw, &s.list); err != nil {
		return nil, fmt.Errorf("webpush: parse subscriptions: %w", err)
	}
	return s, nil
}

// Add registers sub for its device, replacing one with the same endpoint and
// dropping the device's oldest beyond MaxPerDevice.
func (s *Subs) Add(sub Subscription) error {
	if err := Check(sub); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var keep, mine []Subscription
	for _, old := range s.list {
		if old.Endpoint == sub.Endpoint {
			continue
		}
		if old.Device == sub.Device {
			mine = append(mine, old)
		} else {
			keep = append(keep, old)
		}
	}
	mine = append(mine, sub)
	sort.Slice(mine, func(i, j int) bool { return mine[i].Added < mine[j].Added })
	if len(mine) > MaxPerDevice {
		mine = mine[len(mine)-MaxPerDevice:]
	}
	return s.saveLocked(append(keep, mine...))
}

// Check is what a subscription must be before it is kept or sent to: a
// device, an endpoint on a known push service and keys of the right sizes.
func Check(sub Subscription) error {
	if sub.Device == "" {
		return errors.New("subscription has no device")
	}
	if err := CheckEndpoint(sub.Endpoint); err != nil {
		return err
	}
	if err := checkKey("p256dh", sub.P256dh, 65, 65); err != nil {
		return err
	}
	if m, err := NormMute(sub.Mute); err != nil || !slices.Equal(m, sub.Mute) {
		return errors.New("subscription mutes unknown or repeated kinds, or out of order")
	}
	return checkKey("auth", sub.Auth, 16, 16)
}

// Remove drops subscriptions matching device (and endpoint, when given).
func (s *Subs) Remove(device, endpoint string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var keep []Subscription
	for _, old := range s.list {
		if old.Device == device && (endpoint == "" || old.Endpoint == endpoint) {
			continue
		}
		keep = append(keep, old)
	}
	if len(keep) == len(s.list) {
		return nil
	}
	return s.saveLocked(keep)
}

// RemoveEndpoint drops one subscription whatever its device (the push
// service said it is gone).
func (s *Subs) RemoveEndpoint(endpoint string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var keep []Subscription
	for _, old := range s.list {
		if old.Endpoint != endpoint {
			keep = append(keep, old)
		}
	}
	if len(keep) == len(s.list) {
		return nil
	}
	return s.saveLocked(keep)
}

// All returns a copy of the subscriptions.
func (s *Subs) All() []Subscription {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Subscription(nil), s.list...)
}

func (s *Subs) saveLocked(list []Subscription) error {
	if list == nil {
		list = []Subscription{}
	}
	raw, err := json.Marshal(list)
	if err != nil {
		return fmt.Errorf("webpush: encode subscriptions: %w", err)
	}
	if err := fsutil.WriteFileAtomic(s.path, raw, 0o600); err != nil {
		return fmt.Errorf("webpush: save subscriptions: %w", err)
	}
	s.list = list
	return nil
}

// Message is the whole payload. A confirmation's has no titles, summaries
// or bodies, and names the computer (nd) so a tap opens the request there.
// A conversation's has its title and nothing of its messages.
type Message struct {
	Type    string `json:"t"`           // confirm (a new request) | settled | paired | done | error | ask | notice
	ID      string `json:"id"`          // the request id, or conv:<host>:<conversation>; also the notification tag
	State   string `json:"s,omitempty"` // settled: how it ended
	Pending int    `json:"n,omitempty"` // a confirmation's: pending requests after this

	Host     string `json:"h,omitempty"`   // a conversation's host: cursor | codex | kiro | dsh
	Conv     string `json:"c,omitempty"`   // its id
	Title    string `json:"ti,omitempty"`  // its title, cut short
	Source   string `json:"src,omitempty"` // a notice's origin
	Computer string `json:"pc,omitempty"`  // the computer's display name
	Node     string `json:"nd,omitempty"`  // the computer's node id, for opening it there
	Reason   string `json:"r,omitempty"`   // error: limit, or a queue face word (failed, ask, …); else empty

	Origin      string `json:"o,omitempty"`  // ask: the host of the agent conversation that started this one
	OriginTitle string `json:"ot,omitempty"` // its title, for a device that may read that host
}

// Sender posts messages.
type Sender struct {
	Keys    Keys
	Subject string // https URL or mailto address for the VAPID claim
	Client  *http.Client
}

// Gone reports a status meaning the subscription no longer exists.
func Gone(status int) bool { return status == http.StatusNotFound || status == http.StatusGone }

// Send posts m to sub and returns the push service's status.
func (s Sender) Send(ctx context.Context, sub Subscription, m Message) (int, error) {
	payload, err := json.Marshal(m)
	if err != nil {
		return 0, fmt.Errorf("webpush: encode message: %w", err)
	}
	client := s.Client
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	sum := sha256.Sum256([]byte(m.ID))
	resp, err := wp.SendNotificationWithContext(ctx, payload, &wp.Subscription{
		Endpoint: sub.Endpoint,
		Keys:     wp.Keys{Auth: sub.Auth, P256dh: sub.P256dh},
	}, &wp.Options{
		HTTPClient:      client,
		Subscriber:      s.Subject,
		Topic:           base64.RawURLEncoding.EncodeToString(sum[:24]), // 32 chars: a later message for the same request replaces an undelivered one
		TTL:             3600,
		Urgency:         wp.UrgencyHigh,
		VAPIDPublicKey:  s.Keys.Public,
		VAPIDPrivateKey: s.Keys.Private,
	})
	if err != nil {
		return 0, fmt.Errorf("webpush: send: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("webpush: push service answered %d", resp.StatusCode)
	}
	return resp.StatusCode, nil
}
