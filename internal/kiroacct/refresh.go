package kiroacct

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// FailReason is a token-free classification of why a switch could not start.
type FailReason string

const (
	ReasonRefreshRejected FailReason = "refresh_rejected" // the issuer refused the refresh token
	ReasonClientExpired   FailReason = "client_expired"   // the Builder ID client secret has expired
	ReasonNetwork         FailReason = "network"          // could not reach the auth service
	ReasonInvalidReply    FailReason = "invalid_reply"    // the auth service answered without the fields we need
)

// Failure carries a reason with a short, token-free message.
type Failure struct {
	Reason FailReason
	msg    string
}

func (f *Failure) Error() string {
	if f.msg == "" {
		return string(f.Reason)
	}
	return string(f.Reason) + ": " + f.msg
}

func fail(r FailReason, format string, a ...any) *Failure {
	return &Failure{Reason: r, msg: fmt.Sprintf(format, a...)}
}

// endpoints are the auth hosts; tests point them at a local server.
type endpoints struct {
	oidc   func(region string) string
	social string
	q      func(region string) string
}

func defaultEndpoints() endpoints {
	return endpoints{
		oidc:   func(r string) string { return "https://oidc." + r + ".amazonaws.com/token" },
		social: "https://prod.us-east-1.auth.desktop.kiro.dev/refreshToken",
		q:      func(r string) string { return "https://q." + r + ".amazonaws.com/" },
	}
}

// refreshed is a renewed sign-in ready to write, plus whatever account
// facts the verify step could read. Tokens stay unexported.
type refreshed struct {
	kind                  Kind
	provider              string
	accessToken           string
	refreshToken          string
	expiresAt             time.Time
	region                string
	profileArn            string
	profileName           string
	clientID              string
	clientSecret          string
	clientSecretExpiresAt time.Time
	// verified, best-effort, token-free:
	email        string
	subscription string
	usage        string
	verified     bool
	snap         UsageSnapshot
}

// obtain refreshes account's token (blocking error on failure) and then
// reads its profile and usage best-effort (never blocking).
func (s *Stores) obtain(ctx context.Context, a Account) (refreshed, error) {
	r := refreshed{kind: a.Kind, provider: a.Provider, region: a.region, profileArn: a.profileArn,
		clientID: a.clientID, clientSecret: a.clientSecret, email: a.Email}
	switch a.Kind {
	case KindBuilderID:
		exp, ok := jwtExp(a.clientSecret)
		if ok && !exp.After(s.now()) {
			return refreshed{}, fail(ReasonClientExpired, "client secret expired")
		}
		r.clientSecretExpiresAt = exp
		if !ok {
			r.clientSecretExpiresAt = s.now().Add(90 * 24 * time.Hour) // export carries no expiry
		}
		var resp struct {
			AccessToken  string `json:"accessToken"`
			RefreshToken string `json:"refreshToken"`
			ExpiresIn    int64  `json:"expiresIn"`
		}
		if err := s.postJSON(ctx, s.ep.oidc(a.region), map[string]any{
			"clientId": a.clientID, "clientSecret": a.clientSecret,
			"grantType": "refresh_token", "refreshToken": a.refreshToken,
		}, nil, &resp); err != nil {
			return refreshed{}, refreshErr(err)
		}
		if resp.AccessToken == "" || resp.RefreshToken == "" || resp.ExpiresIn <= 0 {
			return refreshed{}, fail(ReasonInvalidReply, "token reply missing fields")
		}
		r.accessToken, r.refreshToken = resp.AccessToken, resp.RefreshToken
		r.expiresAt = s.now().Add(time.Duration(resp.ExpiresIn) * time.Second)
	case KindSocial:
		var resp struct {
			AccessToken  string `json:"accessToken"`
			RefreshToken string `json:"refreshToken"`
			ProfileArn   string `json:"profileArn"`
			ExpiresIn    int64  `json:"expiresIn"`
		}
		if err := s.postJSON(ctx, s.ep.social, map[string]any{"refreshToken": a.refreshToken},
			map[string]string{"User-Agent": "KiroIDE"}, &resp); err != nil {
			return refreshed{}, refreshErr(err)
		}
		if resp.AccessToken == "" || resp.ProfileArn == "" || resp.ExpiresIn <= 0 {
			return refreshed{}, fail(ReasonInvalidReply, "token reply missing fields")
		}
		r.accessToken = resp.AccessToken
		r.refreshToken = resp.RefreshToken
		if r.refreshToken == "" {
			r.refreshToken = a.refreshToken // social may not rotate
		}
		r.profileArn = resp.ProfileArn
		r.expiresAt = s.now().Add(time.Duration(resp.ExpiresIn) * time.Second)
		if r.region == "" {
			r.region = "us-east-1"
		}
	}
	s.verify(ctx, &r)
	return r, nil
}

