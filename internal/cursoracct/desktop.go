package cursoracct

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/db"
)

// The desktop's sign-in rows in state.vscdb (ItemTable).
const (
	keyPrefix  = "cursorAuth/"
	keyAccess  = "cursorAuth/accessToken"
	keyRefresh = "cursorAuth/refreshToken"
	keyEmail   = "cursorAuth/cachedEmail"
	keySignUp  = "cursorAuth/cachedSignUpType"
	keyPlan    = "cursorAuth/stripeMembershipType"
)

// accountRows belong to one account. A switch to a session without captured
// rows drops them and the desktop fetches them again for the new account.
// Device-key rows are not in this list: LoginShape names them, and a cold
// or restart write deletes each one, so a plaintext session is not left
// bound to a key this write did not bring.
var accountRows = []string{
	"cursorAuth/stripeMembershipAuthId", "cursorAuth/cachedTeam", "cursorAuth/stripeSubscriptionStatus",
	"cursorAuth/cachedScopedProfile", keySignUp,
}

// Launcher is the part of internal/cursor/launch a switch uses.
type Launcher interface {
	Find() (running bool, err error)
	OpenURL(ctx context.Context, u string) error
	RestartWith(ctx context.Context, between func() error) error
}

// Desktop is the Cursor desktop app of this computer.
type Desktop struct {
	DBPath   string
	Launcher Launcher
	Verify   time.Duration // how long a hot switch may take; default 25 s
	Every    time.Duration // poll interval while verifying; default 250 ms
	// Shape, when set, is the layout to use and is not replaced by a probe.
	// Nil means Version, or Installed when Version is empty.
	Shape *adapters.LoginShape
	// Version is the configured adapter version. Empty means probe.
	Version string
	// Installed reads the version on disk now. Nil means there is nothing
	// to probe. It is the existing install probe, called on each use.
	Installed func() string
	// Hot, when set, replaces the token deeplink on a running desktop that
	// does not accept one. Nil means that case is ErrNeedsRestart. The
	// function must not put the tokens on a link. account.login does not
	// set it.
	Hot func(ctx context.Context, s Session) error
	// Changed invalidates desktop-derived data once a switch is confirmed.
	// It runs after the write, before any attempt to relaunch the app.
	Changed func()
}

// ErrNoDesktopLogin: the desktop app is not signed in.
var ErrNoDesktopLogin = errors.New("cursoracct: the Cursor desktop app is not signed in")

// ErrHotSwitchTimeout: Cursor did not take the deeplink in time.
var ErrHotSwitchTimeout = errors.New("cursoracct: Cursor did not take the new sign-in in time; run again with --restart to close Cursor, write it and start Cursor again")

func (d *Desktop) readRows(ctx context.Context) (map[string]string, error) {
	if _, err := os.Stat(d.DBPath); err != nil {
		return nil, ErrNoDesktopLogin
	}
	h, err := sql.Open("sqlite", db.DSN(d.DBPath))
	if err != nil {
		return nil, errors.New("cursoracct: cannot open Cursor's state database")
	}
	defer h.Close()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	rows, err := h.QueryContext(ctx, `SELECT key, value FROM ItemTable WHERE key >= ? AND key < ?`, keyPrefix, "cursorAuth0")
	if err != nil {
		return nil, errors.New("cursoracct: cannot read Cursor's state database")
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k string
		var v sql.NullString
		if rows.Scan(&k, &v) != nil || len(v.String) > 1<<20 {
			return nil, errors.New("cursoracct: unexpected row in Cursor's state database")
		}
		out[k] = v.String
	}
	if rows.Err() != nil {
		return nil, errors.New("cursoracct: cannot read Cursor's state database")
	}
	return out, nil
}

// Plan reads cursorAuth/stripeMembershipType and nothing else. An absent
// row is an empty plan, not an error. Tokens are not read.
func (d *Desktop) Plan(ctx context.Context) (string, error) {
	if d == nil || d.DBPath == "" {
		return "", ErrNoDesktopLogin
	}
	if _, err := os.Stat(d.DBPath); err != nil {
		return "", ErrNoDesktopLogin
	}
	h, err := sql.Open("sqlite", db.DSN(d.DBPath))
	if err != nil {
		return "", errors.New("cursoracct: cannot open Cursor's state database")
	}
	defer h.Close()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var v sql.NullString
	err = h.QueryRowContext(ctx, `SELECT value FROM ItemTable WHERE key = ?`, keyPlan).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil || len(v.String) > 64 {
		return "", errors.New("cursoracct: cannot read Cursor's state database")
	}
	return strings.TrimSpace(v.String), nil
}

