package usage

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"time"

	"github.com/Miks221/tether-public/internal/kiroacct"
)

var kiroRegion = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)

// KiroToken is what a desktop login can hand the usage call. The access
// token is not part of the report.
type KiroToken struct {
	Access  string
	Region  string
	Profile string
	Email   string
}

// Kiro reads GetUsageLimits. Endpoint is the service root for a region
// (tests point it at a local server). Token returns a fault word instead
// of a token when the desktop login cannot be used.
type Kiro struct {
	Endpoint func(region string) string
	Token    func(ctx context.Context) (KiroToken, string)
	HTTP     *http.Client
	Now      func() time.Time
}

// Fetch posts the agentic-request usage call and maps the lenient parse.
func (k Kiro) Fetch(ctx context.Context) Report {
	now := nowOf(k.Now)
	rep := Report{App: "kiro", FetchedAt: now, Source: SourceOfficial}
	if k.Token == nil {
		rep.Error = ErrNotLoggedIn
		rep.Source = ""
		return Sanitize(rep)
	}
	tok, fault := k.Token(ctx)
	if fault != "" {
		rep.Error = fault
		rep.Source = ""
		return Sanitize(rep)
	}
	if tok.Access == "" || tok.Profile == "" {
		rep.Error = ErrNotLoggedIn
		rep.Source = ""
		return Sanitize(rep)
	}
	region := tok.Region
	if region == "" {
		region = "us-east-1"
	}
	// the region comes from the token file and becomes part of the host
	if !kiroRegion.MatchString(region) {
		rep.Error = ErrUnavailable
		return Sanitize(rep)
	}
	base := "https://q." + region + ".amazonaws.com/"
	if k.Endpoint != nil {
		if u := k.Endpoint(region); u != "" {
			base = u
		}
	}
	var raw jsonRaw
	err := doJSON(ctx, k.HTTP, http.MethodPost, base, tok.Access, map[string]string{
		"Content-Type": "application/x-amz-json-1.0",
		"X-Amz-Target": "AmazonCodeWhispererService.GetUsageLimits",
	}, mustJSON(map[string]any{
		"origin": "AI_EDITOR", "profileArn": tok.Profile, "resourceType": "AGENTIC_REQUEST", "isEmailRequired": true,
	}), &raw)
	if err != nil {
		rep.Error = faultOf(err)
		rep.Source = ""
		return Sanitize(rep)
	}
	return Sanitize(reportFromKiro(kiroacct.ParseUsageLimits(raw), tok.Email, now))
}

// KiroFault maps a kiroacct error onto a report word. The message is dropped.
func KiroFault(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, kiroacct.ErrNotLoggedIn) {
		return ErrNotLoggedIn
	}
	if errors.Is(err, kiroacct.ErrAccessExpired) {
		return ErrUnavailable
	}
	var f *kiroacct.Failure
	if errors.As(err, &f) {
		if f.Reason == kiroacct.ReasonRefreshRejected {
			return ErrRejected
		}
		return ErrNetwork
	}
	return ErrNetwork
}

type jsonRaw []byte

func (r *jsonRaw) UnmarshalJSON(b []byte) error {
	*r = append((*r)[:0], b...)
	return nil
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func reportFromKiro(snap kiroacct.UsageSnapshot, email string, now time.Time) Report {
	rep := Report{App: "kiro", FetchedAt: now, Source: SourceOfficial, Plan: snap.Plan}
	if snap.Email != "" {
		rep.Account = snap.Email
	} else {
		rep.Account = email
	}
	if snap.HasBase {
		m := Meter{ID: "base", Label: "额度", Used: f64(snap.BaseUsed), Limit: f64(snap.BaseLimit)}
		if !snap.BaseReset.IsZero() {
			t := snap.BaseReset
			m.ResetsAt = &t
		}
		rep.Meters = append(rep.Meters, m)
	}
	if snap.HasTrial {
		m := Meter{ID: "trial", Label: "试用额度", Used: f64(snap.TrialUsed), Limit: f64(snap.TrialLimit)}
		if !snap.TrialReset.IsZero() {
			t := snap.TrialReset
			m.ResetsAt = &t
		}
		rep.Meters = append(rep.Meters, m)
	}
	if snap.HasBonus {
		m := Meter{ID: "bonus", Label: "奖励额度", Used: f64(snap.BonusUsed), Limit: f64(snap.BonusLimit)}
		if !snap.BonusReset.IsZero() {
			t := snap.BonusReset
			m.ResetsAt = &t
		}
		rep.Meters = append(rep.Meters, m)
	}
	return rep
}
