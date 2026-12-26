package accounts

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/Miks221/tether-public/internal/acctpool"
	"github.com/Miks221/tether-public/internal/agacct"
	"github.com/Miks221/tether-public/internal/codexacct"
	"github.com/Miks221/tether-public/internal/cursoracct"
	"github.com/Miks221/tether-public/internal/kiroacct"
)

// ErrUnrecognized means the text is not a sign-in this package accepts.
// The error never contains the text.
var ErrUnrecognized = errors.New("unrecognized")

// Detected is one sign-in found in pasted text. Raw is the original JSON
// object for Antigravity and Codex, so fields this package does not name
// survive into the pool. Nothing in here is logged.
type Detected struct {
	App    string
	Email  string
	Raw    []byte
	Cursor cursoracct.Session
	Kiro   []kiroacct.Export
}

// Detect classifies pasted text. The order is fixed: an Antigravity object,
// then a Codex auth.json object, then a Kiro export, then a Cursor session
// token. A miss is ErrUnrecognized and the error does not contain the text.
func Detect(text string) (Detected, error) {
	text = strings.TrimSpace(text)
	if text == "" || len(text) > 64<<10 {
		return Detected{}, ErrUnrecognized
	}
	if d, ok := detectAntigravity(text); ok {
		return d, nil
	}
	if d, ok := detectCodex(text); ok {
		return d, nil
	}
	if d, ok := detectKiro(text); ok {
		return d, nil
	}
	if d, ok := detectCursor(text); ok {
		return d, nil
	}
	return Detected{}, ErrUnrecognized
}

func detectAntigravity(text string) (Detected, bool) {
	raw, obj, ok := oneObject(text)
	if !ok {
		return Detected{}, false
	}
	kind, _ := obj["type"].(string)
	refresh, _ := obj["refresh_token"].(string)
	if kind != acctpool.AppAntigravity || strings.TrimSpace(refresh) == "" {
		return Detected{}, false
	}
	a, err := agAccount(raw)
	if err != nil {
		return Detected{}, false
	}
	return Detected{App: acctpool.AppAntigravity, Email: emailOrEmpty(a.Email), Raw: raw}, true
}

func detectCodex(text string) (Detected, bool) {
	raw, obj, ok := oneObject(text)
	if !ok {
		return Detected{}, false
	}
	if _, hasMode := obj["auth_mode"]; hasMode {
		return codexDetected(raw), true
	}
	if key, _ := obj["OPENAI_API_KEY"].(string); strings.TrimSpace(key) != "" {
		return codexDetected(raw), true
	}
	tokens, _ := obj["tokens"].(map[string]any)
	if tokens == nil {
		return Detected{}, false
	}
	refresh, _ := tokens["refresh_token"].(string)
	id, _ := tokens["id_token"].(string)
	if strings.TrimSpace(refresh) == "" || strings.TrimSpace(id) == "" {
		return Detected{}, false
	}
	return codexDetected(raw), true
}

func codexDetected(raw []byte) Detected {
	email, _ := codexacct.Identity(raw)
	return Detected{App: acctpool.AppCodex, Email: emailOrEmpty(email), Raw: raw}
}

func detectKiro(text string) (Detected, bool) {
	xs := kiroacct.Exports(text)
	if len(xs) == 0 {
		return Detected{}, false
	}
	email := ""
	if len(xs) == 1 {
		email = emailOrEmpty(xs[0].Summary.Email)
	}
	return Detected{App: acctpool.AppKiro, Email: email, Kiro: xs}, true
}

func detectCursor(text string) (Detected, bool) {
	if strings.HasPrefix(text, "{") || strings.HasPrefix(text, "[") || strings.ContainsAny(text, " \t\r\n") {
		return Detected{}, false
	}
	token := cursorToken(text)
	if token == "" {
		return Detected{}, false
	}
	sess := cursoracct.Session{AccessToken: token, RefreshToken: token}
	if err := sess.Check(); err != nil && !errors.Is(err, cursoracct.ErrDeviceBound) && !errors.Is(err, cursoracct.ErrEncrypted) {
		return Detected{}, false
	}
	return Detected{App: acctpool.AppCursor, Email: emailOrEmpty(sess.Email), Cursor: sess}, true
}

// cursorToken returns the session JWT from a raw token, a user_…::jwt
// cookie, or the same cookie with the separator percent-encoded. Anything
// else is empty. The original bytes after the separator are kept.
func cursorToken(text string) string {
	const sep = "%3a%3a"
	if i := strings.LastIndex(strings.ToLower(text), sep); i >= 0 {
		text = text[i+len(sep):]
	}
	if i := strings.LastIndex(text, "::"); i >= 0 {
		text = text[i+2:]
	}
	err := (cursoracct.Session{AccessToken: text, RefreshToken: text}).Check()
	if err != nil && !errors.Is(err, cursoracct.ErrDeviceBound) && !errors.Is(err, cursoracct.ErrEncrypted) {
		return ""
	}
	return text
}

func oneObject(text string) ([]byte, map[string]any, bool) {
	dec := json.NewDecoder(strings.NewReader(text))
	var obj map[string]any
	if dec.Decode(&obj) != nil || dec.More() {
		return nil, nil, false
	}
	return []byte(text), obj, true
}

func emailOrEmpty(s string) string {
	if strings.Contains(s, "@") {
		return s
	}
	return ""
}

func agAccount(raw []byte) (agacct.Account, error) {
	var v struct {
		Email     string  `json:"email"`
		Refresh   string  `json:"refresh_token"`
		Access    string  `json:"access_token"`
		Project   string  `json:"project_id"`
		Expired   string  `json:"expired"`
		ExpiresIn float64 `json:"expires_in"`
		Timestamp float64 `json:"timestamp"`
	}
	if json.Unmarshal(raw, &v) != nil || strings.TrimSpace(v.Refresh) == "" {
		return agacct.Account{}, ErrUnrecognized
	}
	a := agacct.Account{
		Email:        strings.TrimSpace(v.Email),
		RefreshToken: v.Refresh,
		AccessToken:  v.Access,
		ProjectID:    v.Project,
		ExpiresIn:    int(v.ExpiresIn),
		Raw:          append([]byte(nil), raw...),
	}
	if v.Timestamp > 0 {
		a.Timestamp = int64(v.Timestamp)
		if v.Timestamp > 1e12 {
			a.Timestamp = int64(v.Timestamp / 1000)
		}
	}
	if v.Expired != "" {
		t, err := time.Parse(time.RFC3339, v.Expired)
		if err != nil {
			return agacct.Account{}, ErrUnrecognized
		}
		a.Expired = t.UTC()
	}
	return a, nil
}

// KnownApp reports whether app is one of the four sign-in apps.
func KnownApp(app string) bool {
	switch app {
	case acctpool.AppCursor, acctpool.AppKiro, acctpool.AppAntigravity, acctpool.AppCodex:
		return true
	default:
		return false
	}
}

func trimPayload(payload json.RawMessage) ([]byte, error) {
	b := bytes.TrimSpace(payload)
	if len(b) == 0 || len(b) > 64<<10 || !json.Valid(b) {
		return nil, ErrUnrecognized
	}
	return b, nil
}
