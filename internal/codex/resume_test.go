package codex

import (
	"encoding/json"
	"path/filepath"
	"testing"
)

func TestRetryableEnd(t *testing.T) {
	for raw, want := range map[string]bool{
		`null`: false,
		`{"message":"stream disconnected before completion: idle timeout waiting for SSE","codex_error_info":"other"}`:                 true,
		`{"message":"unexpected status 403 Forbidden: INSUFFICIENT_BALANCE","codex_error_info":{"http_connection_failed":{}}}`:         false,
		`{"message":"x","codex_error_info":"serverOverloaded"}`:                                                                        true,
		`{"message":"x","codex_error_info":"internal_server_error"}`:                                                                   true,
		`{"message":"x","codex_error_info":{"responseStreamDisconnected":{"httpStatusCode":null}}}`:                                    true,
		`{"message":"x","codex_error_info":{"http_connection_failed":{}}}`:                                                             true,
		`{"message":"x","codex_error_info":"usageLimitExceeded"}`:                                                                      false,
		`{"message":"The model is temporarily unavailable","codex_error_info":"other"}`:                                                true,
		`{"message":"stream disconnected before completion: we're currently processing too many requests","codex_error_info":"other"}`: true,
		`{"message":"model is temporarily unavailable: usage limit","codex_error_info":"other"}`:                                       false,
		`{"message":"Fatal error: application network permission was revoked","codex_error_info":"other"}`:                             false,
		`{"message":"x","codex_error_info":{"contextWindowExceeded":{}}}`:                                                              false,
	} {
		if got := retryableEnd(json.RawMessage(raw)); got != want {
			t.Errorf("%s: got %v", raw, got)
		}
	}
}

func TestRolloutResumable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	lines := []string{event("task_started", `,"turn_id":"t1"`), event("task_complete", `,"turn_id":"t1"`)}
	writeLines(t, path, lines, "")
	f := &rollout{path: path}
	if err := f.update(); err != nil || f.resumable {
		t.Fatalf("completed turn: resumable=%v %v", f.resumable, err)
	}
	lines = append(lines, event("task_started", `,"turn_id":"t2"`), event("turn_aborted", `,"turn_id":"t2"`))
	writeLines(t, path, lines, "")
	if err := f.update(); err != nil || !f.resumable {
		t.Fatalf("aborted turn: resumable=%v %v", f.resumable, err)
	}
	lines = append(lines, event("task_started", `,"turn_id":"t3"`))
	writeLines(t, path, lines, "")
	if err := f.update(); err != nil || f.resumable {
		t.Fatalf("turn under way: resumable=%v %v", f.resumable, err)
	}
	lines = append(lines, event("task_complete", `,"turn_id":"t3","error":{"message":"x","codex_error_info":{"responseStreamDisconnected":{}}}`))
	writeLines(t, path, lines, "")
	if err := f.update(); err != nil || !f.resumable || f.ended != "error" {
		t.Fatalf("stream cut: resumable=%v ended=%s %v", f.resumable, f.ended, err)
	}
}
