package main

import (
	"encoding/json"
	"testing"
)

// tether cursor subagents turns the switch on and off and shows it; --json
// is the same {on, windows, windows_applied} for every verb; a bad verb is a
// usage error and changes nothing.
func TestCLICursorSubagents(t *testing.T) {
	_, _, cfg := startCLINode(t)
	if code, out, errOut := tether(t, "", "cursor", "subagents", "--config", cfg, "status"); code != 0 || out != "Cursor subagent variants off; 0 of 0 agent windows apply it\n" {
		t.Fatalf("status: %d %q %s", code, out, errOut)
	}
	if code, out, errOut := tether(t, "", "cursor", "subagents", "on", "--config", cfg); code != 0 || out != "Cursor subagent variants on; 0 of 0 agent windows apply it\n" {
		t.Fatalf("on: %d %q %s", code, out, errOut)
	}
	code, out, _ := tether(t, "", "cursor", "subagents", "--config", cfg, "status", "--json")
	var st map[string]any
	if code != 0 || json.Unmarshal([]byte(out), &st) != nil || st["on"] != true || st["windows"] != 0.0 || st["windows_applied"] != 0.0 || len(st) != 3 {
		t.Fatalf("status --json: %d %s", code, out)
	}
	code, out, _ = tether(t, "", "auto-resume", "--config", cfg, "status", "--json")
	if code != 0 || json.Unmarshal([]byte(out), &st) != nil || st["cursor_subagent_variants"] != true {
		t.Fatalf("policy.get does not show the switch: %d %s", code, out)
	}
	if code, out, _ := tether(t, "", "cursor", "subagents", "off", "--json", "--config", cfg); code != 0 || out != "{\"on\":false,\"windows\":0,\"windows_applied\":0}\n" {
		t.Fatalf("off --json: %d %q", code, out)
	}
	for _, args := range [][]string{
		{"cursor", "subagents", "--config", cfg},
		{"cursor", "subagents", "maybe", "--config", cfg},
		{"cursor", "subagents", "on", "extra", "--config", cfg},
	} {
		if code, _, _ := tether(t, "", args...); code != 2 {
			t.Fatalf("%v: exit %d, want usage error 2", args, code)
		}
	}
	if _, out, _ := tether(t, "", "cursor", "subagents", "status", "--config", cfg); out != "Cursor subagent variants off; 0 of 0 agent windows apply it\n" {
		t.Fatalf("a usage error changed the switch: %q", out)
	}
}