// Read returns the desktop's current sign-in, with its other cursorAuth/*
// rows, so it can be put in the pool and used on another computer.
// Encrypted and device-bound sign-ins are refused: they cannot leave this
// computer. Device-key rows are never part of the result.
func (d *Desktop) Read(ctx context.Context) (Session, error) {
	rows, err := d.readRows(ctx)
	if err != nil {
		return Session{}, err
	}
	access, refresh := rows[keyAccess], rows[keyRefresh]
	if access == "" {
		return Session{}, ErrNoDesktopLogin
	}
	if err := refuseStored(d.shapeFor(access, refresh), access, refresh); err != nil {
		return Session{}, err
	}
	if refresh == "" {
		refresh = access
	}
	s := Session{AccessToken: access, RefreshToken: refresh, Email: strings.TrimSpace(rows[keyEmail]), Membership: rows[keyPlan]}
	if err := s.Check(); err != nil {
		return Session{}, err
	}
	drop := deviceKeySet(d.shapeFor(access, refresh))
	s.Rows = map[string]string{}
	for k, v := range rows {
		switch k {
		case keyAccess, keyRefresh, keyEmail:
		default:
			if drop[k] {
				continue
			}
			s.Rows[k] = v
		}
	}
	return s, nil
}

// Current is the subject the desktop is signed in as ("" when signed out).
func (d *Desktop) Current(ctx context.Context) string {
	sub, _ := d.Who(ctx)
	return sub
}

// Signin names the desktop's sign-in without its tokens: the subject, the
// cached email and a digest of the refresh token, which changes with every
// new sign-in, also as the same account. All "" when signed out. When the
// tokens are present but no identity row has the subject shape, the email
// is still returned and the subject and digest are empty.
func (d *Desktop) Signin(ctx context.Context) (sub, email, digest string) {
	sub, email, digest, _ = d.Observe(ctx)
	return sub, email, digest
}

// Observe reads the desktop sign-in once. row digests the refresh-token row
// and is empty when that row is absent. sub, email and digest are display:
// the identity key can change sub while row stays put.
func (d *Desktop) Observe(ctx context.Context) (sub, email, digest, row string) {
	if d == nil {
		return "", "", "", ""
	}
	rows, err := d.readRows(ctx)
	if err != nil {
		return "", "", "", ""
	}
	if raw, ok := rows[keyRefresh]; ok {
		row = tokenDigest(raw)
	}
	id, email, digest, ok := d.identity(rows)
	if !ok {
		return "", email, "", row
	}
	return id, email, digest, row
}

// RefreshChanged reports a visible subject on a refresh-token row whose
// bytes differ. before and now are row digests from one Observe each.
func RefreshChanged(before, now, subject string) bool {
	return subject != "" && now != "" && now != before
}

// Who is the subject the desktop is signed in as and the email Cursor caches
// for it. The subject is empty when it cannot be read; the email may still
// be set. Both are empty when signed out. Neither is a credential.
func (d *Desktop) Who(ctx context.Context) (sub, email string) {
	rows, err := d.readRows(ctx)
	if err != nil {
		return "", ""
	}
	id, email, _, ok := d.identity(rows)
	if !ok {
		return "", email
	}
	return id, email
}

// Deeplink is the cursor://cursorAuth link that signs the running desktop in.
func Deeplink(s Session) string {
	u := "cursor://cursorAuth?route=login&accessToken=" + url.QueryEscape(s.AccessToken) + "&refreshToken=" + url.QueryEscape(s.RefreshToken)
	if t := s.teamID(); t > 0 {
		u += "&selectedTeamId=" + strconv.FormatInt(t, 10)
	}
	return u
}

// Switch methods in a result.
const (
	MethodHot     = "hot"     // the running desktop took the deeplink
	MethodCold    = "cold"    // written while Cursor was not running
	MethodRestart = "restart" // Cursor closed, written, started again
)

