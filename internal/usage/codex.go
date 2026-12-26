package usage

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
)

// Codex reads the newest rollout's rate limits. When Relay is set and the
// local config names a custom model provider, it asks that provider instead
// and only then decodes the provider's token. Env supplies env_key values;
// it is not called while Relay is false.
type Codex struct {
	Home  string
	Relay bool
	Env   func(string) string
	HTTP  *http.Client
	Now   func() time.Time
}

type codexHead struct {
	ModelProvider string `toml:"model_provider"`
}

type codexProvider struct {
	BaseURL string `toml:"base_url"`
	Token   string `toml:"experimental_bearer_token"`
	EnvKey  string `toml:"env_key"`
}

type codexFull struct {
	ModelProviders map[string]codexProvider `toml:"model_providers"`
}

// Fetch returns a rollout report, a relay report, or a disabled report.
// A custom provider with Relay false never decodes the token fields.
func (c Codex) Fetch(ctx context.Context) Report {
	now := nowOf(c.Now)
	kind, base, token, email, fault := c.provider()
	switch kind {
	case "disabled":
		return Sanitize(Report{App: "codex", FetchedAt: now, Error: ErrDisabled})
	case "fault":
		return Sanitize(Report{App: "codex", FetchedAt: now, Error: fault})
	case "relay":
		rep := c.relay(ctx, base, token, now)
		if rep.Account == "" {
			rep.Account = email
		}
		return Sanitize(rep)
	default:
		return Sanitize(c.rollout(ctx, now))
	}
}

// provider classifies config.toml. kind is "official", "relay", "disabled"
// or "fault". Token and the user email are empty unless kind is relay.
func (c Codex) provider() (kind, base, token, email, fault string) {
	if c.Home == "" {
		return "fault", "", "", "", ErrUnavailable
	}
	raw, err := os.ReadFile(filepath.Join(c.Home, "config.toml"))
	if os.IsNotExist(err) {
		return "official", "", "", "", ""
	}
	if err != nil {
		return "fault", "", "", "", ErrUnavailable
	}
	var head codexHead
	if toml.Unmarshal(raw, &head) != nil {
		return "fault", "", "", "", ErrUnavailable
	}
	name := strings.TrimSpace(head.ModelProvider)
	if name == "" || name == "openai" {
		return "official", "", "", "", ""
	}
	if !c.Relay {
		return "disabled", "", "", "", ""
	}
	var full codexFull
	if toml.Unmarshal(raw, &full) != nil {
		return "fault", "", "", "", ErrUnavailable
	}
	p, ok := full.ModelProviders[name]
	if !ok {
		return "fault", "", "", "", ErrNotLoggedIn
	}
	token = strings.TrimSpace(p.Token)
	if token == "" && p.EnvKey != "" && c.Env != nil {
		token = strings.TrimSpace(c.Env(p.EnvKey))
	}
	if token == "" {
		return "fault", "", "", "", ErrNotLoggedIn
	}
	if !allowedEndpoint(strings.TrimSpace(p.BaseURL)) {
		return "fault", "", "", "", ErrUnsupported
	}
	return "relay", strings.TrimSpace(p.BaseURL), token, "", ""
}

func (c Codex) rollout(ctx context.Context, now time.Time) Report {
	rep := Report{App: "codex", FetchedAt: now, Source: SourceRollout}
	path, ok := newestRollout(c.Home)
	if !ok {
		rep.Error = ErrUnavailable
		rep.Source = ""
		return rep
	}
	primary, secondary, at, ok := lastRateLimits(ctx, c.Home, path)
	if !ok {
		rep.Error = ErrUnavailable
		rep.Source = ""
		return rep
	}
	if m, ok := rateMeter("primary", primary, at, now); ok {
		rep.Meters = append(rep.Meters, m)
	}
	if m, ok := rateMeter("secondary", secondary, at, now); ok {
		rep.Meters = append(rep.Meters, m)
	}
	if len(rep.Meters) == 0 {
		rep.Error = ErrUnavailable
		rep.Source = ""
	}
	return rep
}

type rateWindow struct {
	UsedPercent     flex            `json:"used_percent"`
	WindowMinutes   flex            `json:"window_minutes"`
	ResetsAt        json.RawMessage `json:"resets_at"`
	ResetsInSeconds flex            `json:"resets_in_seconds"`
}

func rateMeter(id string, w *rateWindow, event, now time.Time) (Meter, bool) {
	if w == nil || !w.UsedPercent.OK {
		return Meter{}, false
	}
	m := Meter{ID: id, Label: windowLabel(int(w.WindowMinutes.V)), Percent: f64(w.UsedPercent.V)}
	if !w.WindowMinutes.OK {
		m.Label = "额度"
	}
	if t, ok := parseWhen(w.ResetsAt); ok {
		m.ResetsAt = &t
	} else if w.ResetsInSeconds.OK {
		base := event
		if base.IsZero() {
			base = now
		}
		t := base.Add(time.Duration(w.ResetsInSeconds.V * float64(time.Second)))
		m.ResetsAt = &t
	}
	return m, true
}

