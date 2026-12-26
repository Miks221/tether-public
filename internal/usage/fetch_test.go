package usage

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestReportSanitize(t *testing.T) {
	nan := math.NaN()
	huge := 1e12
	reset := time.Date(2026, 12, 1, 0, 0, 0, 0, time.FixedZone("X", 8*3600))
	rep := Report{
		App: "cursor", Account: "person@example.com", Plan: "Team\nplan",
		FetchedAt: reset, Source: "official", Error: "nope",
		Meters: []Meter{{
			ID: "total", Label: "总计\twith a very long label that should be cut down to forty",
			Percent: &nan, Used: &huge, Limit: f64(-3), ResetsAt: &reset,
		}},
		Balances: []Balance{{Label: "赠额", Amount: math.Inf(1), Currency: "USD"}},
	}
	for i := 0; i < 20; i++ {
		rep.Meters = append(rep.Meters, Meter{ID: "m", Label: "额度"})
	}
	out := Sanitize(rep)
	raw, _ := json.Marshal(out)
	if strings.Contains(string(raw), "person@") || !strings.Contains(out.Account, "pe***@example.com") {
		t.Fatalf("account %q", out.Account)
	}
	if out.Error != ErrUnavailable || strings.Contains(out.Plan, "\n") || out.Source != SourceOfficial {
		t.Fatalf("words %+v", out)
	}
	if len(out.Meters) != 16 {
		t.Fatalf("meters %d", len(out.Meters))
	}
	if out.Meters[0].Percent != nil || out.Meters[0].Used == nil || *out.Meters[0].Used != maxAmount || out.Meters[0].Limit == nil || *out.Meters[0].Limit != 0 {
		t.Fatalf("numbers %+v", out.Meters[0])
	}
	if out.Meters[0].ResetsAt == nil || out.Meters[0].ResetsAt.Location() != time.UTC {
		t.Fatal("reset not utc")
	}
	if len(out.Balances) != 0 {
		t.Fatalf("inf balance kept: %+v", out.Balances)
	}
	if got := maskEmail("a@x.com"); got != "a***@x.com" {
		t.Fatalf("short local %q", got)
	}
	if Sanitize(Report{App: "cursor", Reason: "leak"}).Reason != "" {
		t.Fatal("unknown reason kept")
	}
	if Sanitize(Report{App: "antigravity", Reason: ReasonNotRunning}).Reason != ReasonNotRunning {
		t.Fatal("not_running dropped")
	}
	if Sanitize(Report{App: "cursor", Reason: ReasonEncrypted}).Reason != ReasonEncrypted {
		t.Fatal("source_encrypted dropped")
	}
}

