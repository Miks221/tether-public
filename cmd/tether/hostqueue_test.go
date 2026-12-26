package main

import (
	"bytes"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/config"
)

// codexBusyHome is a made-up Codex home with one conversation mid-turn.
func codexBusyHome(t *testing.T, id string) string {
	t.Helper()
	home := t.TempDir()
	sessions := filepath.Join(home, "sessions")
	if err := os.MkdirAll(sessions, 0o700); err != nil {
		t.Fatal(err)
	}
	rollout := filepath.Join(sessions, "busy.jsonl")
	line := `{"timestamp":"2026-10-23T06:31:58.271Z","type":"event_msg","payload":{"type":"task_started","turn_id":"t9"}}` + "\n"
	if err := os.WriteFile(rollout, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	pool, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(home, "state_5.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(`CREATE TABLE threads (id TEXT PRIMARY KEY, rollout_path TEXT, updated_at INTEGER, source TEXT, cwd TEXT, title TEXT,
		archived INTEGER, updated_at_ms INTEGER, thread_source TEXT, preview TEXT, name TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(`INSERT INTO threads VALUES (?, ?, 0, 'vscode', ?, 'title', 0, ?, 'user', '', '')`,
		id, rollout, home, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	return home
}

func TestCLICodexSendSaysQueued(t *testing.T) {
	const id = "01a16778-9f51-7eb1-9271-11fc10ab2809"
	home := codexBusyHome(t, id)
	n, _, cfg := startCLINode(t, func(c *config.Node) {
		c.Codex.Home = home
		c.Codex.Executable = filepath.Join(home, "no-codex")
	})
	for i, text := range []string{"first", "second"} {
		code, out, errOut := tether(t, "", "codex", "send", "--config", cfg, "--conversation", id, text)
		want := []string{"queued at position 1", "queued at position 2"}[i]
		if code != 0 || !strings.Contains(out, want) || !strings.Contains(out, "item q_") {
			t.Fatalf("send %s: %d %s%s", text, code, out, errOut)
		}
	}
	if q := n.Queue.List(id); len(q) != 2 || q[0].Host != "codex" {
		t.Fatalf("queue %+v", q)
	}
	code, out, _ := tether(t, "", "queue", "list", "--config", cfg, "--conversation", id)
	if code != 0 || !strings.Contains(out, "first") || !strings.Contains(out, "second") {
		t.Fatalf("queue list: %d %s", code, out)
	}
}

// Kiro and DSH print the same line; a send that went out says so as before.
func TestPrintQueued(t *testing.T) {
	var w bytes.Buffer
	if !printQueued(&w, []byte(`{"queued":true,"item_id":"q_0a1b","position":3}`)) || !strings.Contains(w.String(), "queued at position 3 (item q_0a1b)") {
		t.Fatalf("queued: %q", w.String())
	}
	w.Reset()
	if printQueued(&w, []byte(`{"sent":true}`)) || w.Len() != 0 {
		t.Fatalf("sent: %q", w.String())
	}
}