// verify fills email, subscription and usage without ever blocking the
// switch: a Builder ID account's profile comes from ListAvailableProfiles,
// then both kinds read GetUsageLimits.
func (s *Stores) verify(ctx context.Context, r *refreshed) {
	if r.kind == KindBuilderID && r.profileArn == "" {
		var pl struct {
			Profiles []struct {
				Arn         string `json:"arn"`
				ProfileName string `json:"profileName"`
			} `json:"profiles"`
		}
		if err := s.amz(ctx, r, "AmazonCodeWhispererService.ListAvailableProfiles", map[string]any{}, &pl); err != nil {
			return
		}
		if len(pl.Profiles) > 0 {
			r.profileArn = pl.Profiles[0].Arn
			r.profileName = pl.Profiles[0].ProfileName
		}
	}
	if r.profileArn == "" {
		return
	}
	var raw json.RawMessage
	if err := s.amz(ctx, r, "AmazonCodeWhispererService.GetUsageLimits", map[string]any{
		"origin": "AI_EDITOR", "profileArn": r.profileArn, "resourceType": "AGENTIC_REQUEST", "isEmailRequired": true,
	}, &raw); err != nil {
		return
	}
	snap := ParseUsageLimits(raw)
	r.snap = snap
	r.verified = true
	if snap.Email != "" {
		r.email = snap.Email
	}
	if snap.Plan != "" {
		r.subscription = snap.Plan
	}
	if snap.HasBase {
		r.usage = fmt.Sprintf("%.0f/%.0f", snap.BaseUsed, snap.BaseLimit)
	}
}

func (s *Stores) amz(ctx context.Context, r *refreshed, target string, body map[string]any, out any) error {
	return s.postJSON(ctx, s.ep.q(r.region), body, map[string]string{
		"Content-Type": "application/x-amz-json-1.0", "X-Amz-Target": target,
		"Authorization": "Bearer " + r.accessToken,
	}, out)
}

// postJSON posts body (as JSON) and decodes a JSON reply. A non-2xx is an
// httpError carrying only the status code.
func (s *Stores) postJSON(ctx context.Context, url string, body map[string]any, headers map[string]string, out any) error {
	raw, _ := json.Marshal(body)
	rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	if _, ok := headers["Content-Type"]; !ok {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		return &httpError{status: resp.StatusCode}
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return &Failure{Reason: ReasonInvalidReply, msg: "unparsable reply"}
		}
	}
	return nil
}

type httpError struct{ status int }

func (e *httpError) Error() string { return fmt.Sprintf("http %d", e.status) }

// refreshErr maps a transport or status error from the token endpoint to a
// blocking reason; a 4xx is the issuer refusing the refresh.
func refreshErr(err error) error {
	var f *Failure
	if ok := asFailure(err, &f); ok {
		return f
	}
	var he *httpError
	if asHTTP(err, &he) {
		if he.status/100 == 4 {
			return fail(ReasonRefreshRejected, "http %d", he.status)
		}
		return fail(ReasonNetwork, "http %d", he.status)
	}
	return fail(ReasonNetwork, "unreachable")
}

func asFailure(err error, target **Failure) bool {
	f, ok := err.(*Failure)
	if ok {
		*target = f
	}
	return ok
}

func asHTTP(err error, target **httpError) bool {
	h, ok := err.(*httpError)
	if ok {
		*target = h
	}
	return ok
}

// jwtExp reads the exp claim of a JWT (the Builder ID client secret),
// tolerant of a claim nested under "serialized".
func jwtExp(token string) (time.Time, bool) {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return time.Time{}, false
	}
	payload := parts[1]
	var data []byte
	for _, enc := range []*base64.Encoding{base64.RawURLEncoding, base64.URLEncoding, base64.RawStdEncoding, base64.StdEncoding} {
		if b, err := enc.DecodeString(payload); err == nil {
			data = b
			break
		}
	}
	if data == nil {
		return time.Time{}, false
	}
	var claims map[string]json.RawMessage
	if json.Unmarshal(data, &claims) != nil {
		return time.Time{}, false
	}
	if exp, ok := expFromClaims(claims); ok {
		return exp, true
	}
	if raw, ok := claims["serialized"]; ok {
		var inner string
		if json.Unmarshal(raw, &inner) == nil {
			var innerClaims map[string]json.RawMessage
			if json.Unmarshal([]byte(inner), &innerClaims) == nil {
				if exp, ok := expFromClaims(innerClaims); ok {
					return exp, true
				}
			}
		}
	}
	return time.Time{}, false
}

func expFromClaims(claims map[string]json.RawMessage) (time.Time, bool) {
	raw, ok := claims["exp"]
	if !ok {
		return time.Time{}, false
	}
	var n float64
	if json.Unmarshal(raw, &n) != nil || n <= 0 {
		return time.Time{}, false
	}
	return time.Unix(int64(n), 0).UTC(), true
}