func TestCursorUsage(t *testing.T) {
	const secret = "SUPER-SECRET-ACCESS-TOKEN" // alloc: fake test fixture
	const tooltip = "SECRET-TOOLTIP-must-not-leak"
	var hits []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits = append(hits, r.URL.Path)
		if r.Header.Get("Authorization") != "Bearer "+secret || r.Header.Get("Connect-Protocol-Version") != "1" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "no", http.StatusBadRequest)
			return
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "GetCurrentPeriodUsage"):
			w.Write([]byte(`{"billingCycleEnd":"1767225600000","planUsage":{"totalSpend":5699,"includedSpend":2000,"bonusSpend":3699,"limit":2000,"autoPercentUsed":0.415,"apiPercentUsed":26.31,"totalPercentUsed":4.55},"displayMessage":"` + tooltip + `","bonusTooltip":"` + tooltip + `"}`))
		case strings.HasSuffix(r.URL.Path, "GetPlanInfo"):
			w.Write([]byte(`{"planInfo":{"planName":"Team","price":"$40/mo"}}`))
		case strings.HasSuffix(r.URL.Path, "GetUsageLimitStatusAndActiveGrants"):
			w.Write([]byte(`{"activeGrants":[{"grantId":"g","totalCents":"200000","remainingCents":"200000","grantType":"promo"}]}`))
		default:
			http.Error(w, "no", http.StatusNotFound)
		}
	}))
	defer srv.Close()
	rep := Cursor{
		BaseURL: srv.URL,
		Token: func(context.Context) (string, string, string) {
			return secret, "person@example.com", ""
		},
	}.Fetch(context.Background())
	raw, _ := json.Marshal(rep)
	if strings.Contains(string(raw), secret) || strings.Contains(string(raw), tooltip) || strings.Contains(string(raw), "person@example.com") {
		t.Fatal("report kept a secret or a raw email")
	}
	if rep.Plan != "Team" || rep.Account != "pe***@example.com" || rep.Error != "" || rep.Source != SourceOfficial {
		t.Fatalf("header %+v", rep)
	}
	byID := map[string]Meter{}
	for _, m := range rep.Meters {
		byID[m.ID] = m
	}
	if byID["auto"].Percent == nil || *byID["auto"].Percent != 0.415 || byID["auto"].Label != "Cursor 模型" {
		t.Fatalf("auto %+v", byID["auto"])
	}
	if byID["api"].Percent == nil || *byID["api"].Percent != 26.31 {
		t.Fatalf("api %+v", byID["api"])
	}
	if byID["total"].Percent == nil || *byID["total"].Percent != 4.55 {
		t.Fatalf("total %+v", byID["total"])
	}
	if byID["spend"].Label != "本期花费" || byID["spend"].Used == nil || *byID["spend"].Used != 20 || byID["spend"].Limit == nil || *byID["spend"].Limit != 20 || byID["spend"].Unit != "usd" {
		t.Fatalf("spend %+v", byID["spend"])
	}
	if byID["bonus"].Label != "奖励额度（不计费）" || byID["bonus"].Used == nil || *byID["bonus"].Used != 3699.0/100 || byID["bonus"].Limit != nil {
		t.Fatalf("bonus %+v", byID["bonus"])
	}
	if byID["ondemand"].ID != "" {
		t.Fatal("on-demand without usage-summary")
	}
	if byID["auto"].ResetsAt == nil || byID["auto"].ResetsAt.UnixMilli() != 1767225600000 {
		t.Fatalf("reset %+v", byID["auto"].ResetsAt)
	}
	if len(rep.Balances) != 1 || rep.Balances[0].Amount != 2000 || rep.Balances[0].Currency != "USD" || rep.Balances[0].Label != "赠额" {
		t.Fatalf("grant %+v", rep.Balances)
	}
	if len(hits) != 3 {
		t.Fatalf("hits %v", hits)
	}
}

// usageSession is an unsigned session JWT. alloc: fake test fixture
func usageSession(sub string) string {
	head := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
	body := base64.RawURLEncoding.EncodeToString([]byte(`{"type":"session","sub":"` + sub + `","exp":4102444800}`))
	return head + "." + body + ".sig"
}

type spendCall struct {
	summaryHits   int
	periodBearer  bool
	summaryBearer bool
	cookieOK      bool
}

func fetchSpend(t *testing.T, token, period, summary string, summaryCode int) (Report, spendCall) {
	t.Helper()
	var call spendCall
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "GetCurrentPeriodUsage"):
			call.periodBearer = r.Header.Get("Authorization") == "Bearer "+token
			if !call.periodBearer || period == "" {
				http.Error(w, "no", http.StatusUnauthorized)
				return
			}
			w.Write([]byte(period))
		case strings.HasSuffix(r.URL.Path, "api/usage-summary"):
			call.summaryHits++
			call.summaryBearer = r.Header.Get("Authorization") != ""
			cookie := r.Header.Get("Cookie")
			call.cookieOK = strings.HasPrefix(cookie, "WorkosCursorSessionToken=") &&
				strings.Contains(cookie, "user_moneytest1%3A%3A") &&
				strings.HasSuffix(cookie, token) &&
				!strings.Contains(cookie, "%2E")
			if summaryCode != http.StatusOK {
				http.Error(w, "no", summaryCode)
				return
			}
			w.Write([]byte(summary))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	rep := Cursor{BaseURL: srv.URL, Token: func(context.Context) (string, string, string) {
		return token, "person@example.com", ""
	}}.Fetch(context.Background())
	raw, _ := json.Marshal(rep)
	if strings.Contains(string(raw), token) || strings.Contains(string(raw), "SECRET-TOOLTIP") {
		t.Fatal("report kept a token or a tooltip")
	}
	return rep, call
}