// Switch signs the desktop in as s: through the deeplink when Cursor runs
// (verified by the stored session's subject), written directly when it does
// not. restart closes a running Cursor (unsaved editors are lost after the
// grace period) and writes instead of using the deeplink. An optional gate
// runs after this call's Find and before a write, a restart, or a deeplink.
// running is that one Find. A non-nil error does none of the three. The gate
// belongs to this call; it is not stored on Desktop.
func (d *Desktop) Switch(ctx context.Context, s Session, restart bool, gate ...func(bool) error) (string, error) {
	if err := s.Check(); err != nil {
		return "", err
	}
	running, err := d.Launcher.Find()
	if err != nil {
		return "", err
	}
	if len(gate) > 0 && gate[0] != nil {
		if err := gate[0](running); err != nil {
			return "", err
		}
	}
	confirmed := func(err error) error {
		if err == nil && d.Changed != nil {
			d.Changed()
		}
		return err
	}
	write := func() error { return confirmed(d.write(ctx, s)) }
	switch {
	case !running:
		return MethodCold, write()
	case restart:
		return MethodRestart, d.Launcher.RestartWith(ctx, write)
	case !d.acceptsTokenDeeplink(ctx):
		if d.Hot == nil {
			return "", ErrNeedsRestart
		}
		if err := d.Hot(ctx, s); err != nil {
			return "", err
		}
		return MethodHot, confirmed(nil)
	}
	if err := d.Launcher.OpenURL(ctx, Deeplink(s)); err != nil {
		return MethodHot, err
	}
	if err := d.await(ctx, s.Subject()); err != nil {
		return MethodHot, err
	}
	if s.Email != "" {
		d.setEmail(ctx, s.Email)
	}
	return MethodHot, confirmed(nil)
}

// acceptsTokenDeeplink reports whether the running desktop will take a
// cursorAuth link that carries tokens. The layout is the configured version,
// otherwise Installed, read now. With neither, stored tokens that a
// registered layout calls encrypted or device-bound are not put on a link.
func (d *Desktop) acceptsTokenDeeplink(ctx context.Context) bool {
	if d != nil && d.Shape != nil {
		return d.Shape.TokenDeeplink
	}
	if v := d.versionNow(); v != "" {
		return ShapeFor(v).TokenDeeplink
	}
	rows, err := d.readRows(ctx)
	if err != nil {
		return true
	}
	_, ok := adapters.ShapeForTokens(rows[keyAccess], rows[keyRefresh])
	return !ok
}

func (d *Desktop) await(ctx context.Context, sub string) error {
	limit, every := d.Verify, d.Every
	if limit <= 0 {
		limit = 25 * time.Second
	}
	if every <= 0 {
		every = 250 * time.Millisecond
	}
	deadline := time.Now().Add(limit)
	for {
		if d.Current(ctx) == sub {
			return nil
		}
		if time.Now().After(deadline) {
			return ErrHotSwitchTimeout
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(every):
		}
	}
}

// setEmail keeps cachedEmail in step with the new subject after a hot
// switch (a mismatch upsets the desktop's account view), best-effort.
func (d *Desktop) setEmail(ctx context.Context, email string) {
	h, err := sql.Open("sqlite", db.WriteDSN(d.DBPath))
	if err != nil {
		return
	}
	defer h.Close()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, _ = h.ExecContext(ctx, `INSERT OR REPLACE INTO ItemTable(key, value) VALUES (?, ?)`, keyEmail, email)
}

