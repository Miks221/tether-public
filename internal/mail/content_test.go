package mail

import (
	"strings"
	"testing"
)

// The key shapes are put together at run time so that no sample sits in the
// source as one string (the repository's pre-push scan would stop it).
func j(parts ...string) string { return strings.Join(parts, "") }

func secretSamples() map[string]string {
	return map[string]string{
		"pem_private_key":   j("-----BEGIN ", "RSA PRIVATE", " KEY-----\nMIIB"),
		"pgp_private_key":   j("-----BEGIN PGP ", "PRIVATE KEY BLOCK-----"),
		"age_secret_key":    j("AGE-SECRET-", "KEY-1", strings.Repeat("QZ7", 20)),
		"aws_access_key":    j("AK", "IA", "ABCDEFGH23456789"),
		"aliyun_access_key": j("LT", "AI", "5tq9ZxQ8mN4pR2sW"),
		"google_api_key":    j("AI", "za", strings.Repeat("Sy_d", 9)[:35]),
		"github_token":      j("gh", "p_", strings.Repeat("A1b2", 9)),
		"gitlab_token":      j("gl", "pat-", strings.Repeat("x9Y", 8)),
		"xai_key":           j("xa", "i-", strings.Repeat("Ab3", 10)),
		"sk_key":            j("s", "k-", strings.Repeat("Zq8", 10)),
		"slack_token":       j("xo", "xb-", "1234567890-abcdefghij"),
		"tailscale_key":     j("ts", "key-", "auth-kAbc123CNTRL-xyz"),
		"onepassword_token": j("op", "s_", strings.Repeat("eyJ", 10)),
		"jwt":               j("ey", "JhbGciOiJIUzI1NiJ9", ".", "ey", "JzdWIiOiIxMjM0NSJ9", ".", "abcdefghijklmnop"),
		"tether_key":        j("tm", "b_", strings.Repeat("0a", 32)),
		"tether_pair_link":  j("https://relay.example.com/#", "pair=", "abcdefghijklmnopqrstu"),
	}
}

func TestContentStripsInvisible(t *testing.T) {
	got, n := Clean("a\u202Eb\u200Bc")
	if got != "abc" || n != 2 {
		t.Fatalf("Clean: %q %d", got, n)
	}
	got, n = Clean("one\u2028two\u2029three\r\n\tx")
	if got != "one\ntwo\nthree\n\tx" || n != 1 { // \r is a control character
		t.Fatalf("separators: %q %d", got, n)
	}
	for _, r := range []rune{'\uFE0F', '\U000E0041', '\uE000', '\u034F', '\u3164', '\u0007', '\u00AD'} {
		if got, n := Clean("x" + string(r) + "y"); got != "xy" || n != 1 {
			t.Fatalf("U+%04X kept: %q %d", r, got, n)
		}
	}
	if got, n := Clean("中文 emoji 😀 ok"); got != "中文 emoji 😀 ok" || n != 0 {
		t.Fatalf("visible text changed: %q %d", got, n)
	}
}

func TestContentSplitSecretRefused(t *testing.T) {
	samples := secretSamples()
	if len(samples) != len(SecretRuleNames()) {
		t.Fatalf("a sample per rule: %d samples, %d rules", len(samples), len(SecretRuleNames()))
	}
	for name, s := range samples {
		if got := SecretShape("前面 " + s + " 后面"); got != name {
			t.Fatalf("%s: got %q", name, got)
		}
	}
	// split by characters that do not show: found once cleaned
	tok := samples["github_token"]
	for _, sep := range []string{"\u200B", "\u034F"} {
		split := tok[:6] + sep + tok[6:]
		if SecretShape(split) == "github_token" {
			t.Fatalf("the split token matched before cleaning (the test proves nothing)")
		}
		cleaned, _ := Clean(split)
		if SecretShape(cleaned) != "github_token" {
			t.Fatalf("split with %U not caught after cleaning", []rune(sep)[0])
		}
	}
}

func TestContentNoFalsePositive(t *testing.T) {
	for _, s := range []string{
		"这个方案 risk-free，sk-learn 也能用",
		"ask-me-anything, desk-top, task-list",
		"AKIA 是个前缀，不是钥匙",
		"see https://example.com/#pairing and #pair=",
		"eyJhbGciOiJ is half a header",
		"ops_team and tskey-short and xai-x",
		"ghp_short",
		"tmb_not-hex",
	} {
		if got := SecretShape(s); got != "" {
			t.Fatalf("%q matched %s", s, got)
		}
	}
}