func meterByID(rep Report, id string) Meter {
	for _, m := range rep.Meters {
		if m.ID == id {
			return m
		}
	}
	return Meter{}
}

func TestCursorSpend(t *testing.T) {
	const tooltip = "SECRET-TOOLTIP"
	jwt := usageSession("auth0|user_moneytest1")
	period := func(body string) string {
		return `{"billingCycleEnd":"1767225600000","displayMessage":"` + tooltip + `","planUsage":{` + body + `}}`
	}
	summary := func(plan, demand string) string {
		return `{"membershipType":"pro","billingCycleEnd":"2026-12-31T00:00:00Z","individualUsage":{"plan":{` + plan + `},"onDemand":` + demand + `}}`
	}

	t.Run("bonus against the plan", func(t *testing.T) {
		rep, call := fetchSpend(t, "not-a-jwt", period(`"totalSpend":5699,"includedSpend":2000,"bonusSpend":3699,"limit":2000`), "", http.StatusNotFound)
		if call.summaryHits != 0 {
			t.Fatal("summary called without a session token")
		}
		spend, bonus := meterByID(rep, "spend"), meterByID(rep, "bonus")
		if spend.Used == nil || *spend.Used != 20 || spend.Limit == nil || *spend.Limit != 20 || bonus.Used == nil || *bonus.Used != 3699.0/100 || bonus.Limit != nil {
			t.Fatalf("spend %+v bonus %+v", spend, bonus)
		}
	})

	t.Run("no bonus", func(t *testing.T) {
		rep, _ := fetchSpend(t, "not-a-jwt", period(`"totalSpend":500,"limit":2000`), "", http.StatusNotFound)
		spend, bonus := meterByID(rep, "spend"), meterByID(rep, "bonus")
		if spend.Used == nil || *spend.Used != 5 || spend.Limit == nil || *spend.Limit != 20 || bonus.ID != "" {
			t.Fatalf("spend %+v bonus %+v", spend, bonus)
		}
	})

	t.Run("over the plan limit", func(t *testing.T) {
		rep, _ := fetchSpend(t, "not-a-jwt", period(`"totalSpend":3000,"bonusSpend":0,"limit":2000`), "", http.StatusNotFound)
		spend := meterByID(rep, "spend")
		if spend.Used == nil || *spend.Used != 20 || spend.Limit == nil || *spend.Limit != 20 || meterByID(rep, "bonus").ID != "" {
			t.Fatalf("spend %+v", spend)
		}
	})

	t.Run("on demand off", func(t *testing.T) {
		rep, call := fetchSpend(t, jwt, period(`"totalSpend":9000,"bonusSpend":8000`), summary(`"used":1000,"limit":2000,"breakdown":{"included":1000,"bonus":8000,"total":9000},"autoPercentUsed":3`, `{"enabled":false,"used":0,"limit":null,"remaining":null}`), http.StatusOK)
		if call.summaryHits != 1 || call.summaryBearer || !call.cookieOK || !call.periodBearer {
			t.Fatalf("auth shape hits=%d bearer=%v cookie=%v period=%v", call.summaryHits, call.summaryBearer, call.cookieOK, call.periodBearer)
		}
		spend, bonus, demand := meterByID(rep, "spend"), meterByID(rep, "bonus"), meterByID(rep, "ondemand")
		if spend.Used == nil || *spend.Used != 10 || spend.Limit == nil || *spend.Limit != 20 {
			t.Fatalf("spend %+v", spend)
		}
		if bonus.Used == nil || *bonus.Used != 80 || bonus.Limit != nil {
			t.Fatalf("bonus %+v", bonus)
		}
		if demand.Label != "按需未开启" || demand.Used != nil || demand.Limit != nil || demand.Unit != "" {
			t.Fatalf("demand %+v", demand)
		}
		auto := meterByID(rep, "auto")
		if auto.Percent == nil || *auto.Percent != 3 {
			t.Fatalf("percent from summary %+v", auto)
		}
		if rep.Plan != "pro" {
			t.Fatalf("plan %q", rep.Plan)
		}
	})

	t.Run("on demand on", func(t *testing.T) {
		rep, call := fetchSpend(t, jwt, period(`"totalSpend":1000,"limit":2000`), summary(`"breakdown":{"included":2500,"bonus":0,"total":2500},"limit":2000`, `{"enabled":true,"used":150,"limit":1000,"remaining":850}`), http.StatusOK)
		if !call.cookieOK || call.summaryBearer {
			t.Fatal("summary auth shape")
		}
		spend, demand := meterByID(rep, "spend"), meterByID(rep, "ondemand")
		if spend.Used == nil || *spend.Used != 20 || spend.Limit == nil || *spend.Limit != 20 || meterByID(rep, "bonus").ID != "" {
			t.Fatalf("capped spend %+v", spend)
		}
		if demand.Label != "按需" || demand.Used == nil || *demand.Used != 1.5 || demand.Limit == nil || *demand.Limit != 10 || demand.Unit != "usd" {
			t.Fatalf("demand %+v", demand)
		}
	})

	t.Run("on demand without a limit", func(t *testing.T) {
		rep, _ := fetchSpend(t, jwt, period(`"totalSpend":100,"limit":2000`), summary(`"breakdown":{"included":100,"bonus":50,"total":150},"limit":2000`, `{"enabled":true,"used":250,"limit":null}`), http.StatusOK)
		demand := meterByID(rep, "ondemand")
		if demand.Used == nil || *demand.Used != 2.5 || demand.Limit != nil {
			t.Fatalf("demand %+v", demand)
		}
	})

	t.Run("summary down", func(t *testing.T) {
		rep, call := fetchSpend(t, jwt, period(`"totalSpend":400,"bonusSpend":0,"limit":2000,"autoPercentUsed":1`), "", http.StatusInternalServerError)
		if call.summaryHits != 1 || rep.Error != "" || meterByID(rep, "ondemand").ID != "" {
			t.Fatalf("hits %d err %s demand %s", call.summaryHits, rep.Error, meterByID(rep, "ondemand").ID)
		}
		spend := meterByID(rep, "spend")
		if spend.Used == nil || *spend.Used != 4 || spend.Limit == nil || *spend.Limit != 20 {
			t.Fatalf("spend %+v", spend)
		}
	})

	t.Run("period required", func(t *testing.T) {
		rep, call := fetchSpend(t, jwt, "", summary(`"breakdown":{"included":100,"bonus":0,"total":100},"limit":2000`, `{"enabled":false}`), http.StatusOK)
		if rep.Error != ErrRejected || len(rep.Meters) != 0 || call.summaryHits != 0 {
			t.Fatalf("err %s meters %d summary %d", rep.Error, len(rep.Meters), call.summaryHits)
		}
	})
}

