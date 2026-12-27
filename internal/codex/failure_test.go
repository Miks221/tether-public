package codex

import (
	"testing"
	"time"
)

func TestTurnFailure(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		raw, kind string
		after     time.Duration
	}{
		{`{"message":"stream disconnected before completion: idle timeout waiting for SSE","codex_error_info":"other"}`, "upstream", 0},
		{`{"message":"stream disconnected before completion: EOF"}`, "upstream", 0},
		{`{"message":"unexpected status 503: network unavailable"}`, "upstream", 0},
		{`{"code":"unknown"}`, "upstream", 0},
		{`{"message":"HTTP 403 temporary"}`, "upstream", 0},
		{`{"message":"HTTP 429: too many requests"}`, "limited", 0},
		{`{"message":"gateway_concurrency_limit","retry_after_ms":12345}`, "limited", 12345 * time.Millisecond},
		{`{"message":"HTTP 429 Retry-After: 65"}`, "limited", 65 * time.Second},
		{`{"message":"HTTP 429","headers":{"Retry-After":"Thu, 01 Jan 2026 00:01:30 GMT"}}`, "limited", 90 * time.Second},
		{`{"message":"rate_limit_error; try again in 1.5 minutes"}`, "limited", 90 * time.Second},
		{`{"message":"usage limit, retry after 60s","codex_error_info":"usage_limit_exceeded"}`, "limited", time.Minute},
		{`{"message":"429 insufficient_quota"}`, "billing", 0},
		{`{"message":"unexpected status 403 Forbidden: INSUFFICIENT_BALANCE"}`, "billing", 0},
		{`{"message":"Quota exceeded. Check your plan and billing details."}`, "billing", 0},
		{`{"message":"stream disconnected before completion: billing_error"}`, "billing", 0},
		{`{"message":"余额不足"}`, "billing", 0},
	} {
		got := failureOf([]byte(test.raw), at)
		if got == nil || got.Kind != test.kind || got.RetryAfter != test.after || got.At != at {
			t.Errorf("%s => %+v", test.raw, got)
		}
	}
}

func TestRetrySandboxBoundToTurn(t *testing.T) {
	var log rollout
	log.parse([]byte(event("task_started", `,"turn_id":"first"`)))
	log.parse([]byte(`{"type":"turn_context","payload":{"turn_id":"first","sandbox_policy":{"type":"workspace-write"}}}`))
	if log.readOnly {
		t.Fatal("workspace sandbox not recognized")
	}
	log.parse([]byte(event("task_started", `,"turn_id":"next"`)))
	if !log.readOnly {
		t.Fatal("inherited sandbox")
	}
	for _, record := range []string{
		`{"type":"turn_context","payload":{"turn_id":"first","sandbox_policy":{"type":"danger-full-access"}}}`,
		`{"type":"turn_context","payload":{"turn_id":"next","sandbox_policy":{"type":"unknown"}}}`,
		`{"type":"turn_context","payload":{"turn_id":"next"}}`,
	} {
		log.parse([]byte(record))
		if !log.readOnly {
			t.Fatal("granted write access")
		}
	}
}

func TestOnlyFinalFailure(t *testing.T) {
	for _, test := range []struct {
		end, extra, tail string
		eligible         bool
	}{
		{"task_complete", "", "", true},
		{"task_complete", `,"willRetry":true`, "", false},
		{"task_complete", `,"will_retry":true`, "", false},
		{"turn_aborted", "", "", false},
		{"task_complete", "", event("task_started", `,"turn_id":"next"`), false},
		{"task_complete", "", event("user_message", ""), false},
		{"task_complete", "", `{"type":"response_item","payload":{"type":"message","role":"user"}}`, false},
		{"task_complete", "", event("turn_aborted", `,"turn_id":"failed"`), false},
	} {
		var log rollout
		log.parse([]byte(event("task_started", `,"turn_id":"failed"`)))
		log.parse([]byte(event("error", `,"willRetry":true,"message":"retrying"`)))
		if log.failure != nil || !log.generating {
			t.Fatal("native retry ended the turn")
		}
		log.parse([]byte(event(test.end, `,"turn_id":"failed","error":{"message":"503"}`+test.extra)))
		if test.tail != "" {
			log.parse([]byte(test.tail))
		}
		if (log.failure != nil) != test.eligible {
			t.Errorf("unexpected eligibility: %+v", test)
		}
	}
}
