package accounts

import (
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/acctpool"
	"github.com/Miks221/tether-public/internal/codexacct"
)

func TestDetectPaste(t *testing.T) {
	jwt := fakeJWT("auth0|user_a", time.Now().Add(time.Hour), "paste")
	ag := `{"type":"antigravity","refresh_token":"ag-refresh-value","email":"a@x.com","project_id":"p1","expired":"2026-12-01T00:00:00Z"}` // alloc: fake test fixture
	both := `{"type":"antigravity","refresh_token":"ag-refresh-value","tokens":{"refresh_token":"cx-refresh","id_token":"a.b.c"}}`         // alloc: fake test fixture
	codex := `{"tokens":{"refresh_token":"cx-refresh-value","id_token":"a.b.c"},"auth_mode":"chatgpt"}`                                    // alloc: fake test fixture
	apiKey := `{"OPENAI_API_KEY":"sk-test-key-value"}`
	kiro := `{"email":"k@x.com","refreshToken":"kiro-refresh-value","provider":"Github"}`
	kiroNamed := `{"type":"antigravity","refreshToken":"kiro-refresh-value","provider":"Github"}`
	cases := []struct {
		name string
		text string
		app  string
	}{
		{"antigravity", ag, acctpool.AppAntigravity},
		{"antigravity before codex", both, acctpool.AppAntigravity},
		{"codex auth", codex, acctpool.AppCodex},
		{"codex api key", apiKey, acctpool.AppCodex},
		{"kiro export", kiro, acctpool.AppKiro},
		{"kiro when antigravity type has no refresh_token", kiroNamed, acctpool.AppKiro},
		{"cursor jwt", jwt, acctpool.AppCursor},
		{"cursor cookie", "user_01ABCDEF::" + jwt, acctpool.AppCursor},
		{"cursor percent cookie", "user_01ABCDEF%3A%3A" + jwt, acctpool.AppCursor},
		{"misplaced refresh", `{"refresh_token":"loose-token","email":"a@x.com"}`, ""},
		{"camel refresh without provider", `{"type":"antigravity","refreshToken":"camel-token"}`, ""},
		{"garbage", "not a sign-in MARKER-garbage-text", ""},
		{"empty", "   ", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Detect(tc.text)
			if tc.app == "" {
				if err == nil || err.Error() != "unrecognized" || strings.Contains(err.Error(), "MARKER") || strings.Contains(err.Error(), "loose-token") || strings.Contains(err.Error(), "camel-token") {
					t.Fatalf("%s: error leaked or was accepted", tc.name)
				}
				return
			}
			if err != nil || got.App != tc.app {
				t.Fatalf("%s: got %s", tc.name, got.App)
			}
		})
	}
	got, err := Detect(ag)
	if err != nil || got.Email != "a@x.com" || !strings.Contains(string(got.Raw), `"project_id"`) {
		t.Fatal("antigravity fields were not kept")
	}
	_, ident := codexacct.Identity([]byte(apiKey))
	if ident == "" || strings.Contains(ident, "sk-test") {
		t.Fatal("api key identity leaked or was empty")
	}
	cur, err := Detect(jwt)
	if err != nil || cur.Cursor.AccessToken != jwt {
		t.Fatal("cursor token mismatch")
	}
	huge := strings.Repeat("a", 64<<10+1)
	if _, err := Detect(huge); err == nil || strings.Contains(err.Error(), "aaaa") {
		t.Fatal("oversize paste")
	}
}
