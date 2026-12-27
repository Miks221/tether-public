package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/node"
)

func TestCLILoads(t *testing.T) {
	n, _, cfg := startCLINode(t)
	if code, out, errOut := tether(t, "", "loads", "--config", cfg); code != 0 || !strings.Contains(out, "no page loads reported yet") {
		t.Fatalf("empty: %d %s%s", code, out, errOut)
	}
	phone, _ := addDevice(t, cfg, "test phone", capability.DefaultSet())
	open := `{"kind":"open","shell":{"process":-1800,"view":-900,"load":-700,"loads":2,"terminated":1,"reason":"terminated"},` +
		`"nav":{"type":"navigate","sw":false,"ttfb":168,"dom":498},"prev":"killed","prev_vis":"v","prev_gap":5000,"prev_age":60000,"t":{"shown":517,"online":1611,"list":2096}}`
	if _, err := n.Do(context.Background(), node.Caller{Remote: true, Device: phone.ID(), Entry: "relay"}, "client.metrics", json.RawMessage(open)); err != nil {
		t.Fatal(err)
	}
	resume := `{"kind":"resume","hidden":754000,"t":{"online":420,"list":560},"diagnostics":[{"event":"js","at":1700000000000,"page":"list","build":"123456789a","source":"app","line":321}]}`
	if _, err := n.Do(context.Background(), node.Caller{Remote: true, Device: phone.ID(), Entry: "relay"}, "client.metrics", json.RawMessage(resume)); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := tether(t, "", "loads", "--config", cfg)
	if code != 0 {
		t.Fatalf("exit %d\n%s%s", code, out, errOut)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[0], "WHEN") {
		t.Fatalf("output:\n%s", out)
	}
	for _, want := range []string{"test phone", "resume", "relay", "hidden 12m34s", "0.4s", "0.6s", "js list app:321"} {
		if !strings.Contains(lines[1], want) {
			t.Fatalf("newest first, lacks %q: %s", want, lines[1])
		}
	}
	for _, want := range []string{"test phone", "open", "1.8s", "0.2s", "0.5s", "1.6s", "2.1s", "launch 0.9s", "webkit 0.7s", "terminated", "load #2", "terminated x1", "no sw", "dom 0.5s", "killed", "was visible", "gap 5.0s", "lived 60.0s"} {
		if !strings.Contains(lines[2], want) {
			t.Fatalf("open row lacks %q: %s", want, lines[2])
		}
	}
	code, out, _ = tether(t, "", "loads", "--config", cfg, "--limit", "1", "--json")
	var list []struct {
		Kind string `json:"kind"`
		Name string `json:"name"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &list) != nil || len(list) != 1 || list[0].Kind != "resume" || list[0].Name != "test phone" {
		t.Fatalf("--json --limit 1: %d %s", code, out)
	}
	for _, args := range [][]string{
		{"loads", "--config", cfg, "extra"},
		{"loads", "--config", cfg, "--limit", "0"},
		{"loads", "--config", cfg, "--node", "https://127.0.0.1:1"},
	} {
		if code, _, _ := tether(t, "", args...); code != 2 {
			t.Fatalf("%v: want exit 2, got %d", args, code)
		}
	}
}
