package codexacct

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// stuckCtrl is a Codex that ignores the quit.
type stuckCtrl struct{ fakeCtrl }

func (*stuckCtrl) Running(context.Context) (bool, error) { return true, nil }

func TestCodexWriteWaitsForTheQuit(t *testing.T) {
	old := quitWait
	quitWait = 300 * time.Millisecond
	defer func() { quitWait = old }()

	dir := t.TempDir()
	first := []byte(`{"auth_mode":"chatgpt","tokens":{"refresh_token":"first-token","id_token":"a.b.c"}}`)   // alloc: fake test fixture
	second := []byte(`{"auth_mode":"chatgpt","tokens":{"refresh_token":"second-token","id_token":"a.b.c"}}`) // alloc: fake test fixture
	calm := &Store{Home: dir, BackupDir: filepath.Join(dir, "backups"), Ctrl: &fakeCtrl{}, RestartOK: true}
	if _, err := calm.Write(context.Background(), first, false); err != nil {
		t.Fatal(err)
	}
	ctrl := &stuckCtrl{}
	s := &Store{Home: dir, BackupDir: filepath.Join(dir, "backups"), Ctrl: ctrl, RestartOK: true}
	if _, err := s.Write(context.Background(), second, true); !errors.Is(err, ErrStillRunning) {
		t.Fatalf("a Codex that did not quit: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "auth.json"))
	if err != nil || string(got) != string(first) {
		t.Fatal("auth.json changed under a running Codex")
	}
	if ctrl.open != 0 {
		t.Fatal("Codex was opened again")
	}
}
