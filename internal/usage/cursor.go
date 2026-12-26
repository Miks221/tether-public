package usage

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
)

const cursorAPI = "https://api2.cursor.sh"

// usage-summary lives on the web host. A bearer is refused there; the same
// access token is accepted only as the web session cookie.
const cursorSummaryAPI = "https://cursor.com/api/usage-summary"

// sessionUser is the id after the last "|" of a session JWT sub.
var sessionUser = regexp.MustCompile(`^user_[A-Za-z0-9]{4,64}$`)

// Cursor reads the current period, the plan name and the promo grants from
// Cursor's dashboard, and the included / bonus / on-demand split from
// usage-summary when that call works. Token returns the access token, the
// account email and a fault word (empty when the token is usable). The token
// is sent only to BaseURL, which defaults to the official dashboard host.
type Cursor struct {
	BaseURL string
	// SummaryURL overrides usage-summary. Empty follows BaseURL when that is
	// set, and the official web host otherwise.
	SummaryURL string
	Token      func(ctx context.Context) (access, email, fault string)
	HTTP       *http.Client
	Now        func() time.Time
}

// Fetch asks the dashboard for the period. The plan name and the promo
// grants are optional. usage-summary is optional too: when it fails, money
// comes from the period and on-demand is left out. The period itself is
// required.
func (c Cursor) Fetch(ctx context.Context) Report {
	now := nowOf(c.Now)
	rep := Report{App: "cursor", FetchedAt: now, Source: SourceOfficial}
	if c.Token == nil {
		rep.Error = ErrNotLoggedIn
		return Sanitize(rep)
	}
	access, email, fault := c.Token(ctx)
	if fault == ReasonEncrypted || fault == ReasonDeviceBound {
		rep.Account = email
		rep.Error = ErrUnavailable
		rep.Reason = fault
		rep.Source = ""
		return Sanitize(rep)
	}
	if fault != "" {
		rep.Error = fault
		rep.Source = ""
		return Sanitize(rep)
	}
	if access == "" {
		rep.Error = ErrNotLoggedIn
		rep.Source = ""
		return Sanitize(rep)
	}
	switch adapters.TokenClass(access, "") {
	case adapters.ClassEncrypted:
		rep.Account = email
		rep.Error = ErrUnavailable
		rep.Reason = ReasonEncrypted
		rep.Source = ""
		return Sanitize(rep)
	case adapters.ClassDeviceBound:
		rep.Account = email
		rep.Error = ErrUnavailable
		rep.Reason = ReasonDeviceBound
		rep.Source = ""
		return Sanitize(rep)
	}
	base := c.BaseURL
	if base == "" {
		base = cursorAPI
	}
	var period cursorPeriod
	err := c.post(ctx, base, access, "aiserver.v1.DashboardService/GetCurrentPeriodUsage", &period)
	if err != nil {
		rep.Error = faultOf(err)
		rep.Source = ""
		return Sanitize(rep)
	}
	var sum *cursorSummary
	if s, ok := c.summary(ctx, access); ok {
		sum = &s
	}
	rep.Account = email
	rep.Meters = period.meters(sum)
	var plan cursorPlan
	if c.post(ctx, base, access, "aiserver.v1.DashboardService/GetPlanInfo", &plan) == nil {
		rep.Plan = plan.PlanInfo.PlanName
	}
	if rep.Plan == "" && sum != nil {
		rep.Plan = planWord(sum.MembershipType)
	}
	var grants cursorGrants
	if c.post(ctx, base, access, "aiserver.v1.DashboardService/GetUsageLimitStatusAndActiveGrants", &grants) == nil {
		if b, ok := grants.balance(); ok {
			rep.Balances = append(rep.Balances, b)
		}
	}
	return Sanitize(rep)
}

func (c Cursor) post(ctx context.Context, base, access, method string, out any) error {
	return doJSON(ctx, c.HTTP, http.MethodPost, joinURL(base, method), access, map[string]string{
		"Content-Type":             "application/json",
		"Connect-Protocol-Version": "1",
	}, []byte("{}"), out)
}

func (c Cursor) summaryURL() string {
	if c.SummaryURL != "" {
		return c.SummaryURL
	}
	if c.BaseURL != "" {
		return joinURL(c.BaseURL, "api/usage-summary")
	}
	return cursorSummaryAPI
}

func (c Cursor) summary(ctx context.Context, access string) (cursorSummary, bool) {
	cookie, ok := workosCookie(access)
	if !ok {
		return cursorSummary{}, false
	}
	var s cursorSummary
	// empty bearer: this host rejects Authorization and reads the cookie
	err := doJSON(ctx, c.HTTP, http.MethodGet, c.summaryURL(), "", map[string]string{
		"Cookie": cookie,
	}, nil, &s)
	if err != nil {
		return cursorSummary{}, false
	}
	return s, true
}

