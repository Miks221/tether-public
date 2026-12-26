package kiroacct

import "testing"

func TestAccountsExtraction(t *testing.T) {
	builder := `{"email":"a@x.com","accessToken":"AT","refreshToken":"R-builder","clientId":"cid","clientSecret":"csec","authMethod":"IdC","provider":"BuilderId"}`
	social := `{"email":"b@y.com","refreshToken":"R-social","provider":"Github"}`

	cases := []struct {
		name string
		in   string
		want []struct{ kind, provider, email, refresh string }
	}{
		{"lone builder object", builder, []struct{ kind, provider, email, refresh string }{
			{"builder_id", "BuilderId", "a@x.com", "R-builder"}}},
		{"array of one", "[" + builder + "]", []struct{ kind, provider, email, refresh string }{
			{"builder_id", "BuilderId", "a@x.com", "R-builder"}}},
		{"mixed text and fences", "alloa\nkiro 换号\n```json\n" + builder + "\n```\n上面是账号", []struct{ kind, provider, email, refresh string }{
			{"builder_id", "BuilderId", "a@x.com", "R-builder"}}},
		{"two kinds in an array", "[" + builder + "," + social + "]", []struct{ kind, provider, email, refresh string }{
			{"builder_id", "BuilderId", "a@x.com", "R-builder"},
			{"social", "Github", "b@y.com", "R-social"}}},
		{"dup refresh token merged", "[" + builder + "," + builder + "]", []struct{ kind, provider, email, refresh string }{
			{"builder_id", "BuilderId", "a@x.com", "R-builder"}}},
		{"google social", `{"refreshToken":"R-g","provider":"google"}`, []struct{ kind, provider, email, refresh string }{
			{"social", "Google", "", "R-g"}}},
		{"broken json then good", "{bad json, " + social, []struct{ kind, provider, email, refresh string }{
			{"social", "Github", "b@y.com", "R-social"}}},
		{"no account", `{"hello":"world"}`, nil},
		{"no refresh token", `{"clientId":"c","clientSecret":"s"}`, nil},
		{"unknown provider is not social", `{"refreshToken":"r","provider":"facebook"}`, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Accounts(tc.in)
			if len(got) != len(tc.want) {
				t.Fatalf("got %d accounts, want %d: %+v", len(got), len(tc.want), got)
			}
			for i, w := range tc.want {
				a := got[i]
				if string(a.Kind) != w.kind || a.Provider != w.provider || a.Email != w.email || a.refreshToken != w.refresh {
					t.Errorf("account %d = {%s %s %q %q}, want {%s %s %q %q}",
						i, a.Kind, a.Provider, a.Email, a.refreshToken, w.kind, w.provider, w.email, w.refresh)
				}
			}
		})
	}
}

func TestBuilderRegionDefaultAndHash(t *testing.T) {
	got := Accounts(`{"refreshToken":"r","clientId":"c","clientSecret":"s"}`)
	if len(got) != 1 || got[0].region != "us-east-1" {
		t.Fatalf("region default not applied: %+v", got)
	}
	got = Accounts(`{"refreshToken":"r","clientId":"c","clientSecret":"s","region":"eu-west-1"}`)
	if len(got) != 1 || got[0].region != "eu-west-1" {
		t.Fatalf("region not read: %+v", got)
	}
	h := clientIDHash()
	if len(h) != 40 || h != clientIDHash() {
		t.Fatalf("clientIDHash unstable or wrong length: %q", h)
	}
}

func TestSummarizeRedacts(t *testing.T) {
	a := Accounts(`{"email":"a@x.com","refreshToken":"R","clientId":"c","clientSecret":"s"}`)[0]
	s := a.Summarize(1)
	if s.Index != 1 || s.Kind != "builder_id" || s.Provider != "BuilderId" || s.Email != "a@x.com" {
		t.Fatalf("summary = %+v", s)
	}
	blank := Accounts(`{"refreshToken":"R2","provider":"github"}`)[0].Summarize(2)
	if blank.Email != "(待核验)" {
		t.Fatalf("missing email should show placeholder, got %q", blank.Email)
	}
}
