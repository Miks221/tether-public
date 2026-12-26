// Package cursoracct gets, checks and applies Cursor sign-ins for the account
// pool: a web login (Cursor's own loginDeepControl page in the browser), the
// desktop app's current sign-in, a hot switch through the cursor://cursorAuth
// deeplink with a cold write as fallback, and the Cursor CLI's credential
// store. Tokens never reach errors, logs or any result; only the pool and the
// stores receive them.
package cursoracct

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
)

// Session is one Cursor sign-in: what the pool keeps for a Cursor entry.
type Session struct {
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
	Email        string `json:"email,omitempty"`
	Membership   string `json:"membership,omitempty"`
	// Rows are the desktop's other cursorAuth/* rows when the session was
	// captured from a desktop (team, sign-up type, …); a cold write restores
	// them so the desktop needs no re-fetch.
	Rows map[string]string `json:"rows,omitempty"`
}

// ErrBadSession: the tokens are not a Cursor session.
var ErrBadSession = errors.New("cursoracct: not a Cursor session (two session tokens of one user)")

// ErrEncrypted: the desktop stored the tokens encrypted. They are not a
// session this process can put in the pool.
var ErrEncrypted = errors.New("encrypted")

// ErrDeviceBound: the refresh token is tied to one computer's device key.
// Without that key it is not a session that can be written anywhere else.
var ErrDeviceBound = errors.New("device-bound")

// ErrNeedsRestart: this Cursor version does not accept a deeplink that
// carries tokens, and the desktop is running.
var ErrNeedsRestart = errors.New("needs-restart")

// Hot-switch failures. The text is fixed and never includes a token.
var (
	ErrHotMismatch  = errors.New("failed: mismatch")
	ErrHotUnchanged = errors.New("failed: unchanged")
	ErrHotCheck     = errors.New("failed: check")
	ErrHotDeliver   = errors.New("failed: deliver")
	ErrHotFrame     = errors.New("failed: frame")
	ErrHotBusy      = errors.New("failed: busy")
	// ErrHotUnsettled: the peer already accepted a write and putting the
	// previous login back did not finish. The desktop may already be the
	// target account, or half-switched. Restart Cursor to see which.
	ErrHotUnsettled = errors.New("unsettled: restart Cursor to see which account is signed in")
)

// IsHotFailure reports a hot switch that already restored the four rows.
func IsHotFailure(err error) bool {
	return errors.Is(err, ErrHotMismatch) || errors.Is(err, ErrHotUnchanged) ||
		errors.Is(err, ErrHotCheck) || errors.Is(err, ErrHotDeliver) || errors.Is(err, ErrHotFrame)
}

// SignUpType is the cached sign-up word Cursor stores with the email.
// The words are the ones the 3.32.25 host accepts and the workbench enum
// uses. Anything else becomes "unknown", which is what Cursor writes when
// it only has an email. An unlisted word would make the host drop the
// account and leave the previous email in place.
func SignUpType(raw string) string {
	switch strings.TrimSpace(raw) {
	case "unknown", "Auth_0", "Google", "Github", "WorkOS", "Grok", "X":
		return strings.TrimSpace(raw)
	default:
		return "unknown"
	}
}

type claims struct {
	Sub string
	Exp time.Time
}

// parseJWT reads a session token's subject and expiry without checking the
// signature (only Cursor can, and it does on use).
func parseJWT(token string) (claims, bool) {
	p := strings.Split(token, ".")
	if len(p) != 3 || p[0] == "" || p[1] == "" || p[2] == "" || len(token) > 1<<20 {
		return claims{}, false
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(p[1], "="))
	if err != nil {
		return claims{}, false
	}
	var v struct {
		Type string  `json:"type"`
		Sub  string  `json:"sub"`
		Exp  float64 `json:"exp"`
	}
	if json.Unmarshal(b, &v) != nil || v.Type != "session" || strings.TrimSpace(v.Sub) == "" ||
		v.Exp <= 0 || math.IsNaN(v.Exp) || math.IsInf(v.Exp, 0) || v.Exp >= float64(math.MaxInt64) {
		return claims{}, false
	}
	sec, frac := math.Modf(v.Exp)
	return claims{Sub: v.Sub, Exp: time.Unix(int64(sec), int64(frac*1e9)).UTC()}, true
}

// opaqueRefresh is a refresh token that is not a JWT (Cursor 3.32 and later
// sign in with one); it says nothing about whose it is or how long it lives.
var opaqueRefresh = regexp.MustCompile(`^[A-Za-z0-9_~+/=-]+$`)

// Check accepts a session token with a refresh token of the same user: a
// session token too, or an opaque one. An encrypted value or a device-bound
// refresh is refused before that opaque refresh is accepted.
func (s Session) Check() error {
	switch adapters.TokenClass(s.AccessToken, s.RefreshToken) {
	case adapters.ClassDeviceBound:
		return ErrDeviceBound
	case adapters.ClassEncrypted:
		return ErrEncrypted
	}
	a, ok := parseJWT(s.AccessToken)
	if !ok {
		return ErrBadSession
	}
	if r, rok := parseJWT(s.RefreshToken); rok {
		if a.Sub != r.Sub {
			return ErrBadSession
		}
		return nil
	}
	if n := len(s.RefreshToken); n < 20 || n > 4096 || !opaqueRefresh.MatchString(s.RefreshToken) {
		return ErrBadSession
	}
	return nil
}

// Subject is the session's user (auth0|user_… and the like), "" if invalid.
func (s Session) Subject() string {
	a, _ := parseJWT(s.AccessToken)
	return a.Sub
}

// UserID is the subject's last part (user_…), the id Cursor shows.
func UserID(sub string) string {
	if i := strings.LastIndexByte(sub, '|'); i >= 0 {
		return sub[i+1:]
	}
	return sub
}

// Expires is when the later of the two tokens runs out: the desktop renews
// the access token with the refresh token, so the session lives that long.
// Zero when the refresh token is opaque: nobody here can tell.
func (s Session) Expires() time.Time {
	a, _ := parseJWT(s.AccessToken)
	r, rok := parseJWT(s.RefreshToken)
	if !rok {
		return time.Time{}
	}
	if r.Exp.After(a.Exp) {
		return r.Exp
	}
	return a.Exp
}

// AccessExpires is when the access token runs out.
func (s Session) AccessExpires() time.Time {
	a, _ := parseJWT(s.AccessToken)
	return a.Exp
}

// Secret is the pool's form of the session.
func (s Session) Secret() json.RawMessage {
	b, _ := json.Marshal(s)
	return b
}

// FromSecret reads a pool entry's secret back.
func FromSecret(raw json.RawMessage) (Session, error) {
	var s Session
	if json.Unmarshal(raw, &s) != nil {
		return Session{}, ErrBadSession
	}
	if err := s.Check(); err != nil {
		return Session{}, err
	}
	return s, nil
}

// teamID is the selected team of a captured desktop (0: none).
func (s Session) teamID() int64 {
	raw, ok := s.Rows["cursorAuth/cachedTeam"]
	if !ok {
		return 0
	}
	var t struct {
		TeamID json.Number `json:"teamId"`
	}
	if json.Unmarshal([]byte(raw), &t) != nil {
		return 0
	}
	n, err := t.TeamID.Int64()
	if err != nil || n <= 0 {
		return 0
	}
	return n
}