func TestKiroUsageRefusesAStrangeRegion(t *testing.T) {
	asked := false
	rep := Kiro{
		Endpoint: func(string) string { asked = true; return "https://127.0.0.1:1/" },
		Token: func(context.Context) (KiroToken, string) {
			return KiroToken{Access: "x", Region: "attacker.com/", Profile: "arn:p"}, ""
		},
	}.Fetch(context.Background())
	if asked || rep.Error != ErrUnavailable {
		t.Fatalf("asked=%v error=%q", asked, rep.Error)
	}
}

func TestCodexRolloutStaysInsideSessions(t *testing.T) {
	home, other := t.TempDir(), t.TempDir()
	line := `{"timestamp":"2026-11-29T00:00:00Z","payload":{"type":"token_count","rate_limits":{"primary":{"used_percent":40,"window_minutes":300}}}}` + "\n"
	outside := filepath.Join(other, "r.jsonl")
	if err := os.WriteFile(outside, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Join(home, "sessions"), 0o700)
	if _, _, _, ok := lastRateLimits(context.Background(), home, outside); ok {
		t.Fatal("read a rollout outside sessions/")
	}
	inside := filepath.Join(home, "sessions", "r.jsonl")
	if err := os.WriteFile(inside, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok := lastRateLimits(context.Background(), home, inside); !ok {
		t.Fatal("did not read the rollout inside sessions/")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, _, ok := lastRateLimits(ctx, home, inside); ok {
		t.Fatal("kept reading after the context ended")
	}
}

func TestKiroUsage(t *testing.T) {
	const token = "KIRO-ACCESS-must-not-leak" // alloc: fake test fixture
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token || r.Header.Get("X-Amz-Target") != "AmazonCodeWhispererService.GetUsageLimits" {
			http.Error(w, "no", http.StatusForbidden)
			return
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		if body["origin"] != "AI_EDITOR" || body["resourceType"] != "AGENTIC_REQUEST" || body["profileArn"] != "arn:profile" || body["isEmailRequired"] != true {
			http.Error(w, "no", http.StatusBadRequest)
			return
		}
		w.Write([]byte(`{"userInfo":{"email":"a@x.com"},"subscriptionInfo":{"subscriptionTitle":"Pro"},"usageBreakdownList":[{"currentUsage":5,"usageLimit":100,"nextDateReset":1767225600,"freeTrialInfo":{"status":"ACTIVE","currentUsage":1,"usageLimit":10},"bonuses":[{"currentUsage":2,"usageLimit":4,"expiresAt":"2026-12-02T00:00:00Z"}]}]}`))
	}))
	defer srv.Close()
	rep := Kiro{
		Endpoint: func(string) string { return srv.URL + "/" },
		Token: func(context.Context) (KiroToken, string) {
			return KiroToken{Access: token, Region: "us-east-1", Profile: "arn:profile", Email: "a@x.com"}, ""
		},
	}.Fetch(context.Background())
	raw, _ := json.Marshal(rep)
	if strings.Contains(string(raw), token) {
		t.Fatal("report kept the access token")
	}
	if rep.Plan != "Pro" || rep.Account != "a***@x.com" || rep.Error != "" {
		t.Fatalf("header %+v", rep)
	}
	byID := map[string]Meter{}
	for _, m := range rep.Meters {
		byID[m.ID] = m
	}
	if byID["base"].Used == nil || *byID["base"].Used != 5 || byID["base"].Limit == nil || *byID["base"].Limit != 100 || byID["base"].Label != "额度" {
		t.Fatalf("base %+v", byID["base"])
	}
	if byID["trial"].Label != "试用额度" || byID["bonus"].Label != "奖励额度" || byID["bonus"].Used == nil || *byID["bonus"].Used != 2 {
		t.Fatalf("extra %+v %+v", byID["trial"], byID["bonus"])
	}
	if byID["base"].ResetsAt == nil || byID["base"].ResetsAt.Unix() != 1767225600 {
		t.Fatal("reset")
	}
}

