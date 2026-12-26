package kiroacct

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ErrNotLoggedIn is a desktop sign-in this package cannot use. The text
// carries no token.
var ErrNotLoggedIn = errors.New("kiroacct: not logged in")

// UsageSnapshot is the lenient read of GetUsageLimits. Missing pieces stay
// at zero and their Has flag stays false, so a caller omits them.
type UsageSnapshot struct {
	Email      string
	Plan       string
	HasBase    bool
	BaseUsed   float64
	BaseLimit  float64
	BaseReset  time.Time
	HasTrial   bool
	TrialUsed  float64
	TrialLimit float64
	TrialReset time.Time
	HasBonus   bool
	BonusUsed  float64
	BonusLimit float64
	BonusReset time.Time
}

// DesktopAccess is the current IDE access token, kept off every report.
type DesktopAccess struct {
	Access  string
	Region  string
	Profile string
	Email   string
}

// ParseUsageLimits reads a GetUsageLimits body. Numbers may be JSON numbers
// or numeric strings. A field that is absent is left out.
func ParseUsageLimits(raw []byte) UsageSnapshot {
	var body struct {
		UserInfo struct {
			Email string `json:"email"`
		} `json:"userInfo"`
		SubscriptionInfo struct {
			Title string `json:"subscriptionTitle"`
			Type  string `json:"type"`
		} `json:"subscriptionInfo"`
		NextDateReset  json.RawMessage `json:"nextDateReset"`
		FreeTrialInfo  json.RawMessage `json:"freeTrialInfo"`
		Bonuses        json.RawMessage `json:"bonuses"`
		UsageBreakdown []struct {
			CurrentUsage  json.RawMessage `json:"currentUsage"`
			UsageLimit    json.RawMessage `json:"usageLimit"`
			NextDateReset json.RawMessage `json:"nextDateReset"`
			FreeTrialInfo json.RawMessage `json:"freeTrialInfo"`
			Bonuses       json.RawMessage `json:"bonuses"`
		} `json:"usageBreakdownList"`
	}
	if json.Unmarshal(raw, &body) != nil {
		return UsageSnapshot{}
	}
	var snap UsageSnapshot
	snap.Email = strings.TrimSpace(body.UserInfo.Email)
	if t := strings.TrimSpace(body.SubscriptionInfo.Title); t != "" {
		snap.Plan = t
	} else {
		snap.Plan = strings.TrimSpace(body.SubscriptionInfo.Type)
	}
	if len(body.UsageBreakdown) > 0 {
		row := body.UsageBreakdown[0]
		used, uOK := numOf(row.CurrentUsage)
		limit, lOK := numOf(row.UsageLimit)
		if uOK || lOK {
			snap.HasBase = true
			snap.BaseUsed, snap.BaseLimit = used, limit
		}
		if t, ok := parseStamp(row.NextDateReset); ok {
			snap.BaseReset = t
		}
		applyTrial(&snap, row.FreeTrialInfo)
		applyBonus(&snap, row.Bonuses)
	}
	if snap.BaseReset.IsZero() {
		if t, ok := parseStamp(body.NextDateReset); ok {
			snap.BaseReset = t
		}
	}
	if !snap.HasTrial {
		applyTrial(&snap, body.FreeTrialInfo)
	}
	if !snap.HasBonus {
		applyBonus(&snap, body.Bonuses)
	}
	return snap
}