// workosCookie is WorkosCursorSessionToken=<userId>%3A%3A<access>. The JWT
// is not escaped, so its dots stay. A value that could break the header is
// refused.
func workosCookie(access string) (string, bool) {
	if strings.ContainsAny(access, "\r\n; ,") {
		return "", false
	}
	id, ok := sessionUserID(access)
	if !ok || strings.ContainsAny(id, "\r\n; ,") {
		return "", false
	}
	return "WorkosCursorSessionToken=" + id + "%3A%3A" + access, true
}

func sessionUserID(access string) (string, bool) {
	parts := strings.Split(access, ".")
	if len(parts) != 3 || len(parts[1]) > 8192 {
		return "", false
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || len(b) > 8192 {
		return "", false
	}
	var v struct {
		Sub  string `json:"sub"`
		Type string `json:"type"`
	}
	if json.Unmarshal(b, &v) != nil || v.Type != "session" {
		return "", false
	}
	id := v.Sub
	if i := strings.LastIndexByte(id, '|'); i >= 0 {
		id = id[i+1:]
	}
	if !sessionUser.MatchString(id) {
		return "", false
	}
	return id, true
}

func planWord(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > 32 {
		return ""
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == ' ', r == '+', r == '_', r == '-', r == '.':
		default:
			return ""
		}
	}
	return s
}

type cursorPeriod struct {
	BillingCycleEnd json.RawMessage `json:"billingCycleEnd"`
	PlanUsage       struct {
		TotalSpend       flex `json:"totalSpend"`
		IncludedSpend    flex `json:"includedSpend"`
		BonusSpend       flex `json:"bonusSpend"`
		Limit            flex `json:"limit"`
		AutoPercentUsed  flex `json:"autoPercentUsed"`
		APIPercentUsed   flex `json:"apiPercentUsed"`
		TotalPercentUsed flex `json:"totalPercentUsed"`
	} `json:"planUsage"`
}

type cursorSummary struct {
	MembershipType  string          `json:"membershipType"`
	BillingCycleEnd json.RawMessage `json:"billingCycleEnd"`
	IndividualUsage struct {
		Plan struct {
			Used             flex `json:"used"`
			Limit            flex `json:"limit"`
			AutoPercentUsed  flex `json:"autoPercentUsed"`
			APIPercentUsed   flex `json:"apiPercentUsed"`
			TotalPercentUsed flex `json:"totalPercentUsed"`
			Breakdown        struct {
				Included flex `json:"included"`
				Bonus    flex `json:"bonus"`
				Total    flex `json:"total"`
			} `json:"breakdown"`
		} `json:"plan"`
		OnDemand *cursorOnDemand `json:"onDemand"`
	} `json:"individualUsage"`
}

type cursorOnDemand struct {
	Enabled bool `json:"enabled"`
	Used    flex `json:"used"`
	Limit   flex `json:"limit"`
}

// meters keeps the percent rows and replaces the spend row with the amount
// that counts against the plan. Included is capped at the plan limit so the
// page never draws a money bar past full. Bonus is not capped: it is not
// billed against that limit. On-demand is present only when usage-summary
// returned it.
func (p cursorPeriod) meters(s *cursorSummary) []Meter {
	var reset *time.Time
	if t, ok := parseWhen(p.BillingCycleEnd); ok {
		reset = &t
	} else if s != nil {
		if t, ok := parseWhen(s.BillingCycleEnd); ok {
			reset = &t
		}
	}
	var out []Meter
	addPct := func(id, label string, v flex) {
		if !v.OK {
			return
		}
		out = append(out, Meter{ID: id, Label: label, Percent: f64(v.V), ResetsAt: reset})
	}
	auto, api, total := p.PlanUsage.AutoPercentUsed, p.PlanUsage.APIPercentUsed, p.PlanUsage.TotalPercentUsed
	if s != nil {
		if !auto.OK {
			auto = s.IndividualUsage.Plan.AutoPercentUsed
		}
		if !api.OK {
			api = s.IndividualUsage.Plan.APIPercentUsed
		}
		if !total.OK {
			total = s.IndividualUsage.Plan.TotalPercentUsed
		}
	}
	addPct("auto", "Cursor 模型", auto)
	addPct("api", "其它模型", api)
	addPct("total", "总计", total)
	if cents, limit, limitOK, ok := includedCents(p, s); ok {
		shown := cents
		if shown < 0 {
			shown = 0
		}
		if limitOK && limit >= 0 && shown > limit {
			shown = limit
		}
		m := Meter{ID: "spend", Label: "本期花费", Used: f64(shown / 100), Unit: "usd", ResetsAt: reset}
		if limitOK && limit >= 0 {
			m.Limit = f64(limit / 100)
		}
		out = append(out, m)
	}
	if bonus, ok := bonusCents(p, s); ok {
		out = append(out, Meter{ID: "bonus", Label: "奖励额度（不计费）", Used: f64(bonus / 100), Unit: "usd", ResetsAt: reset})
	}
	if s != nil && s.IndividualUsage.OnDemand != nil {
		out = append(out, onDemandMeter(s.IndividualUsage.OnDemand, reset))
	}
	return out
}

