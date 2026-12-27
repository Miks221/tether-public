package codex

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type TurnFailure struct {
	At         time.Time
	Kind       string
	RetryAfter time.Duration
}

var (
	billingFailure = regexp.MustCompile(`(?i)\b(?:insufficient[ _-]?(?:balance|funds|credits?|quota)|billing[ _-]?(?:error|hard[ _-]?limit[ _-]?reached)|payment[ _-]?required|(?:credit[ _-]?)?balance (?:is )?(?:too low|insufficient|exhausted|depleted)|(?:out of|no remaining) credits?|credits? (?:are )?(?:exhausted|depleted)|quota exceeded\. check your plan and billing details)\b|欠费|余额(?:不足|已?耗尽|已?用完)|账户余额为零|需要充值`)
	limitedFailure = regexp.MustCompile(`(?i)\b429\b|rate[ _-]?limit|too many requests|concurren(?:cy|t)|usage[ _-]?limit|限流|并发超限`)
	retryHint      = regexp.MustCompile(`(?i)\b(?:retry[ _-]?after|try again in)([ _-]?ms)?["'\s:=]+(?:(\d+(?:\.\d+)?)\s*(ms|milliseconds?|minutes?|min|m|seconds?|s|hours?|hrs?|h|days?|d)?|([a-z]{3}, \d{2} [a-z]{3} \d{4} \d{2}:\d{2}:\d{2} GMT))`)
)

func failureOf(raw json.RawMessage, at time.Time) *TurnFailure {
	if !turnFailed(raw) {
		return nil
	}
	var flags struct {
		WillRetry   bool `json:"willRetry"`
		NativeRetry bool `json:"will_retry"`
	}
	_ = json.Unmarshal(raw, &flags)
	if flags.WillRetry || flags.NativeRetry {
		return nil
	}
	detail := strings.ReplaceAll(string(raw), `\"`, `"`)
	failure := &TurnFailure{At: at, Kind: "upstream"}
	switch {
	case billingFailure.MatchString(detail):
		failure.Kind = "billing"
	case limitedFailure.MatchString(detail):
		failure.Kind = "limited"
	}
	for _, hint := range retryHint.FindAllStringSubmatch(detail, -1) {
		if hint[4] != "" {
			if date, err := http.ParseTime(hint[4]); err == nil {
				failure.RetryAfter = max(failure.RetryAfter, date.Sub(at))
			}
			continue
		}
		amount, err := strconv.ParseFloat(hint[2], 64)
		if err != nil {
			continue
		}
		unit := time.Second
		suffix := strings.ToLower(hint[3])
		if hint[1] != "" || suffix == "ms" || strings.HasPrefix(suffix, "milli") {
			unit = time.Millisecond
		} else if strings.HasPrefix(suffix, "m") {
			unit = time.Minute
		} else if strings.HasPrefix(suffix, "h") {
			unit = time.Hour
		} else if strings.HasPrefix(suffix, "d") {
			unit = 24 * time.Hour
		}
		failure.RetryAfter = max(failure.RetryAfter, time.Duration(min(amount*float64(unit), float64(1<<62))))
	}
	return failure
}
