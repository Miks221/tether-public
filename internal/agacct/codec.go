package agacct

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"time"
)

// valuePrefix is the macOS keychain item's text. The rest is standard
// base64 of the JSON object. The secret is inside that text, which is
// written on stdin of `security -i`, never as an argv element.
const valuePrefix = "go-keyring-base64:"

const noteFresh = "fresh-entry"

// keychainCodec reads and writes the established item. An existing value
// that is not this encoding is ErrUnsupported: it is not overwritten.
type keychainCodec struct{}

func (keychainCodec) Encode(prev []byte, a Account) ([]byte, string, error) {
	if strings.TrimSpace(a.RefreshToken) == "" {
		return nil, "", errRefreshRequired
	}
	root := map[string]json.RawMessage{}
	note := ""
	if len(bytesTrim(prev)) == 0 {
		note = noteFresh
	} else {
		raw, err := unwrap(prev)
		if err != nil || json.Unmarshal(raw, &root) != nil || len(root) == 0 {
			return nil, "", ErrUnsupported
		}
	}
	tok := map[string]json.RawMessage{}
	if raw, ok := root["token"]; ok {
		if json.Unmarshal(raw, &tok) != nil {
			return nil, "", ErrUnsupported
		}
	}
	if _, ok := tok["token_type"]; !ok {
		tok["token_type"] = rawString("Bearer")
	}
	if a.AccessToken != "" {
		tok["access_token"] = rawString(a.AccessToken)
	} else if _, ok := tok["access_token"]; !ok {
		tok["access_token"] = rawString("")
	}
	tok["refresh_token"] = rawString(a.RefreshToken)
	if exp, ok := a.expiry(); ok {
		tok["expiry"] = rawString(exp.UTC().Format(time.RFC3339))
	}
	if a.ExpiresIn > 0 {
		tok["expires_in"] = rawInt(a.ExpiresIn)
	} else if _, ok := tok["expires_in"]; !ok {
		tok["expires_in"] = rawInt(0)
	}
	tb, err := json.Marshal(tok)
	if err != nil {
		return nil, "", ErrUnsupported
	}
	root["token"] = tb
	if _, ok := root["auth_method"]; !ok {
		root["auth_method"] = rawString("consumer")
	}
	if a.Email != "" {
		root["id_token_email"] = rawString(a.Email)
	}
	if _, ok := root["writer_id"]; !ok {
		root["writer_id"] = rawString("")
	}
	body, err := json.Marshal(root)
	if err != nil {
		return nil, "", ErrUnsupported
	}
	enc := make([]byte, base64.StdEncoding.EncodedLen(len(body)))
	base64.StdEncoding.Encode(enc, body)
	out := make([]byte, 0, len(valuePrefix)+len(enc))
	out = append(out, valuePrefix...)
	out = append(out, enc...)
	return out, note, nil
}

func (keychainCodec) Decode(b []byte) (Account, error) {
	raw, err := unwrap(b)
	if err != nil {
		return Account{}, ErrUnsupported
	}
	var root struct {
		Token struct {
			Access    string  `json:"access_token"`
			Refresh   string  `json:"refresh_token"`
			Expiry    string  `json:"expiry"`
			ExpiresIn float64 `json:"expires_in"`
		} `json:"token"`
		Email string `json:"id_token_email"`
	}
	if json.Unmarshal(raw, &root) != nil || strings.TrimSpace(root.Token.Refresh) == "" {
		return Account{}, ErrUnsupported
	}
	a := Account{
		AccessToken: root.Token.Access, RefreshToken: root.Token.Refresh,
		Email: strings.TrimSpace(root.Email), ExpiresIn: int(root.Token.ExpiresIn),
	}
	if root.Token.Expiry != "" {
		t, err := time.Parse(time.RFC3339, root.Token.Expiry)
		if err != nil {
			return Account{}, ErrUnsupported
		}
		a.Expired = t.UTC()
	}
	return a, nil
}

// expiry is the absolute expiry to store. expired wins; otherwise timestamp
// (milliseconds when it is past 1e12) plus expires_in seconds.
func (a Account) expiry() (time.Time, bool) {
	if !a.Expired.IsZero() {
		return a.Expired.UTC(), true
	}
	if a.Timestamp > 0 && a.ExpiresIn > 0 {
		ts := a.Timestamp
		if ts > 1_000_000_000_000 {
			ts /= 1000
		}
		return time.Unix(ts, 0).UTC().Add(time.Duration(a.ExpiresIn) * time.Second), true
	}
	return time.Time{}, false
}

func unwrap(b []byte) ([]byte, error) {
	s := strings.TrimSpace(string(b))
	rest, ok := strings.CutPrefix(s, valuePrefix)
	if !ok || rest == "" {
		return nil, ErrUnsupported
	}
	raw, err := base64.StdEncoding.DecodeString(rest)
	if err != nil {
		return nil, ErrUnsupported
	}
	return raw, nil
}

func rawString(s string) json.RawMessage {
	b, err := json.Marshal(s)
	if err != nil {
		return json.RawMessage(`""`)
	}
	return b
}

func rawInt(n int) json.RawMessage {
	b, err := json.Marshal(n)
	if err != nil {
		return json.RawMessage(`0`)
	}
	return b
}

func bytesTrim(b []byte) []byte { return []byte(strings.TrimSpace(string(b))) }
