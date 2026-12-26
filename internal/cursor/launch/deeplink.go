package launch

import (
	"errors"
	"fmt"
	"strings"
)

// Public Cursor deeplinks (cursor.com/docs/reference/deeplinks). A prompt
// deeplink opens a confirmation dialog in Cursor and, once confirmed, a new
// chat with the prompt pre-filled; Cursor never runs it on its own.
const (
	promptBase  = "cursor://anysphere.cursor-deeplink/prompt"
	MaxDeeplink = 10000 // documented maximum URL length
)

var ErrPromptTooLong = errors.New("cursor: prompt too long for a deeplink (10,000 characters once URL-encoded)")

// PromptDeeplink builds cursor://anysphere.cursor-deeplink/prompt?text=…
// with an optional workspace name (the folder or .code-workspace base name
// Cursor uses to pick the window).
func PromptDeeplink(text, workspaceName string) (string, error) {
	if strings.TrimSpace(text) == "" {
		return "", errors.New("cursor: prompt is empty")
	}
	u := promptBase + "?text=" + encodeURIComponent(text)
	if w := strings.TrimSpace(workspaceName); w != "" {
		u += "&workspace=" + encodeURIComponent(w)
	}
	if len(u) > MaxDeeplink {
		return "", fmt.Errorf("%w: %d", ErrPromptTooLong, len(u))
	}
	return u, nil
}

// encodeURIComponent matches JavaScript's: everything except
// A-Z a-z 0-9 - _ . ! ~ * ' ( ) is percent-encoded as UTF-8.
func encodeURIComponent(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("-_.!~*'()", c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}
