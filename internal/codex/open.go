package codex

import (
	"errors"
	"net/url"
	"path/filepath"
	"strings"
)

// ThreadURL is the deep link that makes the desktop app open (and load) a
// conversation.
func ThreadURL(id string) (string, error) {
	if !ValidID(id) {
		return "", ErrBadID
	}
	return "codex://threads/" + id, nil
}

// OpenThread asks the desktop app to show the conversation, starting the
// app when it is not running. Tests replace it.
var OpenThread = func(id string) error {
	u, err := ThreadURL(id)
	if err != nil {
		return err
	}
	return openURL(u)
}

// NewThreadURL is the deep link that makes the desktop app show a new
// conversation draft working in dir (an absolute path).
func NewThreadURL(dir string) (string, error) {
	if !filepath.IsAbs(dir) {
		return "", errors.New("codex: the folder must be an absolute path")
	}
	// %20, not +, for spaces: a + in the folder is %2B already
	return "codex://threads/new?" + strings.ReplaceAll(url.Values{"path": {dir}}.Encode(), "+", "%20"), nil
}

// OpenNewThread asks the desktop app for a new conversation draft in dir,
// starting the app when it is not running; nothing is sent. Tests replace
// it.
var OpenNewThread = func(dir string) error {
	u, err := NewThreadURL(dir)
	if err != nil {
		return err
	}
	return openURL(u)
}
