package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLIConfirm(t *testing.T) {
	_, _, cfg := startCLINode(t)
	req := `{"id":"dingduty:a1:1","source":"dingduty","title":"张三","summary":"问进度","body":"今天能出吗","draft":"明天给你","editable":true,` +
		`"choices":[{"id":"redraft","label":"重拟","input":"text"}],"expires_in":600}`
	if code, out, errOut := tether(t, req, "confirm", "submit", "--config", cfg, "--json", "-"); code != 0 {
		t.Fatalf("flags before -: %d %s%s", code, out, errOut)
	}
	code, out, errOut := tether(t, req, "confirm", "submit", "-", "--config", cfg, "--json") // flags after - too; same id returns the first
	var r struct {
		ID    string `json:"id"`
		State string `json:"state"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &r) != nil || r.ID != "dingduty:a1:1" || r.State != "pending" {
		t.Fatalf("submit: %d %s%s", code, out, errOut)
	}
	code, out, _ = tether(t, "", "confirm", "list", "--config", cfg)
	if code != 0 || !strings.Contains(out, "dingduty:a1:1") || !strings.Contains(out, "张三 — 问进度") {
		t.Fatalf("list: %d %s", code, out)
	}
	code, out, _ = tether(t, "", "confirm", "show", "dingduty:a1:1", "--config", cfg)
	if code != 0 || !strings.Contains(out, "approve sends: 明天给你") || !strings.Contains(out, "choose redraft: 重拟 (needs --text)") {
		t.Fatalf("show: %d %s", code, out)
	}
	code, out, errOut = tether(t, "", "confirm", "answer", "dingduty:a1:1", "choose", "--choice", "redraft", "--config", cfg)
	if code != 1 || !strings.Contains(errOut, "needs text") {
		t.Fatalf("choice without text: %d %s%s", code, out, errOut)
	}
	code, out, _ = tether(t, "", "confirm", "answer", "dingduty:a1:1", "approve", "--text", "后天给你", "--config", cfg)
	if code != 0 || !strings.Contains(out, "dingduty:a1:1: edited") {
		t.Fatalf("answer: %d %s", code, out)
	}
	code, out, _ = tether(t, "", "confirm", "get", "dingduty:a1:1", "--wait", "1s", "--config", cfg, "--json")
	var got struct {
		State  string `json:"state"`
		Answer struct {
			Text   string `json:"text"`
			Device string `json:"device"`
		} `json:"answer"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &got) != nil || got.State != "edited" || got.Answer.Text != "后天给你" || got.Answer.Device != "local" {
		t.Fatalf("get: %d %s", code, out)
	}
	code, out, _ = tether(t, "", "confirm", "answer", "dingduty:a1:1", "reject", "--config", cfg)
	if code != 0 || !strings.Contains(out, "was already edited") {
		t.Fatalf("second answer: %d %s", code, out)
	}
	code, out, _ = tether(t, "", "confirm", "withdraw", "dingduty:a1:1", "--config", cfg, "--json")
	if code != 0 || !strings.Contains(out, `"state": "edited"`) {
		t.Fatalf("withdraw settled: %d %s", code, out)
	}
	for _, args := range [][]string{
		{"confirm", "get", "dingduty:a1:1", "--config", cfg, "--node", "https://127.0.0.1:1"},
		{"confirm", "submit", "-", "--config", cfg, "--relay", "https://relay.example"},
		{"confirm", "get", "--config", cfg},
		{"confirm", "get", "x", "--wait", "2m", "--config", cfg},
		{"confirm", "answer", "x", "maybe", "--config", cfg},
		{"confirm", "nope"},
		{"push"},
	} {
		if code, _, _ := tether(t, "", args...); code != 2 {
			t.Fatalf("%v: want exit 2, got %d", args, code)
		}
	}
}

func TestCLIPushInit(t *testing.T) {
	_, _, cfg := startCLINode(t)
	code, out, errOut := tether(t, "", "push", "init", "--config", cfg, "--json")
	var a struct {
		PublicKey string `json:"public_key"`
		Created   bool   `json:"created"`
		Path      string `json:"path"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &a) != nil || !a.Created || a.PublicKey == "" || filepath.Base(a.Path) != "vapid.json" {
		t.Fatalf("init: %d %s%s", code, out, errOut)
	}
	code, out, _ = tether(t, "", "push", "init", "--config", cfg)
	if code != 0 || !strings.Contains(out, "kept ") || !strings.Contains(out, a.PublicKey) {
		t.Fatalf("second init keeps: %d %s", code, out)
	}
	if strings.Contains(out, "private") {
		t.Fatalf("init prints only the public key: %s", out)
	}
}