func TestAntigravityUsageGroups(t *testing.T) {
	var method string
	var req map[string]any
	rep := Antigravity{Call: func(_ context.Context, m string, in, out any) error {
		method = m
		b, _ := json.Marshal(in)
		json.Unmarshal(b, &req)
		return json.Unmarshal([]byte(`{"userStatus":{
			"email":"person@example.com",
			"planStatus":{"planInfo":{"planName":"Pro","monthlyPromptCredits":50000,"monthlyFlowCredits":150000},"availablePromptCredits":500,"availableFlowCredits":100},
			"cascadeModelConfigData":{"clientModelConfigs":[
				{"label":"Gemini 4 Neon (High)","quotaInfo":{"remainingFraction":1,"resetTime":"2026-11-29T18:43:09Z"}},
				{"label":"Gemini 4 Flash","quotaInfo":{"remainingFraction":1,"resetTime":"2026-11-29T18:43:09Z"}},
				{"label":"Other","quotaInfo":{"remainingFraction":0.5,"resetTime":"2026-12-01T00:00:00Z"}}
			]}
		}}`), out)
	}}.Fetch(context.Background())
	if method != "GetUserStatus" || req["metadata"] == nil {
		t.Fatalf("call %s %#v", method, req)
	}
	if rep.Plan != "Pro" || rep.Account != "pe***@example.com" || rep.Source != SourceOfficial {
		t.Fatalf("header %+v", rep)
	}
	var grouped, other, prompt, flow bool
	for _, m := range rep.Meters {
		switch m.ID {
		case "models-1", "models-2", "models":
			if strings.Contains(m.Label, "等 2 个") {
				grouped = m.Percent != nil && *m.Percent == 0
			}
			if m.Label == "Other" && m.Percent != nil && *m.Percent == 50 {
				other = true
			}
		case "prompt":
			prompt = m.Used != nil && *m.Used == 49500 && m.Limit != nil && *m.Limit == 50000
		case "flow":
			flow = m.Used != nil && *m.Used == 149900 && m.Limit != nil && *m.Limit == 150000
		}
	}
	if !grouped || !other || !prompt || !flow {
		t.Fatalf("meters %+v", rep.Meters)
	}
	if (Antigravity{}).Fetch(context.Background()).Error != ErrUnavailable {
		t.Fatal("missing hub")
	}
}

