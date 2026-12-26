package molten

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os/user"
	"strings"
	"unicode"
	"unicode/utf8"
)

// PipeName is the daemon's Windows named pipe, as Cursor derives it:
// \\.\pipe\<prefix>-<user name, sanitized, or "user">-<first hashLen hex
// digits of SHA-256 of the root in lower case>. Sanitizing and lower-casing
// follow JavaScript, which works on UTF-16 code units.
func PipeName(prefix, userName, root string, hashLen int) string {
	name := jsSanitize(userName)
	if name == "" {
		name = "user"
	}
	sum := sha256.Sum256([]byte(jsLower(root)))
	digest := hex.EncodeToString(sum[:])
	if hashLen > 0 && hashLen < len(digest) {
		digest = digest[:hashLen]
	}
	return `\\.\pipe\` + prefix + "-" + name + "-" + digest
}

// PipeUserName is this process's account name without its domain, as
// Node's os.userInfo().username reports it on Windows.
func PipeUserName() (string, error) {
	u, err := user.Current()
	if err != nil {
		return "", err
	}
	if name := stripDomain(u.Username); name != "" {
		return name, nil
	}
	return "", errors.New("molten: no user name")
}

func stripDomain(name string) string {
	if i := strings.LastIndexByte(name, '\\'); i >= 0 {
		return name[i+1:]
	}
	return name
}

// jsSanitize is s.replace(/[^A-Za-z0-9._-]/g, "_"): one "_" per UTF-16
// code unit, so a character outside the BMP becomes two.
func jsSanitize(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r < utf8.RuneSelf && (r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-'):
			b.WriteRune(r)
		case r > 0xFFFF:
			b.WriteString("__")
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

// jsLower is String.prototype.toLowerCase for the cases where it differs
// from per-rune lower-casing: U+0130 becomes "i̇", and a capital sigma
// ending a word becomes the final sigma.
func jsLower(s string) string {
	runes := []rune(s)
	var b strings.Builder
	for i, r := range runes {
		switch {
		case r == 'İ':
			b.WriteString("i\u0307")
		case r == 'Σ' && finalSigma(runes, i):
			b.WriteRune('ς')
		default:
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}

// finalSigma is Unicode's Final_Sigma condition: a cased letter before
// position i and none after it, skipping case-ignorable characters.
func finalSigma(runes []rune, i int) bool {
	before := false
	for j := i - 1; j >= 0; j-- {
		if caseIgnorable(runes[j]) {
			continue
		}
		before = cased(runes[j])
		break
	}
	if !before {
		return false
	}
	for j := i + 1; j < len(runes); j++ {
		if caseIgnorable(runes[j]) {
			continue
		}
		return !cased(runes[j])
	}
	return true
}

func cased(r rune) bool {
	return unicode.IsUpper(r) || unicode.IsLower(r) || unicode.IsTitle(r)
}

func caseIgnorable(r rune) bool {
	switch r {
	case '\'', '.', ':', '^', '`', '\u00AD', '\u2019':
		return true
	}
	return unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf, unicode.Lm, unicode.Sk)
}
