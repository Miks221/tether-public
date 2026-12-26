package shortcode

import "strings"

// Code is a shortcode at the start of a message. Effort is the effort
// name (high, xhigh, and the rest of the table), empty when the code
// names none. Fast is true when the code ends in f.
type Code struct {
	Token   string `json:"token"`
	Family  string `json:"family"`
	Version string `json:"version"`
	Effort  string `json:"effort"`
	Fast    bool   `json:"fast"`
}

// Parse reports the shortcode at the start of text. The candidate is the
// first word of the first line, or the second word when the first is
// approve in any case. ok is false when that word is not a code, and when
// no family table is loaded.
func Parse(text string) (Code, bool) {
	t := snapshot()
	if t == nil {
		return Code{}, false
	}
	code, _, _, ok := t.parseAt(text)
	return code, ok
}

func (t *table) parseAt(text string) (Code, int, int, bool) {
	start, end, token, ok := locate(text)
	if !ok {
		return Code{}, 0, 0, false
	}
	code, ok := t.parseToken(token)
	if !ok {
		return Code{}, 0, 0, false
	}
	return code, start, end, true
}

// parseToken accepts one lowercase token. The family is the longest
// registered code that leaves a remainder of version digits, then an
// optional effort code, then an optional f. A longer code that does not
// leave that remainder is skipped. m matches only as medium, after the
// longer codes min and max.
func (t *table) parseToken(token string) (Code, bool) {
	if !lowerAlnum(token) || !hasDigit(token) {
		return Code{}, false
	}
	for _, f := range t.families {
		if !strings.HasPrefix(token, f.Code) {
			continue
		}
		rest := token[len(f.Code):]
		i := 0
		for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
			i++
		}
		if i == 0 {
			continue
		}
		effort, fast, ok := splitTail(t.efforts, rest[i:])
		if !ok {
			continue
		}
		return Code{Token: token, Family: f.Code, Version: rest[:i], Effort: effort, Fast: fast}, true
	}
	return Code{}, false
}

func splitTail(efforts []effort, tail string) (string, bool, bool) {
	if tail == "" {
		return "", false, true
	}
	if tail == "f" {
		return "", true, true
	}
	for _, e := range efforts {
		if tail == e.Code {
			return e.Name, false, true
		}
		if len(tail) == len(e.Code)+1 && strings.HasPrefix(tail, e.Code) && tail[len(tail)-1] == 'f' {
			return e.Name, true, true
		}
	}
	return "", false, false
}

// locate returns the candidate word. Leading whitespace on the first line
// is skipped for the search and kept in the text. approve, in any case, as
// the whole first word selects the next word on that same line.
func locate(text string) (start, end int, token string, ok bool) {
	i := skipLineSpace(text, 0)
	if i >= len(text) || text[i] == '\n' {
		return 0, 0, "", false
	}
	word, j := wordAt(text, i)
	if isApprove(word) {
		k := skipLineSpace(text, j)
		if k == j || k >= len(text) || text[k] == '\n' {
			return 0, 0, "", false
		}
		word, j = wordAt(text, k)
		i = k
	}
	if word == "" {
		return 0, 0, "", false
	}
	return i, j, word, true
}

// strip removes the code token and the single whitespace run that follows
// it. Whitespace before the token stays, including the space after approve.
func strip(text string, start, end int) string {
	k := end
	for k < len(text) && isSpace(text[k]) {
		k++
	}
	return text[:start] + text[k:]
}

func skipLineSpace(text string, i int) int {
	for i < len(text) && isSpace(text[i]) && text[i] != '\n' {
		i++
	}
	return i
}

func wordAt(text string, i int) (string, int) {
	j := i
	for j < len(text) && !isSpace(text[j]) {
		j++
	}
	return text[i:j], j
}

func isApprove(word string) bool {
	return len(word) == len("approve") && strings.EqualFold(word, "approve")
}

func isSpace(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\v', '\f', '\r':
		return true
	default:
		return false
	}
}

func lowerAlnum(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

func hasDigit(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			return true
		}
	}
	return false
}