func TestCodexRateLimits(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "sessions", "2026", "11", "29")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	line := `{"timestamp":"2026-11-29T10:00:00Z","type":"event_msg","payload":{"type":"token_count","info":{"rate_limits":{"primary":{"used_percent":12.5,"window_minutes":300,"resets_at":1767225600},"secondary":{"used_percent":40,"window_minutes":10080,"resets_in_seconds":3600}}}}}`
	older := filepath.Join(dir, "old.jsonl")
	newer := filepath.Join(dir, "new.jsonl")
	os.WriteFile(older, []byte(line+"\n"), 0o600)
	time.Sleep(20 * time.Millisecond)
	os.WriteFile(newer, []byte(`{"timestamp":"2026-11-29T11:00:00Z","type":"event_msg","payload":{"type":"token_count","info":{"rate_limits":{"primary":{"used_percent":80,"window_minutes":300}}}}}`+"\n"), 0o600)
	// a symlink must not be followed out of the sessions tree
	os.Symlink(filepath.Join(t.TempDir(), "elsewhere.jsonl"), filepath.Join(dir, "link.jsonl"))
	rep := Codex{Home: home, Now: func() time.Time { return time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC) }}.Fetch(context.Background())
	if rep.Source != SourceRollout || rep.Error != "" {
		t.Fatalf("header %+v", rep)
	}
	if len(rep.Meters) != 1 || rep.Meters[0].ID != "primary" || rep.Meters[0].Label != "5 小时" || rep.Meters[0].Percent == nil || *rep.Meters[0].Percent != 80 {
		t.Fatalf("newest window %+v", rep.Meters)
	}
	os.WriteFile(newer, []byte(line+"\n"), 0o600)
	rep = Codex{Home: home}.Fetch(context.Background())
	byID := map[string]Meter{}
	for _, m := range rep.Meters {
		byID[m.ID] = m
	}
	if byID["primary"].Label != "5 小时" || byID["secondary"].Label != "每周" {
		t.Fatalf("labels %+v %+v", byID["primary"], byID["secondary"])
	}
	if byID["primary"].ResetsAt == nil || byID["primary"].ResetsAt.Unix() != 1767225600 {
		t.Fatal("primary reset")
	}
	if byID["secondary"].ResetsAt == nil || byID["secondary"].ResetsAt.Sub(time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)) != time.Hour {
		t.Fatalf("secondary reset %v", byID["secondary"].ResetsAt)
	}
	if (Codex{Home: t.TempDir()}).Fetch(context.Background()).Error != ErrUnavailable {
		t.Fatal("no rollout")
	}
}

