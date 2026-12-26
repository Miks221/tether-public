package plugin

import (
	"strings"
	"unicode/utf8"
)

const (
	logMsgMax = 120
	fieldMax  = 64
)

// sanitizeLog applies the host log rule: the message is cut at 120 bytes on a
// UTF-8 boundary, control characters become spaces, and a field is kept only
// when it is a bool, a number, or a string of at most 64 bytes. A key that
// contains token, secret, cookie, password or key (any case) is dropped, so
// a plugin cannot land a credential in the node log by naming the field.
func sanitizeLog(msg string, fields map[string]any) (string, map[string]any) {
	msg = cleanText(msg, logMsgMax)
	if len(fields) == 0 {
		return msg, nil
	}
	out := make(map[string]any, len(fields))
	for k, v := range fields {
		if !fieldKeyOK(k) || sensitiveKey(k) {
			continue
		}
		switch t := v.(type) {
		case bool:
			out[k] = t
		case float64:
			out[k] = t
		case int:
			out[k] = t
		case int64:
			out[k] = t
		case string:
			if len(t) > fieldMax || strings.IndexFunc(t, controlRune) >= 0 {
				continue
			}
			out[k] = t
		}
	}
	if len(out) == 0 {
		return msg, nil
	}
	return msg, out
}

func sensitiveKey(k string) bool {
	l := strings.ToLower(k)
	for _, part := range []string{"token", "secret", "cookie", "password", "key"} {
		if strings.Contains(l, part) {
			return true
		}
	}
	return false
}

func fieldKeyOK(k string) bool {
	if k == "" || len(k) > 32 {
		return false
	}
	for i, r := range k {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z':
		case i > 0 && (r >= '0' && r <= '9' || r == '_'):
		default:
			return false
		}
	}
	return true
}

func controlRune(r rune) bool { return r < 0x20 || r == 0x7f }

// cleanText makes s safe to put in a log line or an error: controls become
// spaces, then it is cut at max bytes without splitting a rune.
func cleanText(s string, max int) string {
	s = strings.Map(func(r rune) rune {
		if controlRune(r) {
			return ' '
		}
		return r
	}, s)
	if len(s) <= max {
		return s
	}
	s = s[:max]
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

// scrub removes secrets from a string a plugin or a library handed back.
// Short strings are left alone so a one-letter email cannot punch holes in
// an unrelated error.
func scrub(s string, secrets ...string) string {
	for _, sec := range secrets {
		if len(sec) < 8 {
			continue
		}
		s = strings.ReplaceAll(s, sec, "[redacted]")
	}
	return s
}
