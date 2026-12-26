package mail

// Content checks shared by the mailbox and the local MCP proxy: characters
// that do not show are removed first, then the text is checked for the
// shapes of keys and tokens. The check only catches a key pasted by
// mistake; it cannot stop one sent on purpose.

import (
	"regexp"
	"strings"
	"unicode"
)

// Clean removes the characters that do not show (format, private use and
// control characters other than newline and tab, variation selectors,
// other default-ignorable code points and tag characters) and turns the
// line and paragraph separators into newlines. It returns the cleaned text
// and how many characters it removed. s must be valid UTF-8.
func Clean(s string) (string, int) {
	var b strings.Builder
	b.Grow(len(s))
	removed := 0
	for _, r := range s {
		switch {
		case r == '\u2028' || r == '\u2029':
			b.WriteByte('\n')
		case r == '\n' || r == '\t':
			b.WriteRune(r)
		case unicode.Is(unicode.Cc, r), unicode.Is(unicode.Cf, r), unicode.Is(unicode.Co, r),
			unicode.Is(unicode.Variation_Selector, r), unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r),
			r >= 0xE0000 && r <= 0xE007F:
			removed++
		default:
			b.WriteRune(r)
		}
	}
	return b.String(), removed
}

// secretRule is one key or token shape; only its name is ever reported.
type secretRule struct {
	name string
	re   *regexp.Regexp
}

var secretRules = []secretRule{
	// the PEM and PGP patterns are split so that the repository's own scan
	// for pasted keys does not take this file for one
	{"pem_private_key", regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIV` + `ATE KEY-----`)},
	{"pgp_private_key", regexp.MustCompile(`-----BEGIN PGP PRIV` + `ATE KEY BLOCK-----`)},
	{"age_secret_key", regexp.MustCompile(`\bAGE-SECRET-KEY-1[0-9A-Z]{20,}`)},
	{"aws_access_key", regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`)},
	{"aliyun_access_key", regexp.MustCompile(`\bLTAI[0-9A-Za-z]{12,30}\b`)},
	{"google_api_key", regexp.MustCompile(`\bAIza[0-9A-Za-z_\-]{35}`)},
	{"github_token", regexp.MustCompile(`\b(?:gh[pousr]_[0-9A-Za-z]{30,}|github_pat_[0-9A-Za-z_]{22,})`)},
	{"gitlab_token", regexp.MustCompile(`\bglpat-[0-9A-Za-z_\-]{20,}`)},
	{"xai_key", regexp.MustCompile(`\bxai-[0-9A-Za-z]{20,}`)},
	{"sk_key", regexp.MustCompile(`\bsk-(?:proj-|ant-|or-)?[0-9A-Za-z_\-]{20,}`)},
	{"slack_token", regexp.MustCompile(`\bxox[abposre]-[0-9A-Za-z\-]{10,}`)},
	{"tailscale_key", regexp.MustCompile(`\btskey-[0-9A-Za-z\-]{16,}`)},
	{"onepassword_token", regexp.MustCompile(`\bops_[0-9A-Za-z_\-]{20,}`)},
	{"jwt", regexp.MustCompile(`\beyJ[0-9A-Za-z_\-]{8,}\.eyJ[0-9A-Za-z_\-]{8,}\.[0-9A-Za-z_\-]{8,}`)},
	{"tether_key", regexp.MustCompile(`\btm[bw]_[0-9a-f]{64}\b`)},
	{"tether_pair_link", regexp.MustCompile(`#pair=[0-9A-Za-z_\-.]{16,}`)},
}

// SecretShape returns the name of the first key or token shape in s, or ""
// when there is none. s should be cleaned first (Clean), so that characters
// that do not show cannot split a key.
func SecretShape(s string) string {
	for _, r := range secretRules {
		if r.re.MatchString(s) {
			return r.name
		}
	}
	return ""
}

// SecretRuleNames lists the rules, for the tool description and tests.
func SecretRuleNames() []string {
	out := make([]string, len(secretRules))
	for i, r := range secretRules {
		out[i] = r.name
	}
	return out
}