func windowLabel(minutes int) string {
	switch {
	case minutes == 300:
		return "5 小时"
	case minutes == 10080:
		return "每周"
	case minutes > 0 && minutes%1440 == 0:
		return fmt.Sprintf("%d 天", minutes/1440)
	case minutes > 0 && minutes%60 == 0:
		return fmt.Sprintf("%d 小时", minutes/60)
	case minutes > 0:
		return fmt.Sprintf("%d 分钟", minutes)
	default:
		return "额度"
	}
}

func newestRollout(home string) (string, bool) {
	var best string
	var bestTime time.Time
	for _, dir := range []string{"sessions", "archived_sessions"} {
		root := filepath.Join(home, dir)
		_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d == nil {
				return nil
			}
			if d.Type()&os.ModeSymlink != 0 {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if d.IsDir() || !strings.EqualFold(filepath.Ext(path), ".jsonl") {
				return nil
			}
			info, err := d.Info()
			if err != nil || !info.Mode().IsRegular() {
				return nil
			}
			if best == "" || info.ModTime().After(bestTime) {
				best, bestTime = path, info.ModTime()
			}
			return nil
		})
	}
	return best, best != ""
}

// maxRolloutLine is the longest line read back; a longer one is skipped.
const maxRolloutLine = 32 << 20

// insideRollouts reports whether path, with symlinks resolved, is under
// home's sessions/ or archived_sessions/.
func insideRollouts(home, path string) bool {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	for _, dir := range []string{"sessions", "archived_sessions"} {
		root, err := filepath.EvalSymlinks(filepath.Join(home, dir))
		if err != nil {
			continue
		}
		if rel, err := filepath.Rel(root, real); err == nil && rel != "." && rel != ".." &&
			!strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
			return true
		}
	}
	return false
}

func lastRateLimits(ctx context.Context, home, path string) (primary, secondary *rateWindow, at time.Time, ok bool) {
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() || !insideRollouts(home, path) {
		return nil, nil, time.Time{}, false
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, time.Time{}, false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || !os.SameFile(before, st) {
		return nil, nil, time.Time{}, false
	}
	const chunk = 256 << 10
	size := st.Size()
	var carry []byte
	for off := size; off > 0; {
		if ctx.Err() != nil {
			return nil, nil, time.Time{}, false
		}
		if len(carry) > maxRolloutLine {
			carry = nil // inside an overlong line: drop it, keep reading backwards
		}
		n := int64(chunk)
		if n > off {
			n = off
		}
		off -= n
		buf := make([]byte, n)
		if _, err := f.ReadAt(buf, off); err != nil && err != io.EOF {
			return nil, nil, time.Time{}, false
		}
		buf = append(buf, carry...)
		lines := bytes.Split(buf, []byte("\n"))
		carry = append([]byte(nil), lines[0]...)
		for i := len(lines) - 1; i >= 1; i-- {
			if p, s, when, found := parseRateLine(lines[i]); found {
				return p, s, when, true
			}
		}
		if off == 0 {
			if p, s, when, found := parseRateLine(carry); found {
				return p, s, when, true
			}
		}
	}
	return nil, nil, time.Time{}, false
}

func parseRateLine(line []byte) (*rateWindow, *rateWindow, time.Time, bool) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 || line[0] != '{' {
		return nil, nil, time.Time{}, false
	}
	var ev struct {
		Timestamp string `json:"timestamp"`
		Payload   struct {
			Type string `json:"type"`
			Info struct {
				RateLimits json.RawMessage `json:"rate_limits"`
			} `json:"info"`
			RateLimits json.RawMessage `json:"rate_limits"`
		} `json:"payload"`
	}
	if json.Unmarshal(line, &ev) != nil || ev.Payload.Type != "token_count" {
		return nil, nil, time.Time{}, false
	}
	raw := ev.Payload.Info.RateLimits
	if len(bytes.TrimSpace(raw)) == 0 || string(raw) == "null" {
		raw = ev.Payload.RateLimits
	}
	if len(bytes.TrimSpace(raw)) == 0 || string(raw) == "null" {
		return nil, nil, time.Time{}, false
	}
	var limits struct {
		Primary   *rateWindow `json:"primary"`
		Secondary *rateWindow `json:"secondary"`
	}
	if json.Unmarshal(raw, &limits) != nil {
		return nil, nil, time.Time{}, false
	}
	if limits.Primary == nil && limits.Secondary == nil {
		return nil, nil, time.Time{}, false
	}
	when, _ := time.Parse(time.RFC3339Nano, ev.Timestamp)
	return limits.Primary, limits.Secondary, when, true
}