// write replaces the sign-in rows in one immediate transaction. Only while
// Cursor is not running: a running desktop keeps ItemTable in memory and
// would write its old sign-in back.
func (d *Desktop) write(ctx context.Context, s Session) error {
	if _, err := os.Stat(d.DBPath); err != nil {
		return fmt.Errorf("cursoracct: Cursor's state database is missing (start Cursor once first)")
	}
	h, err := sql.Open("sqlite", db.WriteDSN(d.DBPath))
	if err != nil {
		return errors.New("cursoracct: cannot open Cursor's state database")
	}
	defer h.Close()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	conn, err := h.Conn(ctx)
	if err != nil {
		return errors.New("cursoracct: cannot open Cursor's state database")
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return errors.New("cursoracct: Cursor's state database is busy")
	}
	fail := func() error {
		_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		return errors.New("cursoracct: writing Cursor's state database failed (nothing changed)")
	}
	put := func(k, v string) error {
		_, err := conn.ExecContext(ctx, `INSERT OR REPLACE INTO ItemTable(key, value) VALUES (?, ?)`, k, v)
		return err
	}
	drop := deviceKeySet(d.shape())
	cleaned := map[string]string{}
	for k, v := range s.Rows {
		if drop[k] || !strings.HasPrefix(k, keyPrefix) {
			continue
		}
		cleaned[k] = v
	}
	if len(s.Rows) > 0 {
		if _, err := conn.ExecContext(ctx, `DELETE FROM ItemTable WHERE key >= ? AND key < ?`, keyPrefix, "cursorAuth0"); err != nil {
			return fail()
		}
		for k, v := range cleaned {
			if err := put(k, v); err != nil {
				return fail()
			}
		}
	} else {
		for _, k := range accountRows {
			if _, err := conn.ExecContext(ctx, `DELETE FROM ItemTable WHERE key = ?`, k); err != nil {
				return fail()
			}
		}
		for k := range drop {
			if _, err := conn.ExecContext(ctx, `DELETE FROM ItemTable WHERE key = ?`, k); err != nil {
				return fail()
			}
		}
	}
	if err := put(keyAccess, s.AccessToken); err != nil {
		return fail()
	}
	if err := put(keyRefresh, s.RefreshToken); err != nil {
		return fail()
	}
	if s.Email != "" {
		if err := put(keyEmail, s.Email); err != nil {
			return fail()
		}
	} else if _, err := conn.ExecContext(ctx, `DELETE FROM ItemTable WHERE key = ?`, keyEmail); err != nil {
		return fail()
	}
	if s.Membership != "" {
		if err := put(keyPlan, s.Membership); err != nil {
			return fail()
		}
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return fail()
	}
	_, _ = conn.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
	return nil
}

// hotRows are the four rows a hot switch copies before it sends and writes
// back on failure. The email row is not one of them. Device-key names come
// from this desktop's login shape.
func (d *Desktop) hotRows() (keys []string, keyName, jktName string) {
	rows := d.shape().DeviceKeyRows
	if len(rows) == 0 {
		rows = adapters.DeviceKeyRows()
	}
	for _, k := range rows {
		switch {
		case strings.HasSuffix(k, "Jkt"):
			jktName = k
		case strings.HasSuffix(k, "Key"):
			keyName = k
		}
	}
	keys = []string{keyAccess, keyRefresh}
	if keyName != "" {
		keys = append(keys, keyName)
	}
	if jktName != "" {
		keys = append(keys, jktName)
	}
	return keys, keyName, jktName
}

// AuthByte is one ItemTable row as it was. Present false means the row
// was absent; a restore deletes it.
type AuthByte struct {
	Present bool
	Value   string
}

// AuthSnap is those four rows, held only in memory.
type AuthSnap struct {
	Rows map[string]AuthByte
}

// AuthSeen is the read-only check after a deliver. Device-key fields are
// presence only.
type AuthSeen struct {
	Refresh        string
	RefreshPresent bool
	Email          string
	EmailPresent   bool
	SignUp         string
	Jkt            bool
	Key            bool
}

func (d *Desktop) openAuth(ctx context.Context, write bool) (*sql.DB, error) {
	if d == nil || d.DBPath == "" {
		return nil, ErrNoDesktopLogin
	}
	if _, err := os.Stat(d.DBPath); err != nil {
		return nil, ErrNoDesktopLogin
	}
	dsn := db.DSN(d.DBPath)
	if write {
		dsn = db.WriteDSN(d.DBPath)
	}
	h, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, errors.New("cursoracct: cannot open Cursor's state database")
	}
	return h, nil
}

