// Package kiroacct switches the Kiro account used by the Kiro desktop app,
// the Kiro CLI and Kiro Crew on this computer, from an account export the
// owner hands over (a file, the clipboard, or JSON mixed into other text).
// Credentials stay inside this package; results and logs are redacted.
package kiroacct

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"strings"
)

// builderStartURL is the Builder ID start URL; its hash names the device
// registration file in the desktop cache.
const builderStartURL = "https://view.awsapps.com/start"

// Kind is how an account signs in.
type Kind string

const (
	// KindBuilderID is Identity Center / Builder ID (refreshes with a
	// dynamically registered client id and secret).
	KindBuilderID Kind = "builder_id"
	// KindSocial is a GitHub or Google login (refreshes against Kiro's
	// desktop auth service).
	KindSocial Kind = "social"
)

// Account is one sign-in the owner wants to switch to. The tokens never
// leave this package in any public value.
type Account struct {
	Kind         Kind
	Email        string // as exported; may be empty until a refresh fills it
	Provider     string // "BuilderId", "Github" or "Google" (the wire spelling)
	refreshToken string
	clientID     string // BuilderId
	clientSecret string // BuilderId
	region       string // BuilderId; default us-east-1
	profileArn   string // social; may be filled by the refresh
}

// Summary is the redacted view of a parsed account: no tokens or secrets.
type Summary struct {
	Index    int    `json:"index"`
	Kind     string `json:"kind"`
	Provider string `json:"provider"`
	Email    string `json:"email,omitempty"`
}

// Summary returns the redacted view; index is 1-based for display.
func (a Account) Summarize(index int) Summary {
	e := a.Email
	if e == "" {
		e = "(待核验)"
	}
	return Summary{Index: index, Kind: string(a.Kind), Provider: a.Provider, Email: e}
}

// Accounts finds every account in text: a lone JSON object, a JSON array,
// or JSON embedded in other words or code fences, in order, with duplicates
// (same refresh token) merged.
func Accounts(text string) []Account {
	var out []Account
	seen := map[string]bool{}
	add := func(raw json.RawMessage) {
		a, ok := accountFromRaw(raw)
		if !ok || seen[a.refreshToken] {
			return
		}
		seen[a.refreshToken] = true
		out = append(out, a)
	}
	for _, span := range extractJSON(text) {
		var arr []json.RawMessage
		if json.Unmarshal([]byte(span), &arr) == nil {
			for _, el := range arr {
				add(el)
			}
			continue
		}
		add(json.RawMessage(span))
	}
	return out
}

// accountFromRaw classifies one JSON object; ok is false when it is not an
// account tether can switch to.
func accountFromRaw(raw json.RawMessage) (Account, bool) {
	var m struct {
		Email        string `json:"email"`
		RefreshToken string `json:"refreshToken"`
		ClientID     string `json:"clientId"`
		ClientSecret string `json:"clientSecret"`
		Provider     string `json:"provider"`
		Region       string `json:"region"`
		ProfileArn   string `json:"profileArn"`
	}
	if json.Unmarshal(raw, &m) != nil {
		return Account{}, false
	}
	if strings.TrimSpace(m.RefreshToken) == "" {
		return Account{}, false
	}
	a := Account{Email: strings.TrimSpace(m.Email), refreshToken: m.RefreshToken}
	switch {
	case strings.TrimSpace(m.ClientID) != "" && strings.TrimSpace(m.ClientSecret) != "":
		a.Kind = KindBuilderID
		a.Provider = "BuilderId"
		a.clientID = strings.TrimSpace(m.ClientID)
		a.clientSecret = strings.TrimSpace(m.ClientSecret)
		a.region = strings.TrimSpace(m.Region)
		if a.region == "" {
			a.region = "us-east-1"
		}
	default:
		switch strings.ToLower(strings.TrimSpace(m.Provider)) {
		case "github":
			a.Kind, a.Provider = KindSocial, "Github"
		case "google":
			a.Kind, a.Provider = KindSocial, "Google"
		default:
			return Account{}, false
		}
		a.profileArn = strings.TrimSpace(m.ProfileArn)
	}
	return a, true
}

// extractJSON returns each balanced JSON object or array substring in s, in
// order, skipping whatever is between them. String literals and escapes are
// respected so braces inside strings do not confuse the matching; a nested
// structure is returned only as its outermost span.
func extractJSON(s string) []string {
	var out []string
	for i := 0; i < len(s); {
		if s[i] == '{' || s[i] == '[' {
			if end, ok := matchSpan(s, i); ok {
				out = append(out, s[i:end])
				i = end
				continue
			}
		}
		i++
	}
	return out
}

// matchSpan returns the index just past the structure that opens at start,
// and whether start..end is balanced and well closed.
func matchSpan(s string, start int) (int, bool) {
	want := byte('}')
	if s[start] == '[' {
		want = ']'
	}
	depth := 0
	inStr, esc := false, false
	for i := start; i < len(s); i++ {
		c := s[i]
		if inStr {
			switch {
			case esc:
				esc = false
			case c == '\\':
				esc = true
			case c == '"':
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '{', '[':
			depth++
		case '}', ']':
			depth--
			if depth == 0 {
				return i + 1, c == want
			}
		}
	}
	return 0, false
}

// clientIDHash is the sha1 of the compact start-url JSON, the name Kiro
// gives the Builder ID device registration file in the desktop cache.
func clientIDHash() string {
	b, _ := json.Marshal(struct {
		StartURL string `json:"startUrl"`
	}{builderStartURL})
	sum := sha1.Sum(b)
	return hex.EncodeToString(sum[:])
}
