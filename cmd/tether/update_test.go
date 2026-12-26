package main

import (
	"bytes"
	"strings"
	"testing"
)

// A source build has no publisher key: the node says so and never looks
// for a release, and the verb prints that view.
func TestCLIUpdate(t *testing.T) {
	_, _, cfg := startCLINode(t)
	code, out, errOut := tether(t, "", "update", "--config", cfg)
	if code != 0 || !strings.Contains(out, "running") || !strings.Contains(out, "unsigned-build") || !strings.Contains(out, "auto       off") {
		t.Fatalf("status: %d\n%s%s", code, out, errOut)
	}
	code, out, errOut = tether(t, "", "update", "check", "--config", cfg, "--json")
	if code != 0 || !strings.Contains(out, `"state": "unsigned-build"`) {
		t.Fatalf("check --json: %d\n%s%s", code, out, errOut)
	}
	for _, args := range [][]string{
		{"update", "sideways", "--config", cfg},
		{"update", "status", "extra", "--config", cfg},
		{"update", "auto", "--config", cfg},
		{"update", "auto", "maybe", "--config", cfg},
		{"update", "check", "--config", cfg, "--wait", "1m"},
		{"update", "apply", "--config", cfg, "--wait", "-1m"},
	} {
		if code, out, _ := tether(t, "", args...); code != 2 || out != "" {
			t.Errorf("%v: exit %d, out %q", args[1:], code, out)
		}
	}
}

func TestPrintUpdateStaged(t *testing.T) {
	var buf bytes.Buffer
	printUpdate(&buf, []byte(`{"state":"staged","current":"1.0","serial":1,"latest":"1.1","latest_serial":2}`))
	out := buf.String()
	if !strings.Contains(out, "staged (in place; restarts when tether has no in-flight delivery)") {
		t.Fatalf("print: %s", out)
	}
}
