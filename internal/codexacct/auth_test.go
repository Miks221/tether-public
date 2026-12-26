package codexacct

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

type fakeCtrl struct {
	prepared, quit, open int
	failPrepare          bool
}

func (f *fakeCtrl) Prepare(context.Context) error {
	f.prepared++
	if f.failPrepare {
		return ErrNoRestart
	}
	return nil
}
func (f *fakeCtrl) Quit(context.Context) error { f.quit++; return nil }
func (f *fakeCtrl) Open(context.Context) error { f.open++; return nil }

func TestCodexWriteBacksUp(t *testing.T) {
	dir := t.TempDir()
	backups := filepath.Join(dir, "backups")
	clock := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	ctrl := &fakeCtrl{}
	s := &Store{
		Home: dir, BackupDir: backups, Ctrl: ctrl, RestartOK: true,
		Now: func() time.Time {
			clock = clock.Add(time.Second)
			return clock
		},
	}
	first := []byte(`{"auth_mode":"chatgpt","tokens":{"refresh_token":"first-token","id_token":"a.b.c"}}`)
	second := []byte(`{"auth_mode":"chatgpt","tokens":{"refresh_token":"second-token","id_token":"a.b.c"}}`)
	if _, err := s.Write(context.Background(), first, false); err != nil {
		t.Fatal(err)
	}
	if ctrl.quit != 0 || ctrl.open != 0 {
		t.Fatal("a write without restart quit or opened Codex")
	}
	fi, err := os.Lstat(filepath.Join(dir, "auth.json"))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm()&0o077 != 0 {
		t.Fatalf("mode %o", fi.Mode().Perm())
	}
	if _, err := s.Write(context.Background(), second, true); err != nil {
		t.Fatal(err)
	}
	if ctrl.prepared != 1 || ctrl.quit != 1 || ctrl.open != 1 {
		t.Fatalf("restart calls: prepared %d quit %d open %d", ctrl.prepared, ctrl.quit, ctrl.open)
	}
	got, err := os.ReadFile(filepath.Join(dir, "auth.json"))
	if err != nil || string(got) != string(second) {
		t.Fatalf("auth.json: %s %v", got, err)
	}
	entries, _ := os.ReadDir(backups)
	if len(entries) != 1 {
		t.Fatalf("backups: %d", len(entries))
	}
	saved, err := os.ReadFile(filepath.Join(backups, entries[0].Name()))
	if err != nil || string(saved) != string(first) {
		t.Fatalf("backup: %s %v", saved, err)
	}
	bf, err := os.Lstat(filepath.Join(backups, entries[0].Name()))
	if err != nil || (runtime.GOOS != "windows" && bf.Mode().Perm()&0o077 != 0) {
		t.Fatalf("backup mode: %v", err)
	}
	busy := &Store{Home: dir, BackupDir: backups, Ctrl: ctrl, RestartOK: true, Now: s.Now,
		Generating: func(context.Context) (bool, error) { return true, nil }}
	if _, err := busy.Write(context.Background(), []byte(`{"auth_mode":"x"}`), true); !errors.Is(err, ErrBusy) {
		t.Fatalf("busy: %v", err)
	}
	got, _ = os.ReadFile(filepath.Join(dir, "auth.json"))
	if string(got) != string(second) {
		t.Fatal("a busy restart changed auth.json")
	}
	for i := 0; i < 6; i++ {
		body := []byte(`{"auth_mode":"chatgpt","n":` + strings.Repeat("1", i+1) + `}`)
		if _, err := s.Write(context.Background(), body, false); err != nil {
			t.Fatal(err)
		}
	}
	entries, _ = os.ReadDir(backups)
	if len(entries) != keptBackups {
		t.Fatalf("kept %d backups, want %d", len(entries), keptBackups)
	}
}

func TestCodexCustomProviderNote(t *testing.T) {
	dir := t.TempDir()
	s := &Store{Home: dir, RestartOK: false}
	body := []byte("model = \"x\"\nrequires_openai_auth = false\n")
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"auth_mode":"chatgpt","tokens":{"id_token":"a.b.c","refresh_token":"r"}}`)
	if err := os.WriteFile(filepath.Join(dir, "auth.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, note, err := s.Capture(context.Background())
	if err != nil || note != NoteCustomProvider {
		t.Fatalf("capture note: %q %v", note, err)
	}
	note, err = s.Write(context.Background(), raw, false)
	if err != nil || note != NoteCustomProvider {
		t.Fatalf("write note: %q %v", note, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte("requires_openai_auth = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if note, err = s.Write(context.Background(), raw, false); err != nil || note != "" {
		t.Fatalf("note when auth is required: %q %v", note, err)
	}
	if _, err := s.Write(context.Background(), raw, true); !errors.Is(err, ErrNoRestart) {
		t.Fatalf("restart on this store: %v", err)
	}
}
