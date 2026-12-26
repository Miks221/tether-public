package kiroacct

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ErrNoIDELogin: the desktop app holds no sign-in tether can capture.
var ErrNoIDELogin = errors.New("kiroacct: the Kiro desktop app is not signed in")

// Export is one account in the export shape Accounts reads back: what the
// account pool keeps. Raw holds the credentials; only Summary may be shown.
type Export struct {
	Summary Summary
	Raw     []byte
}

type exportJSON struct {
	Email        string `json:"email,omitempty"`
	Provider     string `json:"provider"`
	RefreshToken string `json:"refreshToken"`
	ClientID     string `json:"clientId,omitempty"`
	ClientSecret string `json:"clientSecret,omitempty"` // alloc: Kiro BuilderId export field name, not a secret value
	Region       string `json:"region,omitempty"`
	ProfileArn   string `json:"profileArn,omitempty"`
}

func (a Account) export() []byte {
	e := exportJSON{Email: a.Email, Provider: a.Provider, RefreshToken: a.refreshToken, ProfileArn: a.profileArn}
	if a.Kind == KindBuilderID {
		e.ClientID, e.ClientSecret, e.Region, e.ProfileArn = a.clientID, a.clientSecret, a.region, ""
	}
	b, _ := json.Marshal(e)
	return b
}

func (r refreshed) export() []byte {
	a := Account{Kind: r.kind, Email: r.email, Provider: r.provider, refreshToken: r.refreshToken,
		clientID: r.clientID, clientSecret: r.clientSecret, region: r.region, profileArn: r.profileArn}
	return a.export()
}

// Exports lists every account in text as a normalized export, in order,
// duplicates merged, without touching the network or any store.
func Exports(text string) []Export {
	accts := Accounts(text)
	out := make([]Export, len(accts))
	for i, a := range accts {
		out[i] = Export{Summary: a.Summarize(i + 1), Raw: a.export()}
	}
	return out
}

// CaptureIDE returns the desktop app's current sign-in as an export, so the
// same login can be used on another computer. It never refreshes (that
// could retire the token the running app holds); the email comes from the
// stored access token when it is still valid, best-effort.
func (s *Stores) CaptureIDE(ctx context.Context) (Export, error) {
	b, err := os.ReadFile(filepath.Join(s.IDECacheDir, ideTokenName))
	if err != nil {
		return Export{}, ErrNoIDELogin
	}
	var tok struct {
		AccessToken  string `json:"accessToken"`
		RefreshToken string `json:"refreshToken"`
		ExpiresAt    string `json:"expiresAt"`
		AuthMethod   string `json:"authMethod"`
		Provider     string `json:"provider"`
		Region       string `json:"region"`
		ProfileArn   string `json:"profileArn"`
	}
	if json.Unmarshal(b, &tok) != nil || strings.TrimSpace(tok.RefreshToken) == "" {
		return Export{}, ErrNoIDELogin
	}
	a := Account{refreshToken: tok.RefreshToken, region: tok.Region, profileArn: tok.ProfileArn}
	if tok.AuthMethod == "IdC" {
		rb, err := os.ReadFile(filepath.Join(s.IDECacheDir, clientIDHash()+".json"))
		if err != nil {
			return Export{}, ErrNoIDELogin
		}
		var reg struct {
			ClientID     string `json:"clientId"`
			ClientSecret string `json:"clientSecret"`
		}
		if json.Unmarshal(rb, &reg) != nil || reg.ClientID == "" || reg.ClientSecret == "" {
			return Export{}, ErrNoIDELogin
		}
		a.Kind, a.Provider = KindBuilderID, "BuilderId"
		a.clientID, a.clientSecret = reg.ClientID, reg.ClientSecret // alloc: desktop registration fields, not a hardcoded secret
		if a.region == "" {
			a.region = "us-east-1"
		}
	} else {
		switch strings.ToLower(tok.Provider) {
		case "github":
			a.Kind, a.Provider = KindSocial, "Github"
		case "google":
			a.Kind, a.Provider = KindSocial, "Google"
		default:
			return Export{}, ErrNoIDELogin
		}
	}
	if exp, err := time.Parse(time.RFC3339Nano, tok.ExpiresAt); err == nil && exp.After(s.now().Add(time.Minute)) && tok.AccessToken != "" {
		r := refreshed{kind: a.Kind, provider: a.Provider, accessToken: tok.AccessToken, region: a.region, profileArn: a.profileArn}
		if r.region == "" {
			r.region = "us-east-1"
		}
		s.verify(ctx, &r)
		a.Email = r.email
	}
	return Export{Summary: a.Summarize(1), Raw: a.export()}, nil
}