func applyTrial(snap *UsageSnapshot, raw json.RawMessage) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" || raw[0] != '{' {
		return
	}
	var info struct {
		Status       string          `json:"status"`
		TrialStatus  string          `json:"freeTrialStatus"`
		CurrentUsage json.RawMessage `json:"currentUsage"`
		UsageLimit   json.RawMessage `json:"usageLimit"`
		ExpiresAt    json.RawMessage `json:"expiresAt"`
	}
	if json.Unmarshal(raw, &info) != nil {
		return
	}
	status := strings.ToUpper(strings.TrimSpace(info.Status))
	if status == "" {
		status = strings.ToUpper(strings.TrimSpace(info.TrialStatus))
	}
	if status != "" && status != "ACTIVE" {
		return
	}
	used, uOK := numOf(info.CurrentUsage)
	limit, lOK := numOf(info.UsageLimit)
	if !uOK && !lOK {
		return
	}
	snap.HasTrial = true
	snap.TrialUsed, snap.TrialLimit = used, limit
	if t, ok := parseStamp(info.ExpiresAt); ok {
		snap.TrialReset = t
	}
}

func applyBonus(snap *UsageSnapshot, raw json.RawMessage) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" || raw[0] != '[' {
		return
	}
	var rows []struct {
		CurrentUsage json.RawMessage `json:"currentUsage"`
		UsageLimit   json.RawMessage `json:"usageLimit"`
		ExpiresAt    json.RawMessage `json:"expiresAt"`
		ExpiresAtMs  json.RawMessage `json:"expiresAtMs"`
	}
	if json.Unmarshal(raw, &rows) != nil || len(rows) == 0 {
		return
	}
	var used, limit float64
	var any bool
	var earliest time.Time
	for _, row := range rows {
		u, uOK := numOf(row.CurrentUsage)
		l, lOK := numOf(row.UsageLimit)
		if !uOK && !lOK {
			continue
		}
		any = true
		used += u
		limit += l
		exp := row.ExpiresAt
		if len(bytes.TrimSpace(exp)) == 0 || string(bytes.TrimSpace(exp)) == "null" {
			exp = row.ExpiresAtMs
		}
		if t, ok := parseStamp(exp); ok && (earliest.IsZero() || t.Before(earliest)) {
			earliest = t
		}
	}
	if !any {
		return
	}
	snap.HasBonus = true
	snap.BonusUsed, snap.BonusLimit, snap.BonusReset = used, limit, earliest
}

func numOf(b json.RawMessage) (float64, bool) {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || string(b) == "null" {
		return 0, false
	}
	if b[0] == '"' {
		var s string
		if json.Unmarshal(b, &s) != nil {
			return 0, false
		}
		n, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, false
		}
		return n, true
	}
	var n float64
	if json.Unmarshal(b, &n) != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		return 0, false
	}
	return n, true
}

func parseStamp(b json.RawMessage) (time.Time, bool) {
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
		return unixStamp(n)
	}
	var n float64
	if json.Unmarshal(b, &n) != nil {
		return time.Time{}, false
	}
	return unixStamp(n)
}

