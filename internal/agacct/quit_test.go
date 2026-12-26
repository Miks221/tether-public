package agacct

import (
	"context"
	"errors"
	"testing"
	"time"
)

// stuckCtrl is an app that ignores the quit.
type stuckCtrl struct{ fakeCtrl }

func (s *stuckCtrl) Quit(context.Context) error { s.quit++; return nil }

// deafKeys accepts a write and keeps what it had.
type deafKeys struct{ memKeys }

func (d *deafKeys) Set(context.Context, []byte) error { d.set++; return nil }

func TestAgacctWriteWaitsForTheQuit(t *testing.T) {
	old := quitWait
	quitWait = 300 * time.Millisecond
	defer func() { quitWait = old }()

	keys := &memKeys{}
	ctrl := &stuckCtrl{fakeCtrl{on: true}}
	s := &Store{Codec: keychainCodec{}, Keys: keys, Ctrl: ctrl, RestartOK: true, BackupDir: t.TempDir()}
	a := Account{Email: "a@b.c", RefreshToken: "refresh-token-value", Expired: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	if _, err := s.Write(context.Background(), a, true); !errors.Is(err, ErrStillRunning) {
		t.Fatalf("an app that did not quit: %v", err)
	}
	if keys.set != 0 || ctrl.open != 0 {
		t.Fatalf("the keychain was written under a running app: sets %d opens %d", keys.set, ctrl.open)
	}
}

func TestAgacctWriteReadsBack(t *testing.T) {
	keys := &deafKeys{}
	ctrl := &fakeCtrl{}
	s := &Store{Codec: keychainCodec{}, Keys: keys, Ctrl: ctrl, RestartOK: true}
	a := Account{Email: "a@b.c", RefreshToken: "refresh-token-value", Expired: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	if _, err := s.Write(context.Background(), a, false); err == nil {
		t.Fatal("a write that did not land was reported as written")
	}
}
