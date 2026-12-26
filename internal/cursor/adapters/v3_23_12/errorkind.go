package v3_23_12

// errorKinds are the values of Cursor 3.23.12's aiserver.v1.ErrorDetails.Error
// (the enum the bundle builds with makeEnum), by number; the names are the
// enum's local names, with 67, which Cursor 3.32 adds, so a 3.23.12 adapter
// answering a newer window still names it. A stopped conversation's error
// carries one.
var errorKinds = map[int]string{
	0: "UNSPECIFIED", 1: "BAD_API_KEY", 2: "NOT_LOGGED_IN", 3: "INVALID_AUTH_ID", 4: "NOT_HIGH_ENOUGH_PERMISSIONS",
	5: "BAD_MODEL_NAME", 6: "USER_NOT_FOUND", 7: "FREE_USER_RATE_LIMIT_EXCEEDED", 8: "PRO_USER_RATE_LIMIT_EXCEEDED",
	9: "FREE_USER_USAGE_LIMIT", 10: "PRO_USER_USAGE_LIMIT", 11: "AUTH_TOKEN_NOT_FOUND", 12: "AUTH_TOKEN_EXPIRED",
	13: "OPENAI", 14: "OPENAI_RATE_LIMIT_EXCEEDED", 18: "AGENT_REQUIRES_LOGIN", 20: "MAX_TOKENS", 21: "USER_ABORTED_REQUEST",
	22: "GENERIC_RATE_LIMIT_EXCEEDED", 23: "PRO_USER_ONLY", 25: "TIMEOUT", 28: "GPT_4_VISION_PREVIEW_RATE_LIMIT",
	29: "CUSTOM_MESSAGE", 30: "OUTDATED_CLIENT", 31: "CLAUDE_IMAGE_TOO_LARGE", 33: "FILE_NOT_FOUND", 34: "API_KEY_RATE_LIMIT",
	35: "DEBOUNCED", 36: "BAD_REQUEST", 37: "REPOSITORY_SERVICE_REPOSITORY_IS_NOT_INITIALIZED", 38: "UNAUTHORIZED",
	39: "NOT_FOUND", 40: "DEPRECATED", 41: "RESOURCE_EXHAUSTED", 42: "BAD_USER_API_KEY", 43: "CONVERSATION_TOO_LONG",
	44: "USAGE_PRICING_REQUIRED", 45: "USAGE_PRICING_REQUIRED_CHANGEABLE", 46: "GITHUB_NO_USER_CREDENTIALS",
	47: "GITHUB_USER_NO_ACCESS", 48: "GITHUB_APP_NO_ACCESS", 49: "GITHUB_MULTIPLE_OWNERS", 50: "RATE_LIMITED",
	51: "RATE_LIMITED_CHANGEABLE", 52: "CUSTOM", 53: "HOOKS_BLOCKED", 54: "SUSPICIOUS_USAGE_BLOCKED",
	55: "EXTENSION_HOST_TIMEOUT", 56: "NETWORK_ERROR", 57: "PROVIDER_ERROR", 58: "MODEL_BLOCKED", 59: "INTERNAL",
	60: "MAX_MODE_REQUIRED", 61: "MODEL_NO_LONGER_SUPPORTED", 62: "PRICING_WARNING", 63: "SLOW_POOL",
	64: "UNSUPPORTED_REGION", 65: "ACCOUNT_CLOSED", 66: "TENANT_RESTRICTION_VIOLATION",
	67: "FREE_TIER_UPGRADE_REQUIRED",
}

// quotaKinds are the kinds about the plan or the account (usage, rate and
// spend limits, a plan the model needs, the account itself): retrying the
// turn changes nothing until a person acts, so they are left as the quota
// cards are. A provider's own rate limit or capacity is not among them.
var quotaKinds = map[int]bool{7: true, 8: true, 9: true, 10: true, 23: true, 44: true, 45: true, 50: true, 51: true, 54: true, 60: true, 62: true, 65: true, 67: true}

// ErrorKind names an error kind and says whether it is a quota kind.
func ErrorKind(kind int) (string, bool) {
	return errorKinds[kind], quotaKinds[kind]
}