func unixStamp(n float64) (time.Time, bool) {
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

// UsageURL is the CodeWhisperer root for a region. Tests point ep at a
// local server; an empty region is us-east-1.
func (s *Stores) UsageURL(region string) string {
	if region == "" {
		region = "us-east-1"
	}
	if s != nil && s.ep.q != nil {
		return s.ep.q(region)
	}
	return "https://q." + region + ".amazonaws.com/"
}

// ErrAccessExpired is a desktop login whose access token has run out. The
// usage path does not refresh it: a refresh may rotate the refresh token,
// and a rotated token that is not written back logs Kiro desktop out.
var ErrAccessExpired = errors.New("kiro: desktop access token expired")

// CurrentAccess reads the desktop token file, and never refreshes it: Kiro
// desktop refreshes its own token while it runs.
func (s *Stores) CurrentAccess(ctx context.Context) (DesktopAccess, error) {
	d, err := s.readDesktop()
	if err != nil {
		return DesktopAccess{}, err
	}
	if d.access != "" && d.expires.After(s.clock()) {
		return d.view(), nil
	}
	if d.access == "" && (d.account.refreshToken == "" || d.account.Kind == "") {
		return DesktopAccess{}, ErrNotLoggedIn
	}
	return DesktopAccess{}, ErrAccessExpired
}

// CurrentUsage reads the desktop login and GetUsageLimits. It never writes
// a token file, the CLI store, or a backup.
func (s *Stores) CurrentUsage(ctx context.Context) (UsageSnapshot, error) {
	acc, err := s.CurrentAccess(ctx)
	if err != nil {
		return UsageSnapshot{}, err
	}
	region := acc.Region
	if region == "" {
		region = "us-east-1"
	}
	r := &refreshed{accessToken: acc.Access, region: region, profileArn: acc.Profile, email: acc.Email}
	var raw json.RawMessage
	if err := s.amz(ctx, r, "AmazonCodeWhispererService.GetUsageLimits", map[string]any{
		"origin": "AI_EDITOR", "profileArn": acc.Profile, "resourceType": "AGENTIC_REQUEST", "isEmailRequired": true,
	}, &raw); err != nil {
		return UsageSnapshot{}, err
	}
	snap := ParseUsageLimits(raw)
	if snap.Email == "" {
		snap.Email = acc.Email
	}
	return snap, nil
}

type deskLogin struct {
	account Account
	access  string
	expires time.Time
	email   string
}

func (d deskLogin) view() DesktopAccess {
	region := d.account.region
	if region == "" {
		region = "us-east-1"
	}
	return DesktopAccess{Access: d.access, Region: region, Profile: d.account.profileArn, Email: d.email}
}

func (s *Stores) readDesktop() (deskLogin, error) {
	if s == nil || s.IDECacheDir == "" {
		return deskLogin{}, ErrNotLoggedIn
	}
	b, err := os.ReadFile(filepath.Join(s.IDECacheDir, ideTokenName))
	if err != nil {
		return deskLogin{}, ErrNotLoggedIn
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
	if json.Unmarshal(b, &tok) != nil {
		return deskLogin{}, ErrNotLoggedIn
	}
	access := strings.TrimSpace(tok.AccessToken)
	refresh := strings.TrimSpace(tok.RefreshToken)
	if access == "" && refresh == "" {
		return deskLogin{}, ErrNotLoggedIn
	}
	d := deskLogin{access: access}
	d.account.refreshToken = refresh
	d.account.region = strings.TrimSpace(tok.Region)
	d.account.profileArn = strings.TrimSpace(tok.ProfileArn)
	if d.account.profileArn == "" && s.IDEProfile != "" {
		if pb, err := os.ReadFile(s.IDEProfile); err == nil {
			var prof struct {
				Arn string `json:"arn"`
			}
			if json.Unmarshal(pb, &prof) == nil {
				d.account.profileArn = strings.TrimSpace(prof.Arn)
			}
		}
	}
	exp, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(tok.ExpiresAt))
	if err != nil {
		exp, _ = time.Parse(time.RFC3339, strings.TrimSpace(tok.ExpiresAt))
	}
	d.expires = exp
	if tok.AuthMethod == "IdC" {
		rb, err := os.ReadFile(filepath.Join(s.IDECacheDir, clientIDHash()+".json"))
		if err != nil {
			return d, nil
		}
		var reg struct {
			ClientID     string `json:"clientId"`
			ClientSecret string `json:"clientSecret"`
		}
		if json.Unmarshal(rb, &reg) != nil || reg.ClientID == "" || reg.ClientSecret == "" {
			return d, nil
		}
		d.account.Kind = KindBuilderID
		d.account.Provider = "BuilderId"
		d.account.clientID = reg.ClientID
		d.account.clientSecret = reg.ClientSecret
		if d.account.region == "" {
			d.account.region = "us-east-1"
		}
		return d, nil
	}
	switch strings.ToLower(strings.TrimSpace(tok.Provider)) {
	case "github":
		d.account.Kind, d.account.Provider = KindSocial, "Github"
	case "google":
		d.account.Kind, d.account.Provider = KindSocial, "Google"
	}
	return d, nil
}

func (s *Stores) clock() time.Time {
	if s != nil && s.now != nil {
		return s.now()
	}
	return time.Now()
}