// SnapshotAuth copies the four hot-switch rows. It does not log them.
func (d *Desktop) SnapshotAuth(ctx context.Context) (AuthSnap, error) {
	h, err := d.openAuth(ctx, false)
	if err != nil {
		return AuthSnap{}, err
	}
	defer h.Close()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	snap := AuthSnap{Rows: map[string]AuthByte{}}
	keys, _, _ := d.hotRows()
	for _, k := range keys {
		var v string
		err := h.QueryRowContext(ctx, `SELECT CAST(value AS TEXT) FROM ItemTable WHERE key = ?`, k).Scan(&v)
		if errors.Is(err, sql.ErrNoRows) {
			snap.Rows[k] = AuthByte{}
			continue
		}
		if err != nil {
			return AuthSnap{}, errors.New("cursoracct: cannot read Cursor's state database")
		}
		snap.Rows[k] = AuthByte{Present: true, Value: v}
	}
	return snap, nil
}

// RestoreAuth writes the four rows back. A row that was absent is deleted.
// The email row is left as the desktop wrote it.
func (d *Desktop) RestoreAuth(ctx context.Context, snap AuthSnap) error {
	h, err := d.openAuth(ctx, true)
	if err != nil {
		return err
	}
	defer h.Close()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	conn, err := h.Conn(ctx)
	if err != nil {
		return errors.New("cursoracct: cannot open Cursor's state database")
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return errors.New("cursoracct: Cursor's state database is busy")
	}
	fail := func() error {
		_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		return errors.New("cursoracct: writing Cursor's state database failed (nothing changed)")
	}
	keys, _, _ := d.hotRows()
	for _, k := range keys {
		row := snap.Rows[k]
		if row.Present {
			if _, err := conn.ExecContext(ctx, `INSERT OR REPLACE INTO ItemTable(key, value) VALUES (?, ?)`, k, row.Value); err != nil {
				return fail()
			}
			continue
		}
		if _, err := conn.ExecContext(ctx, `DELETE FROM ItemTable WHERE key = ?`, k); err != nil {
			return fail()
		}
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return fail()
	}
	_, _ = conn.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
	return nil
}

// AuthMatches reports whether the four hot-switch rows still equal snap.
// It reads through a read-only connection and does not return the values.
func (d *Desktop) AuthMatches(ctx context.Context, snap AuthSnap) error {
	h, err := d.openAuth(ctx, false)
	if err != nil {
		return err
	}
	defer h.Close()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	keys, _, _ := d.hotRows()
	for _, k := range keys {
		var v string
		err := h.QueryRowContext(ctx, `SELECT CAST(value AS TEXT) FROM ItemTable WHERE key = ?`, k).Scan(&v)
		want := snap.Rows[k]
		if errors.Is(err, sql.ErrNoRows) {
			if want.Present {
				return errors.New("cursoracct: restored rows do not match")
			}
			continue
		}
		if err != nil {
			return errors.New("cursoracct: cannot read Cursor's state database")
		}
		if !want.Present || v != want.Value {
			return errors.New("cursoracct: restored rows do not match")
		}
	}
	return nil
}

// ObserveAuth reads the refresh row, the email row, and whether the two
// device-key rows exist. It does not return the device-key values. The
// connection is read-only so a poll does not take Cursor's write lock.
func (d *Desktop) ObserveAuth(ctx context.Context) (AuthSeen, error) {
	h, err := d.openAuth(ctx, false)
	if err != nil {
		return AuthSeen{}, err
	}
	defer h.Close()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var seen AuthSeen
	read := func(k string) (string, bool, error) {
		var v string
		err := h.QueryRowContext(ctx, `SELECT CAST(value AS TEXT) FROM ItemTable WHERE key = ?`, k).Scan(&v)
		if errors.Is(err, sql.ErrNoRows) {
			return "", false, nil
		}
		if err != nil {
			return "", false, errors.New("cursoracct: cannot read Cursor's state database")
		}
		return v, true, nil
	}
	if seen.Refresh, seen.RefreshPresent, err = read(keyRefresh); err != nil {
		return AuthSeen{}, err
	}
	if seen.Email, seen.EmailPresent, err = read(keyEmail); err != nil {
		return AuthSeen{}, err
	}
	if seen.SignUp, _, err = read(keySignUp); err != nil {
		return AuthSeen{}, err
	}
	_, keyName, jktName := d.hotRows()
	if jktName != "" {
		if _, seen.Jkt, err = read(jktName); err != nil {
			return AuthSeen{}, err
		}
	}
	if keyName != "" {
		if _, seen.Key, err = read(keyName); err != nil {
			return AuthSeen{}, err
		}
	}
	return seen, nil
}
