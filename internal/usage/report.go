// Package usage reads how much of Cursor, Kiro, Antigravity, Codex and DSH
// is left and returns one sanitized report. Tokens and keys stay with the
// caller; this package never logs them and never puts them in a report.
package usage

import (
	"math"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Error words a report may carry. Anything else is rewritten to unavailable.
const (
	ErrNotLoggedIn = "not-logged-in"
	ErrUnavailable = "unavailable"
	ErrNetwork     = "network"
	ErrRejected    = "rejected"
	ErrDisabled    = "disabled"
	ErrUnsupported = "unsupported"
)

// Reason words that may sit beside ErrUnavailable. Anything else is dropped.
const (
	ReasonEncrypted   = "source_encrypted"
	ReasonDeviceBound = "source_device_bound"
	ReasonNotRunning  = "not_running"
)

// Sources a report may name.
const (
	SourceOfficial = "official"
	SourceRollout  = "rollout"
	SourceRelay    = "relay"
	SourceDeepSeek = "deepseek"
)

// Apps are the only names usage.get accepts, in a stable order.
var Apps = []string{"cursor", "kiro", "antigravity", "codex", "dsh"}

// ValidApp reports whether app is one of Apps.
func ValidApp(app string) bool {
	for _, a := range Apps {
		if a == app {
			return true
		}
	}
	return false
}

// Report is what the node stores and what the page draws. Account is a
// masked email. Strings are one line. Numbers are clamped.
type Report struct {
	App       string    `json:"app"`
	Account   string    `json:"account,omitempty"`
	Plan      string    `json:"plan,omitempty"`
	FetchedAt time.Time `json:"fetched_at"`
	Source    string    `json:"source,omitempty"`
	Meters    []Meter   `json:"meters,omitempty"`
	Balances  []Balance `json:"balances,omitempty"`
	Error     string    `json:"error,omitempty"`
	Reason    string    `json:"reason,omitempty"`
}

// Meter is one bar: a percent, or used against a limit, and when it resets.
type Meter struct {
	ID       string     `json:"id"`
	Label    string     `json:"label"`
	Percent  *float64   `json:"percent,omitempty"`
	Used     *float64   `json:"used,omitempty"`
	Limit    *float64   `json:"limit,omitempty"`
	Unit     string     `json:"unit,omitempty"`
	ResetsAt *time.Time `json:"resets_at,omitempty"`
}

// Balance is a sum of money or credits, not a bar.
type Balance struct {
	Label    string  `json:"label"`
	Amount   float64 `json:"amount"`
	Currency string  `json:"currency"`
}

const (
	maxPercent = 1000
	maxAmount  = 1e9
	maxRunes   = 40
)

// Sanitize returns a copy safe to store and to send: emails masked, numbers
// clamped, strings one line and short, and only the known error and source
// words. A NaN or an infinity is dropped rather than clamped.
func Sanitize(r Report) Report {
	out := Report{
		App:       oneLine(r.App, 16),
		Plan:      oneLine(r.Plan, maxRunes),
		FetchedAt: r.FetchedAt.UTC(),
		Source:    oneLine(r.Source, 16),
		Error:     oneLine(r.Error, 24),
		Reason:    oneLine(r.Reason, 32),
	}
	if !ValidApp(out.App) {
		out.App = ""
	}
	if email := maskEmail(r.Account); email != "" {
		out.Account = email
	}
	switch out.Source {
	case SourceOfficial, SourceRollout, SourceRelay, SourceDeepSeek:
	default:
		out.Source = ""
	}
	switch out.Error {
	case "", ErrNotLoggedIn, ErrUnavailable, ErrNetwork, ErrRejected, ErrDisabled, ErrUnsupported:
	default:
		out.Error = ErrUnavailable
	}
	switch out.Reason {
	case "", ReasonEncrypted, ReasonDeviceBound, ReasonNotRunning:
	default:
		out.Reason = ""
	}
	for _, m := range r.Meters {
		sm := Meter{
			ID:    oneLine(m.ID, 24),
			Label: oneLine(m.Label, maxRunes),
			Unit:  oneLine(m.Unit, 16),
		}
		if sm.ID == "" || sm.Label == "" {
			continue
		}
		sm.Percent = clampPtr(m.Percent, maxPercent)
		sm.Used = clampPtr(m.Used, maxAmount)
		sm.Limit = clampPtr(m.Limit, maxAmount)
		if m.ResetsAt != nil && !m.ResetsAt.IsZero() {
			t := m.ResetsAt.UTC()
			sm.ResetsAt = &t
		}
		out.Meters = append(out.Meters, sm)
		if len(out.Meters) == 16 {
			break
		}
	}
	for _, b := range r.Balances {
		amount, ok := clamp(b.Amount, maxAmount)
		if !ok {
			continue
		}
		sb := Balance{Label: oneLine(b.Label, maxRunes), Amount: amount, Currency: oneLine(b.Currency, 8)}
		if sb.Label == "" {
			continue
		}
		out.Balances = append(out.Balances, sb)
		if len(out.Balances) == 8 {
			break
		}
	}
	return out
}

func clampPtr(p *float64, max float64) *float64 {
	if p == nil {
		return nil
	}
	v, ok := clamp(*p, max)
	if !ok {
		return nil
	}
	return &v
}

func clamp(v, max float64) (float64, bool) {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	if v < 0 {
		v = 0
	}
	if v > max {
		v = max
	}
	return v, true
}

func oneLine(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' || unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) > n {
		s = string([]rune(s)[:n])
	}
	return s
}

// maskEmail keeps the first two runes of the local part. "a" becomes
// "a***@x.com". Anything that is not an email is dropped.
func maskEmail(s string) string {
	s = oneLine(s, 80)
	p := strings.LastIndex(s, "@")
	if p < 1 {
		return ""
	}
	local, domain := s[:p], s[p+1:]
	if domain == "" || strings.ContainsAny(domain, " @") {
		return ""
	}
	return prefixRunes(local, 2) + "***@" + domain
}

func prefixRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		r = r[:n]
	}
	return string(r)
}

func f64(v float64) *float64 { return &v }
