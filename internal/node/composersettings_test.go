package node

import (
	"os"
	"path/filepath"
	"testing"
)

func TestComposerQueueJSONC(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	body := []byte("{\n  // a comment\n  \"cursor.composer.queueMessageDefaultBehavior\": \"stop-and-send\", /* block */\n  \"note\": \"keep // this\",\n  \"cursor.composer.queueManualSendBehavior2\": \"steer\",\n}\n")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	got := readComposerQueue(path)
	if got.Default != "stop-and-send" || got.Manual != "steer" {
		t.Fatalf("%+v", got)
	}
}

func TestComposerQueueMissingFile(t *testing.T) {
	got := readComposerQueue(filepath.Join(t.TempDir(), "missing.json"))
	if got != defaultComposerQueue() {
		t.Fatalf("%+v", got)
	}
	if got := readComposerQueue(""); got != defaultComposerQueue() {
		t.Fatalf("empty path %+v", got)
	}
}

func TestComposerQueueUnknownValues(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	body := []byte("{\n  \"cursor.composer.queueMessageDefaultBehavior\": \"teleport\",\n  \"cursor.composer.queueManualSendBehavior2\": \"now\",\n}\n")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readComposerQueue(path); got != defaultComposerQueue() {
		t.Fatalf("%+v", got)
	}
	partial := []byte("{\n  \"cursor.composer.queueMessageDefaultBehavior\": \"send\",\n  \"cursor.composer.queueManualSendBehavior2\": 2,\n}\n")
	if err := os.WriteFile(path, partial, 0o600); err != nil {
		t.Fatal(err)
	}
	got := readComposerQueue(path)
	if got.Default != "send" || got.Manual != "interrupt" {
		t.Fatalf("%+v", got)
	}
	if err := os.WriteFile(path, []byte("{ not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readComposerQueue(path); got != defaultComposerQueue() {
		t.Fatalf("broken file %+v", got)
	}
}

func TestComposerQueueStatusUsesTheFile(t *testing.T) {
	f := moltenFix(t)
	writeQueueSettings(t, f.n, `{"cursor.composer.queueMessageDefaultBehavior":"steer","cursor.composer.queueManualSendBehavior2":"steer"}`)
	q := f.n.composerQueue()
	if q.Default != "steer" || q.Manual != "steer" {
		t.Fatalf("%+v", q)
	}
	f.n.cursorSettingsPath = filepath.Join(t.TempDir(), "gone.json")
	if q = f.n.composerQueue(); q != defaultComposerQueue() {
		t.Fatalf("missing %+v", q)
	}
}

func TestComposerQueueFollowsStateDB(t *testing.T) {
	f := moltenFix(t)
	f.n.cursorSettingsPath = ""
	path := f.n.composerSettingsPath()
	want := filepath.Join(f.user, "User", "settings.json")
	if path != want {
		t.Fatalf("path %s want %s", path, want)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	body := []byte("{\n// beside the state database\n\"cursor.composer.queueMessageDefaultBehavior\": \"stop-and-send\",\n\"cursor.composer.queueManualSendBehavior2\": \"interrupt\",\n}\n")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := f.n.composerQueue(); got.Default != "stop-and-send" || got.Manual != "interrupt" {
		t.Fatalf("%+v", got)
	}
	f.n.cfg.Cursor.StateDB = ""
	f.n.cursorSettingsPinned = true
	f.n.cursorSettingsPath = ""
	if f.n.composerSettingsPath() != "" {
		t.Fatal("a pinned empty path must not read the machine settings")
	}
	if got := f.n.composerQueue(); got != defaultComposerQueue() {
		t.Fatalf("defaults %+v", got)
	}
}