func TestCodexRelayDisabled(t *testing.T) {
	const secret = "sk-SECRET-TOKEN" // alloc: fake test fixture
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("relay was called while the switch is off")
		http.Error(w, "no", http.StatusForbidden)
	}))
	defer srv.Close()
	home := t.TempDir()
	body := "model_provider = \"deepspace\"\n[model_providers.deepspace]\nbase_url = \"" + srv.URL + "\"\nexperimental_bearer_token = \"" + secret + "\"\n"
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	rep := Codex{Home: home, Relay: false}.Fetch(context.Background())
	raw, _ := json.Marshal(rep)
	if strings.Contains(string(raw), secret) || rep.Error != ErrDisabled || rep.Source != "" {
		t.Fatalf("disabled %+v %s", rep, raw)
	}
}

func TestCodexRelayMagpie(t *testing.T) {
	const secret = "sk-MAGPIE-TOKEN" // alloc: fake test fixture
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		if r.Header.Get("Authorization") != "Bearer "+secret {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/magpie/quotas"):
			w.Write([]byte(`{"object":"list","data":[{"provider":"deepspace","name":"DeepSpace Codex","kind":"balance","user":"person@example.com","windows":[{"used_percent":10,"window_minutes":300,"resets_at":1767225600}],"balance":"$73.78"}]}`))
		case strings.HasSuffix(r.URL.Path, "/magpie/usage"):
			w.Write([]byte(`{"period":"30d","calls":10476,"cost":3700.43}`))
		default:
			http.Error(w, "no", http.StatusNotFound)
		}
	}))
	defer srv.Close()
	home := t.TempDir()
	body := "model_provider = \"deepspace\"\n[model_providers.deepspace]\nbase_url = \"" + srv.URL + "/v1\"\nexperimental_bearer_token = \"" + secret + "\"\n"
	os.WriteFile(filepath.Join(home, "config.toml"), []byte(body), 0o600)
	rep := Codex{Home: home, Relay: true}.Fetch(context.Background())
	raw, _ := json.Marshal(rep)
	if strings.Contains(string(raw), secret) || strings.Contains(string(raw), "person@example.com") {
		t.Fatal("report kept a token or a raw email")
	}
	if rep.Source != SourceRelay || rep.Account != "pe***@example.com" || rep.Error != "" {
		t.Fatalf("header %+v", rep)
	}
	if len(rep.Balances) != 1 || rep.Balances[0].Amount != 73.78 || rep.Balances[0].Currency != "USD" {
		t.Fatalf("balance %+v", rep.Balances)
	}
	var spend, calls, window bool
	for _, m := range rep.Meters {
		switch m.ID {
		case "spend":
			spend = m.Label == "30 天花费" && m.Used != nil && *m.Used == 3700.43
		case "calls":
			calls = m.Label == "调用" && m.Used != nil && *m.Used == 10476
		case "window-1":
			window = m.Label == "5 小时" && m.Percent != nil && *m.Percent == 10
		}
	}
	if !spend || !calls || !window {
		t.Fatalf("meters %+v paths %v", rep.Meters, paths)
	}
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "magpie") {
			http.NotFound(w, r)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/dashboard/billing/subscription") {
			w.Write([]byte(`{"plan":"pro","hard_limit_usd":120}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/dashboard/billing/usage") {
			w.Write([]byte(`{"total_usage":2500}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer plain.Close()
	body = "model_provider = \"other\"\n[model_providers.other]\nbase_url = \"" + plain.URL + "/v1\"\nenv_key = \"TETHER_TEST_CODEX_TOKEN\"\n"
	os.WriteFile(filepath.Join(home, "config.toml"), []byte(body), 0o600)
	t.Setenv("TETHER_TEST_CODEX_TOKEN", secret)
	rep = Codex{Home: home, Relay: true, Env: os.Getenv}.Fetch(context.Background())
	raw, _ = json.Marshal(rep)
	if strings.Contains(string(raw), secret) || rep.Plan != "pro" {
		t.Fatalf("openai %+v", rep)
	}
	if len(rep.Meters) != 1 || rep.Meters[0].Used == nil || *rep.Meters[0].Used != 25 || rep.Meters[0].Limit == nil || *rep.Meters[0].Limit != 120 {
		t.Fatalf("openai meter %+v", rep.Meters)
	}
	bad := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("token sent to a non-https host")
	}))
	defer bad.Close()
	// bad.URL is http://127.0.0.1, which is allowed. Point at an http host that is not loopback by rewriting the config.
	os.WriteFile(filepath.Join(home, "config.toml"), []byte("model_provider = \"other\"\n[model_providers.other]\nbase_url = \"http://example.com/v1\"\nexperimental_bearer_token = \""+secret+"\"\n"), 0o600)
	rep = Codex{Home: home, Relay: true}.Fetch(context.Background())
	raw, _ = json.Marshal(rep)
	if rep.Error != ErrUnsupported || strings.Contains(string(raw), secret) {
		t.Fatalf("refused %+v", rep)
	}
}

