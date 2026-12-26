package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/node"
	"github.com/Miks221/tether-public/internal/notice"
)

func TestNotifyPrintsID(t *testing.T) {
	_, _, cfg := startCLINode(t)
	code, out, errOut := tether(t, "", "notify", "--config", cfg, "--source", "talos", "--title", "演示")
	if code != 0 || errOut != "" || !strings.HasPrefix(strings.TrimSpace(out), "nt_") || strings.Count(out, "\n") != 1 {
		t.Fatalf("%d %q %q", code, out, errOut)
	}
}

func TestNotifyJSONAndIdempotent(t *testing.T) {
	_, _, cfg := startCLINode(t)
	args := []string{"notify", "--config", cfg, "--source", "talos", "--title", "t", "--id", "nt_fixed", "--json"}
	code, out, errOut := tether(t, "", args...)
	line := strings.TrimSuffix(out, "\n")
	var got struct {
		ID      string `json:"id"`
		Created bool   `json:"created"`
	}
	if code != 0 || errOut != "" || strings.Contains(line, "\n") || json.Unmarshal([]byte(line), &got) != nil || got.ID != "nt_fixed" || !got.Created {
		t.Fatalf("first: %d %q %q", code, out, errOut)
	}
	code, out, errOut = tether(t, "", args...)
	line = strings.TrimSuffix(out, "\n")
	got = struct {
		ID      string `json:"id"`
		Created bool   `json:"created"`
	}{}
	if code != 0 || errOut != "" || json.Unmarshal([]byte(line), &got) != nil || got.ID != "nt_fixed" || got.Created {
		t.Fatalf("second: %d %q %q", code, out, errOut)
	}
}

func TestNotifyMissingTitle(t *testing.T) {
	cfg, _ := writeTestConfig(t, "127.0.0.1:1")
	code, out, errOut := tether(t, "", "notify", "--config", cfg, "--source", "talos")
	if code == 0 || out != "" || !strings.Contains(errOut, "--title") || strings.Contains(errOut, "not running") {
		t.Fatalf("title: %d %q %q", code, out, errOut)
	}
	code, out, errOut = tether(t, "", "notify", "--config", cfg, "--title", "t")
	if code == 0 || out != "" || !strings.Contains(errOut, "--source") || strings.Contains(errOut, "not running") {
		t.Fatalf("source: %d %q %q", code, out, errOut)
	}
}

func TestNotifyNodeDown(t *testing.T) {
	cfg, _ := writeTestConfig(t, "127.0.0.1:1")
	code, out, errOut := tether(t, "", "notify", "--config", cfg, "--source", "talos", "--title", "t")
	if code == 0 || out != "" || !strings.Contains(errOut, "not running") || strings.Count(strings.TrimSuffix(errOut, "\n"), "\n") != 0 {
		t.Fatalf("%d %q %q", code, out, errOut)
	}
}

func TestNotifyBody(t *testing.T) {
	n, _, cfg := startCLINode(t)
	code, out, errOut := tether(t, "分段正文\n", "notify", "--config", cfg, "--source", "talos", "--title", "t", "--body", "-")
	id := strings.TrimSpace(out)
	if code != 0 || errOut != "" || !strings.HasPrefix(id, "nt_") || strings.Count(out, "\n") != 1 {
		t.Fatalf("%d %q %q", code, out, errOut)
	}
	res, err := n.Do(context.Background(), node.Caller{}, "notice.read", json.RawMessage(`{"id":"`+id+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	if res.(notice.Notice).Body != "分段正文\n" {
		t.Fatalf("body: %+v", res)
	}
	down, _ := writeTestConfig(t, "127.0.0.1:1")
	big := strings.Repeat("a", (40<<10)+1)
	code, out, errOut = tether(t, big, "notify", "--config", down, "--source", "talos", "--title", "t", "--body", "-")
	if code == 0 || out != "" || strings.Contains(errOut, "not running") || !strings.Contains(errOut, "40 KiB") || strings.Count(strings.TrimSuffix(errOut, "\n"), "\n") != 0 {
		t.Fatalf("overflow: %d %q %q", code, out, errOut)
	}
}

func TestNotifyTTL(t *testing.T) {
	n, _, cfg := startCLINode(t)
	code, out, errOut := tether(t, "", "notify", "--config", cfg, "--source", "talos", "--title", "t", "--id", "nt_3d", "--ttl", "3d")
	if code != 0 || strings.TrimSpace(out) != "nt_3d" || errOut != "" {
		t.Fatalf("3d: %d %q %q", code, out, errOut)
	}
	res, err := n.Do(context.Background(), node.Caller{}, "notice.read", json.RawMessage(`{"id":"nt_3d"}`))
	if err != nil {
		t.Fatal(err)
	}
	got := res.(notice.Notice)
	if got.Expires-got.Created != int64((3*24*time.Hour)/time.Millisecond) {
		t.Fatalf("ttl: %d", got.Expires-got.Created)
	}
	down, _ := writeTestConfig(t, "127.0.0.1:1")
	for _, ttl := range []string{"10s", "8d", "0s"} {
		code, out, errOut = tether(t, "", "notify", "--config", down, "--source", "talos", "--title", "t", "--ttl", ttl)
		if code == 0 || out != "" || strings.Contains(errOut, "not running") || strings.Count(strings.TrimSuffix(errOut, "\n"), "\n") != 0 {
			t.Fatalf("%s: %d %q %q", ttl, code, out, errOut)
		}
	}
}

func TestNotifyRefusesRemote(t *testing.T) {
	code, out, errOut := tether(t, "", "notify", "--node", "https://127.0.0.1:1", "--source", "talos", "--title", "t")
	if code == 0 || out != "" || !strings.Contains(errOut, "not accepted") {
		t.Fatalf("%d %q %q", code, out, errOut)
	}
}

func TestNotifyHelp(t *testing.T) {
	code, out, errOut := tether(t, "", "notify", "--help")
	if code != 0 || errOut != "" {
		t.Fatalf("help exit %d stderr %q", code, errOut)
	}
	for _, want := range []string{"--source", "--title", "--body -", "40 KiB", "72h", "7 days", "created", "stdout", "non-zero"} {
		if !strings.Contains(out, want) {
			t.Fatalf("help missing %q\n%s", want, out)
		}
	}
}

func TestNotifyBadFlagIsOneLine(t *testing.T) {
	code, out, errOut := tether(t, "", "notify", "--nope")
	if code == 0 || out != "" || strings.Count(strings.TrimSuffix(errOut, "\n"), "\n") != 0 {
		t.Fatalf("%d %q %q", code, out, errOut)
	}
	code, _, errOut = tether(t, "", "notify", "--source", "talos", "--title", "t", "--ttl", "9999999999999d")
	if code == 0 || !strings.Contains(errOut, "7 days") {
		t.Fatalf("huge ttl: %d %q", code, errOut)
	}
}

func TestNotifyBadSource(t *testing.T) {
	_, _, cfg := startCLINode(t)
	code, out, errOut := tether(t, "", "notify", "--config", cfg, "--source", "Nope", "--title", "t")
	if code == 0 || out != "" || !strings.Contains(errOut, "tether notify:") || strings.Count(strings.TrimSuffix(errOut, "\n"), "\n") != 0 {
		t.Fatalf("%d %q %q", code, out, errOut)
	}
}