func (c Codex) relay(ctx context.Context, base, token string, now time.Time) Report {
	rep := Report{App: "codex", FetchedAt: now, Source: SourceRelay}
	var quotas magpieQuotas
	err := doJSON(ctx, c.HTTP, http.MethodGet, joinURL(base, "magpie/quotas"), token, nil, nil, &quotas)
	if err == nil && (quotas.Object == "list" || len(quotas.Data) > 0) {
		rep.Account, rep.Balances, rep.Meters = quotas.report()
		var usage magpieUsage
		if doJSON(ctx, c.HTTP, http.MethodGet, joinURL(base, "magpie/usage"), token, nil, nil, &usage) == nil {
			rep.Meters = append(rep.Meters, usage.meters()...)
		}
		return rep
	}
	if fault := faultOf(err); err != nil && fault == ErrRejected {
		rep.Error = ErrRejected
		rep.Source = ""
		return rep
	}
	var sub oaiSubscription
	var use oaiUsage
	subErr := doJSON(ctx, c.HTTP, http.MethodGet, joinURL(base, "dashboard/billing/subscription"), token, nil, nil, &sub)
	useErr := doJSON(ctx, c.HTTP, http.MethodGet, joinURL(base, "dashboard/billing/usage"), token, nil, nil, &use)
	if subErr != nil && useErr != nil {
		rep.Error = faultOf(subErr)
		rep.Source = ""
		return rep
	}
	if sub.Plan != "" {
		rep.Plan = sub.Plan
	}
	if use.TotalUsage.OK || sub.HardLimitUSD.OK {
		m := Meter{ID: "spend", Label: "本期花费", Unit: "usd"}
		if use.TotalUsage.OK {
			m.Used = f64(use.TotalUsage.V / 100)
		}
		if sub.HardLimitUSD.OK {
			m.Limit = f64(sub.HardLimitUSD.V)
		}
		if t, ok := parseWhen(sub.AccessUntil); ok {
			m.ResetsAt = &t
		}
		rep.Meters = append(rep.Meters, m)
	}
	return rep
}

type magpieQuotas struct {
	Object string `json:"object"`
	Data   []struct {
		Name    string `json:"name"`
		Kind    string `json:"kind"`
		User    string `json:"user"`
		Balance string `json:"balance"`
		Windows []struct {
			UsedPercent   flex            `json:"used_percent"`
			WindowMinutes flex            `json:"window_minutes"`
			ResetsAt      json.RawMessage `json:"resets_at"`
		} `json:"windows"`
	} `json:"data"`
}

func (q magpieQuotas) report() (account string, balances []Balance, meters []Meter) {
	for _, row := range q.Data {
		if account == "" {
			account = row.User
		}
		if strings.EqualFold(row.Kind, "balance") || row.Balance != "" {
			if amount, currency, ok := parseMoney(row.Balance); ok {
				label := row.Name
				if label == "" {
					label = "余额"
				}
				balances = append(balances, Balance{Label: label, Amount: amount, Currency: currency})
			}
		}
		for i, w := range row.Windows {
			if !w.UsedPercent.OK {
				continue
			}
			m := Meter{ID: fmt.Sprintf("window-%d", i+1), Label: windowLabel(int(w.WindowMinutes.V)), Percent: f64(w.UsedPercent.V)}
			if !w.WindowMinutes.OK {
				m.Label = "额度"
			}
			if t, ok := parseWhen(w.ResetsAt); ok {
				m.ResetsAt = &t
			}
			meters = append(meters, m)
		}
	}
	return account, balances, meters
}

func parseMoney(s string) (float64, string, bool) {
	s = strings.TrimSpace(s)
	currency := ""
	switch {
	case strings.HasPrefix(s, "$"):
		currency, s = "USD", strings.TrimPrefix(s, "$")
	case strings.HasPrefix(s, "¥"), strings.HasPrefix(s, "￥"):
		currency, s = "CNY", strings.TrimLeft(s, "¥￥")
	case strings.HasPrefix(s, "€"):
		currency, s = "EUR", strings.TrimPrefix(s, "€")
	default:
		if i := strings.LastIndex(s, " "); i > 0 {
			currency = strings.ToUpper(strings.TrimSpace(s[i+1:]))
			s = s[:i]
		}
	}
	s = strings.ReplaceAll(strings.TrimSpace(s), ",", "")
	var n flex
	if json.Unmarshal([]byte(s), &n) != nil || !n.OK {
		return 0, "", false
	}
	if currency != "USD" && currency != "CNY" && currency != "EUR" {
		currency = ""
	}
	return n.V, currency, true
}

type magpieUsage struct {
	Period string `json:"period"`
	Calls  flex   `json:"calls"`
	Cost   flex   `json:"cost"`
}

func (u magpieUsage) meters() []Meter {
	var out []Meter
	if u.Cost.OK {
		label := "花费"
		if u.Period == "30d" {
			label = "30 天花费"
		}
		out = append(out, Meter{ID: "spend", Label: label, Used: f64(u.Cost.V), Unit: "usd"})
	}
	if u.Calls.OK {
		out = append(out, Meter{ID: "calls", Label: "调用", Used: f64(u.Calls.V)})
	}
	return out
}

type oaiSubscription struct {
	Plan         string          `json:"plan"`
	HardLimitUSD flex            `json:"hard_limit_usd"`
	AccessUntil  json.RawMessage `json:"access_until"`
}

type oaiUsage struct {
	TotalUsage flex `json:"total_usage"`
}