func TestDSHBalance(t *testing.T) {
	const key = "sk-DEEPSEEK-must-not-leak" // alloc: fake test fixture
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if r.URL.Path != "/user/balance" || r.Header.Get("Authorization") != "Bearer "+key {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		w.Write([]byte(`{"is_available":true,"balance_infos":[{"currency":"CNY","total_balance":"12.50","granted_balance":"1.25","topped_up_balance":"11.25"}]}`))
	}))
	defer srv.Close()
	if (DSH{}).Fetch(context.Background()).Error != ErrDisabled {
		t.Fatal("empty key file must be disabled")
	}
	path := filepath.Join(t.TempDir(), "deepseek.key")
	if err := os.WriteFile(path, []byte(key+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rep := DSH{KeyFile: path, BaseURL: srv.URL}.Fetch(context.Background())
	raw, _ := json.Marshal(rep)
	if strings.Contains(string(raw), key) {
		t.Fatal("report kept the key")
	}
	if rep.Source != SourceDeepSeek || rep.Error != "" || len(rep.Balances) != 3 {
		t.Fatalf("balance %+v", rep)
	}
	if rep.Balances[0].Label != "余额" || rep.Balances[0].Amount != 12.5 || rep.Balances[0].Currency != "CNY" {
		t.Fatalf("total %+v", rep.Balances[0])
	}
	if rep.Balances[1].Label != "赠额" || rep.Balances[2].Label != "充值" {
		t.Fatalf("parts %+v", rep.Balances)
	}
	if runtime.GOOS == "windows" {
		return
	}
	loose := filepath.Join(t.TempDir(), "loose.key")
	os.WriteFile(loose, []byte(key+"\n"), 0o644)
	before := hits
	rep = DSH{KeyFile: loose, BaseURL: srv.URL}.Fetch(context.Background())
	if rep.Error != ErrRejected || hits != before {
		t.Fatalf("loose file %s hits %d->%d", rep.Error, before, hits)
	}
	raw, _ = json.Marshal(rep)
	if strings.Contains(string(raw), key) {
		t.Fatal("loose file was read into the report")
	}
}
