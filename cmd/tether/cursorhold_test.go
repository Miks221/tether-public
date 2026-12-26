package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/cursorhold"
)

// TestCursorHoldWithTheNodeDown: the CLI writes the hold file itself, the
// node honours it when it starts; release removes it.
func TestCursorHoldWithTheNodeDown(t *testing.T) {
	cfg, state := writeTestConfig(t, "127.0.0.1:1")
	path := filepath.Join(state, "cursor-hold.json")
	var out, errOut bytes.Buffer
	if code := cmdCursor([]string{"hold", "--config", cfg, "--for", "45m", "--reason", "db-maintenance", "--json"}, &out, &errOut); code != 0 {
		t.Fatalf("hold: %d %s", code, errOut.String())
	}
	var st map[string]any
	if err := json.Unmarshal(out.Bytes(), &st); err != nil || st["held"] != true || st["node_running"] != false || st["reason"] != "db-maintenance" {
		t.Fatalf("answer: %s %v", out.String(), err)
	}
	if h, ok, err := cursorhold.Read(path); err != nil || !ok || h.Until.Sub(h.Since).Minutes() != 45 {
		t.Fatalf("hold file: %+v %v %v", h, ok, err)
	}
	out.Reset()
	if code := cmdCursor([]string{"release", "--config", cfg}, &out, &errOut); code != 0 || !strings.HasPrefix(out.String(), "released") {
		t.Fatalf("release: %d %q %s", code, out.String(), errOut.String())
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("hold file after release: %v", err)
	}
	out.Reset()
	if code := cmdCursor([]string{"release", "--config", cfg}, &out, &errOut); code != 0 || !strings.HasPrefix(out.String(), "no hold") {
		t.Fatalf("second release: %d %q", code, out.String())
	}
}

func TestCursorHoldUsage(t *testing.T) {
	cfg, _ := writeTestConfig(t, "127.0.0.1:1")
	for _, args := range [][]string{
		{"hold", "--config", cfg, "--for", "30s"},
		{"hold", "--config", cfg, "--for", "7h"},
		{"hold", "--config", cfg, "--reason", "DB"},
		{"hold", "--config", cfg, "now"},
		{"hold", "--config", cfg, "--node", "https://other.example:8443"},
		{"release", "--config", cfg, "--relay", "https://relay.example"},
		{"release", "--config", cfg, "--for", "1h"},
	} {
		var out, errOut bytes.Buffer
		if code := cmdCursor(args, &out, &errOut); code != 2 {
			t.Fatalf("%v: exit %d %s", args, code, errOut.String())
		}
	}
}
