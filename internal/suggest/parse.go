package suggest

import (
	"encoding/json"
	"errors"
	"strings"
)

var (
	// ErrKey: the key file is missing, not a regular file, too open on Unix, or empty.
	ErrKey = errors.New("suggest: key")
	// ErrUnparsed: the model reply was not a replies array.
	ErrUnparsed = errors.New("suggest: unparsed")
	// ErrUnavailable: the call did not complete. The text has no response body.
	ErrUnavailable = errors.New("suggest: unavailable")
)

func parseReplyItems(raw string) ([]any, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, ErrUnparsed
	}
	if raw[0] == '[' {
		var items []any
		if json.Unmarshal([]byte(raw), &items) != nil {
			return nil, ErrUnparsed
		}
		return items, nil
	}
	if raw[0] != '{' {
		return nil, ErrUnparsed
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &obj) != nil {
		return nil, ErrUnparsed
	}
	body, ok := obj["replies"]
	if !ok {
		return nil, ErrUnparsed
	}
	var items []any
	if json.Unmarshal(body, &items) != nil {
		return nil, ErrUnparsed
	}
	return items, nil
}
