package codex

import (
	"encoding/json"
	"regexp"
	"strings"
)

// The errors after which the desktop app offers to resume a turn (ChatGPT
// 26.12, the composer's Resume): an overloaded or failing service, a lost
// connection or stream, too many failed attempts; and, among the others,
// only a temporarily unavailable model or a stream cut for too many
// requests. A usage, quota, rate-limit, billing or credit error is not one.
var (
	retryableKinds   = map[string]bool{"serveroverloaded": true, "policycapacityunavailable": true, "internalservererror": true}
	retryableObjects = map[string]bool{"httpconnectionfailed": true, "responsestreamconnectionfailed": true, "responsestreamdisconnected": true, "responsetoomanyfailedattempts": true}
	retryableOther   = regexp.MustCompile(`(?i)\bmodel\s+is\s+temporarily\s+unavailable\b|^stream\s+disconnected\s+before\s+completion:\s*(?:idle timeout waiting for SSE|we['\x{2019}]re\s+currently\s+processing\s+too\s+many\s+requests)\b`)
	accountLimit     = regexp.MustCompile(`(?i)\b(?:usage|quota|rate[\s_-]+limit(?:s|ed|ing)?|billing|credits?)\b`)
)

// errorKind folds serde's snake_case and the app's camelCase together.
func errorKind(s string) string { return strings.ToLower(strings.ReplaceAll(s, "_", "")) }

// retryableEnd reports whether a turn's end error is one worth resuming
// after.
func retryableEnd(raw json.RawMessage) bool {
	if !turnFailed(raw) || billingFailure.Match(raw) {
		return false
	}
	var e struct {
		Info    json.RawMessage `json:"codex_error_info"`
		Message string          `json:"message"`
	}
	if json.Unmarshal(raw, &e) != nil {
		return false
	}
	var kind string
	if json.Unmarshal(e.Info, &kind) == nil {
		switch k := errorKind(kind); {
		case retryableKinds[k]:
			return true
		case k == "other":
			msg := strings.TrimSpace(e.Message)
			return !accountLimit.MatchString(msg) && retryableOther.MatchString(msg)
		}
		return false
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(e.Info, &obj) == nil {
		for k := range obj {
			if retryableObjects[errorKind(k)] {
				return true
			}
		}
	}
	return false
}
