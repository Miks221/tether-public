package usage

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"time"
)

// Caller is one hub method. The node passes antigravity.Client.Call.
type Caller func(ctx context.Context, method string, req, resp any) error

// Antigravity reads GetUserStatus. A missing hub is the caller's error,
// returned as unavailable before Call is set.
type Antigravity struct {
	Call Caller
	Now  func() time.Time
}

type agStatus struct {
	UserStatus struct {
		Email      string `json:"email"`
		PlanStatus struct {
			PlanInfo struct {
				PlanName             string `json:"planName"`
				MonthlyPromptCredits flex   `json:"monthlyPromptCredits"`
				MonthlyFlowCredits   flex   `json:"monthlyFlowCredits"`
			} `json:"planInfo"`
			AvailablePromptCredits flex `json:"availablePromptCredits"`
			AvailableFlowCredits   flex `json:"availableFlowCredits"`
		} `json:"planStatus"`
		CascadeModelConfigData struct {
			ClientModelConfigs []struct {
				Label        string `json:"label"`
				ModelOrAlias struct {
					Model string `json:"model"`
				} `json:"modelOrAlias"`
				QuotaInfo *struct {
					RemainingFraction flex            `json:"remainingFraction"`
					ResetTime         json.RawMessage `json:"resetTime"`
				} `json:"quotaInfo"`
			} `json:"clientModelConfigs"`
		} `json:"cascadeModelConfigData"`
	} `json:"userStatus"`
}

// Fetch groups models that share a remaining fraction and a reset time.
func (a Antigravity) Fetch(ctx context.Context) Report {
	now := nowOf(a.Now)
	rep := Report{App: "antigravity", FetchedAt: now, Source: SourceOfficial}
	if a.Call == nil {
		rep.Error = ErrUnavailable
		rep.Source = ""
		return Sanitize(rep)
	}
	var st agStatus
	if err := a.Call(ctx, "GetUserStatus", map[string]any{"metadata": map[string]any{}}, &st); err != nil {
		rep.Error = ErrUnavailable
		rep.Source = ""
		return Sanitize(rep)
	}
	u := st.UserStatus
	rep.Account = u.Email
	rep.Plan = u.PlanStatus.PlanInfo.PlanName
	ps := u.PlanStatus
	if m, ok := creditMeter("prompt", "提示积分", ps.PlanInfo.MonthlyPromptCredits, ps.AvailablePromptCredits); ok {
		rep.Meters = append(rep.Meters, m)
	}
	if m, ok := creditMeter("flow", "流程积分", ps.PlanInfo.MonthlyFlowCredits, ps.AvailableFlowCredits); ok {
		rep.Meters = append(rep.Meters, m)
	}
	rep.Meters = append(rep.Meters, groupModels(u.CascadeModelConfigData.ClientModelConfigs)...)
	return Sanitize(rep)
}

func creditMeter(id, label string, monthly, available flex) (Meter, bool) {
	if !monthly.OK || monthly.V <= 0 {
		return Meter{}, false
	}
	used := monthly.V
	if available.OK {
		used = monthly.V - available.V
	}
	return Meter{ID: id, Label: label, Used: f64(used), Limit: f64(monthly.V), Unit: "credits"}, true
}

type modelGroup struct {
	key      string
	reset    time.Time
	hasReset bool
	frac     float64
	label    string
	n        int
}

func groupModels(models []struct {
	Label        string `json:"label"`
	ModelOrAlias struct {
		Model string `json:"model"`
	} `json:"modelOrAlias"`
	QuotaInfo *struct {
		RemainingFraction flex            `json:"remainingFraction"`
		ResetTime         json.RawMessage `json:"resetTime"`
	} `json:"quotaInfo"`
}) []Meter {
	order := []string{}
	groups := map[string]*modelGroup{}
	for _, m := range models {
		if m.QuotaInfo == nil || !m.QuotaInfo.RemainingFraction.OK {
			continue
		}
		reset, has := parseWhen(m.QuotaInfo.ResetTime)
		key := fmt.Sprintf("%.6f|%t|%s", m.QuotaInfo.RemainingFraction.V, has, reset.UTC().Format(time.RFC3339Nano))
		g := groups[key]
		if g == nil {
			g = &modelGroup{key: key, reset: reset, hasReset: has, frac: m.QuotaInfo.RemainingFraction.V}
			groups[key] = g
			order = append(order, key)
		}
		g.n++
		if g.label == "" {
			g.label = m.Label
			if g.label == "" {
				g.label = m.ModelOrAlias.Model
			}
		}
	}
	sort.SliceStable(order, func(i, j int) bool {
		a, b := groups[order[i]], groups[order[j]]
		if a.hasReset != b.hasReset {
			return a.hasReset
		}
		if a.hasReset && !a.reset.Equal(b.reset) {
			return a.reset.Before(b.reset)
		}
		return a.frac > b.frac
	})
	var out []Meter
	for i, key := range order {
		g := groups[key]
		label := g.label
		if label == "" {
			label = "模型"
		}
		if g.n > 1 {
			label = fmt.Sprintf("%s 等 %d 个", label, g.n)
		}
		id := "models"
		if len(order) > 1 {
			id = fmt.Sprintf("models-%d", i+1)
		}
		pct := (1 - g.frac) * 100
		m := Meter{ID: id, Label: label, Percent: f64(pct)}
		if g.hasReset {
			t := g.reset
			m.ResetsAt = &t
		}
		out = append(out, m)
	}
	return out
}
