package accounts

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/acctpool"
	"github.com/Miks221/tether-public/internal/cursor/adapters"
	_ "github.com/Miks221/tether-public/internal/cursor/adapters/v3_32_24"
	"github.com/Miks221/tether-public/internal/cursoracct"
)

func shape32(t *testing.T) adapters.LoginShape {
	t.Helper()
	a, ok := adapters.For("3.32.25")
	if !ok || a.LoginShape == nil {
		t.Fatal("3.32.25 has no login shape")
	}
	return a.LoginShape()
}

type runningLaunch struct{}

func (runningLaunch) Find() (bool, error)                             { return true, nil }
func (runningLaunch) OpenURL(context.Context, string) error           { return errors.New("deeplink") }
func (runningLaunch) RestartWith(context.Context, func() error) error { return errors.New("restart") }

func TestCaptureEncrypted(t *testing.T) {
	sh := shape32(t)
	ctx := context.Background()
	blob := sh.EncryptedPrefix + "desktop-blob"
	t.Run("capture", func(t *testing.T) {
		s, _ := rig(t)
		s.Desktop.Shape = &sh
		h, err := sql.Open("sqlite", s.Desktop.DBPath)
		if err != nil {
			t.Fatal(err)
		}
		_, err = h.Exec(`INSERT INTO ItemTable VALUES (?, ?), (?, ?), (?, ?)`,
			"cursorAuth/accessToken", blob,
			"cursorAuth/refreshToken", sh.EncryptedPrefix+"refresh-blob",
			"cursorAuth/cachedEmail", "enc@example.com")
		h.Close()
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.Capture(ctx, acctpool.AppCursor, "")
		if !errors.Is(err, ErrEncrypted) || strings.Contains(err.Error(), "desktop-blob") || strings.Contains(err.Error(), "not a Cursor") {
			t.Fatalf("capture: %v", err)
		}
		v, lerr := s.List(ctx, acctpool.AppCursor)
		if lerr != nil || len(v.Apps["cursor"].Entries) != 0 {
			t.Fatalf("pool changed: %v %+v", lerr, v.Apps)
		}
	})
	t.Run("paste", func(t *testing.T) {
		s, _ := rig(t)
		s.Desktop.Shape = &sh
		token := sh.DeviceBoundRefreshPrefix + strings.Repeat("b", 24)
		before, err := s.List(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.Paste(ctx, token, nil, false)
		if !errors.Is(err, ErrDeviceBound) || strings.Contains(err.Error(), "bbbb") {
			t.Fatalf("paste: %v", err)
		}
		after, rerr := s.List(ctx, "")
		if rerr != nil || len(after.Entries) != len(before.Entries) {
			t.Fatal("pool changed on paste")
		}
	})
	t.Run("switch", func(t *testing.T) {
		s, _ := rig(t)
		s.Desktop.Shape = &sh
		s.Desktop.Launcher = runningLaunch{}
		exp := time.Now().Add(10 * 24 * time.Hour)
		sess := cursoracct.Session{AccessToken: fakeJWT("auth0|user_z", exp, "a"), RefreshToken: fakeJWT("auth0|user_z", exp, "r"), Email: "z@x.com"}
		added, err := s.AddCursor(ctx, sess, acctpool.SourceWebLogin, "")
		if err != nil || len(added.Entries) != 1 {
			t.Fatalf("add: %v", err)
		}
		accessBefore := desktopAccess(t, s.Desktop.DBPath)
		_, err = s.Switch(ctx, SwitchOptions{Key: added.Entries[0].ID})
		if !errors.Is(err, ErrNeedsRestart) || strings.Contains(err.Error(), "user_z") {
			t.Fatalf("switch: %v", err)
		}
		if desktopAccess(t, s.Desktop.DBPath) != accessBefore {
			t.Fatal("desktop changed")
		}
	})
}

func TestListMembershipSubject(t *testing.T) {
	sh := shape32(t)
	if sh.SubjectPrefix == "" || len(sh.IdentityKeys) != 1 {
		t.Fatal("membership shape")
	}
	s, _ := rig(t)
	ctx := context.Background()
	sub := sh.SubjectPrefix + "pool"
	exp := time.Now().Add(10 * 24 * time.Hour)
	sess := cursoracct.Session{AccessToken: fakeJWT(sub, exp, "a"), RefreshToken: fakeJWT(sub, exp, "r"), Email: "pool@x.com"}
	added, err := s.AddCursor(ctx, sess, acctpool.SourceWebLogin, "")
	if err != nil || len(added.Entries) != 1 {
		t.Fatalf("add: %v", err)
	}
	entryID := added.Entries[0].ID
	emailID := acctpool.EntryID(acctpool.AppCursor, "shown@x.com")
	writeDesktop := func(member string) {
		t.Helper()
		h, err := sql.Open("sqlite", s.Desktop.DBPath)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		if _, err := h.Exec(`DELETE FROM ItemTable`); err != nil {
			t.Fatal(err)
		}
		rows := []any{
			"cursorAuth/accessToken", sh.EncryptedPrefix + "access-blob",
			"cursorAuth/refreshToken", sh.EncryptedPrefix + "refresh-blob",
			"cursorAuth/cachedEmail", "shown@x.com",
			sh.IdentityKeys[0], member,
		}
		if _, err := h.Exec(`INSERT INTO ItemTable VALUES (?, ?), (?, ?), (?, ?), (?, ?)`, rows...); err != nil {
			t.Fatal(err)
		}
	}
	writeDesktop(sub)
	v, err := s.List(ctx, acctpool.AppCursor)
	if err != nil {
		t.Fatal(err)
	}
	cur := v.Apps[acctpool.AppCursor].Current
	if v.Active.CursorDesktop != entryID || cur == nil || cur.ID != entryID || len(v.Apps[acctpool.AppCursor].Entries) != 1 {
		t.Fatalf("matched %+v active %q entries %d", cur, v.Active.CursorDesktop, len(v.Apps[acctpool.AppCursor].Entries))
	}
	writeDesktop("shown@x.com")
	v, err = s.List(ctx, acctpool.AppCursor)
	if err != nil {
		t.Fatal(err)
	}
	cur = v.Apps[acctpool.AppCursor].Current
	if v.Active.CursorDesktop != "" || cur == nil || cur.ID != "" || cur.Email != "shown@x.com" || len(v.Apps[acctpool.AppCursor].Entries) != 1 {
		t.Fatalf("unknown %+v active %q", cur, v.Active.CursorDesktop)
	}
	for _, e := range v.Apps[acctpool.AppCursor].Entries {
		if e.ID == emailID {
			t.Fatal("email became a pool entry")
		}
	}
	if cur.ID == emailID {
		t.Fatal("email became the current id")
	}
}

func desktopAccess(t *testing.T, path string) string {
	t.Helper()
	h, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	var v string
	_ = h.QueryRow(`SELECT value FROM ItemTable WHERE key = ?`, "cursorAuth/accessToken").Scan(&v)
	return v
}