// includedCents is the spend that counts against the plan, in cents.
// usage-summary's breakdown.included (else plan.used) wins. Otherwise the
// period's includedSpend, otherwise totalSpend minus bonusSpend.
func includedCents(p cursorPeriod, s *cursorSummary) (cents, limit float64, limitOK, ok bool) {
	if s != nil && s.IndividualUsage.Plan.Breakdown.Included.OK {
		cents, ok = s.IndividualUsage.Plan.Breakdown.Included.V, true
		if s.IndividualUsage.Plan.Limit.OK {
			limit, limitOK = s.IndividualUsage.Plan.Limit.V, true
		}
	} else if s != nil && s.IndividualUsage.Plan.Used.OK {
		cents, ok = s.IndividualUsage.Plan.Used.V, true
		if s.IndividualUsage.Plan.Limit.OK {
			limit, limitOK = s.IndividualUsage.Plan.Limit.V, true
		}
	}
	if !ok && p.PlanUsage.IncludedSpend.OK {
		cents, ok = p.PlanUsage.IncludedSpend.V, true
	}
	if !ok && p.PlanUsage.TotalSpend.OK {
		bonus := 0.0
		if p.PlanUsage.BonusSpend.OK && p.PlanUsage.BonusSpend.V > 0 {
			bonus = p.PlanUsage.BonusSpend.V
		}
		cents = p.PlanUsage.TotalSpend.V - bonus
		ok = true
	}
	if !ok {
		return 0, 0, false, false
	}
	if cents < 0 {
		cents = 0
	}
	if !limitOK && p.PlanUsage.Limit.OK {
		limit, limitOK = p.PlanUsage.Limit.V, true
	}
	if !limitOK && s != nil && s.IndividualUsage.Plan.Limit.OK {
		limit, limitOK = s.IndividualUsage.Plan.Limit.V, true
	}
	if limitOK && limit < 0 {
		limitOK = false
	}
	return cents, limit, limitOK, true
}

// bonusCents prefers usage-summary. A summary that says zero does not fall
// through to the period. The amount is omitted when it is not positive.
func bonusCents(p cursorPeriod, s *cursorSummary) (float64, bool) {
	if s != nil && s.IndividualUsage.Plan.Breakdown.Bonus.OK {
		if s.IndividualUsage.Plan.Breakdown.Bonus.V > 0 {
			return s.IndividualUsage.Plan.Breakdown.Bonus.V, true
		}
		return 0, false
	}
	if p.PlanUsage.BonusSpend.OK && p.PlanUsage.BonusSpend.V > 0 {
		return p.PlanUsage.BonusSpend.V, true
	}
	return 0, false
}

func onDemandMeter(od *cursorOnDemand, reset *time.Time) Meter {
	if od == nil || !od.Enabled {
		return Meter{ID: "ondemand", Label: "按需未开启", ResetsAt: reset}
	}
	m := Meter{ID: "ondemand", Label: "按需", Unit: "usd", ResetsAt: reset}
	if od.Used.OK && od.Used.V >= 0 {
		m.Used = f64(od.Used.V / 100)
	}
	if od.Limit.OK && od.Limit.V >= 0 {
		m.Limit = f64(od.Limit.V / 100)
	}
	return m
}

type cursorPlan struct {
	PlanInfo struct {
		PlanName string `json:"planName"`
	} `json:"planInfo"`
}

type cursorGrants struct {
	ActiveGrants []struct {
		RemainingCents flex `json:"remainingCents"`
	} `json:"activeGrants"`
}

func (g cursorGrants) balance() (Balance, bool) {
	if len(g.ActiveGrants) == 0 {
		return Balance{}, false
	}
	var sum float64
	var any bool
	for _, grant := range g.ActiveGrants {
		if !grant.RemainingCents.OK {
			continue
		}
		sum += grant.RemainingCents.V / 100
		any = true
	}
	if !any {
		return Balance{}, false
	}
	return Balance{Label: "赠额", Amount: sum, Currency: "USD"}, true
}
