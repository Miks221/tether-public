package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// tether auto-resume turns the switch on and off and shows it, with
// --config before or after the verb; a bad verb or wait is a usage error
// or the node's refusal, and nothing changes.
func TestCLIAutoResume(t *testing.T) {
	_, _, cfg := startCLINode(t)
	if code, out, errOut := tether(t, "", "auto-resume", "--config", cfg, "status"); code != 0 || out != "auto-resume off; unanswered questions are never skipped; 0 automatic recoveries in the last 24 hours\n" {
		t.Fatalf("status: %d %q %s", code, out, errOut)
	}
	if code, out, errOut := tether(t, "", "auto-resume", "on", "--config", cfg, "--question-wait", "30m"); code != 0 || !strings.HasPrefix(out, "auto-resume on; unanswered questions are skipped after 30m;") {
		t.Fatalf("on: %d %q %s", code, out, errOut)
	}
	code, out, _ := tether(t, "", "auto-resume", "--config", cfg, "status", "--json")
	var st map[string]any
	if code != 0 || json.Unmarshal([]byte(out), &st) != nil || st["auto_resume"] != true || st["question_wait"] != "30m" {
		t.Fatalf("status --json: %d %s", code, out)
	}
	if code, out, _ := tether(t, "", "auto-resume", "off", "--question-wait", "0", "--config", cfg); code != 0 || out != "auto-resume off; unanswered questions are never skipped; 0 automatic recoveries in the last 24 hours\n" {
		t.Fatalf("off: %d %q", code, out)
	}
	for _, args := range [][]string{
		{"auto-resume", "--config", cfg},
		{"auto-resume", "maybe", "--config", cfg},
		{"auto-resume", "on", "extra", "--config", cfg},
		{"auto-resume", "status", "--question-wait", "5m", "--config", cfg},
	} {
		if code, _, _ := tether(t, "", args...); code != 2 {
			t.Fatalf("%v: exit %d, want usage error 2", args, code)
		}
	}
	if code, _, errOut := tether(t, "", "auto-resume", "on", "--question-wait", "5s", "--config", cfg); code != 1 || !strings.Contains(errOut, "question_wait") {
		t.Fatalf("a wait under a minute: %d %s", code, errOut)
	}
	if _, out, _ := tether(t, "", "auto-resume", "status", "--config", cfg); !strings.HasPrefix(out, "auto-resume off; unanswered questions are never skipped") {
		t.Fatalf("a refused change changed the switch: %q", out)
	}
}
