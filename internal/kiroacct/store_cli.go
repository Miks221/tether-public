package kiroacct

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite" // pure-Go driver, registered as "sqlite"
)

const (
	cliIDCToken      = "kirocli:odic:token"
	cliSocialToken   = "kirocli:social:token"
	cliRegistration  = "kirocli:odic:device-registration"
	cliLegacyToken   = "codewhisperer:odic:token"
	cliMaxValueBytes = 2 << 20
)

var cliScopes = []string{"codewhisperer:completions", "codewhisperer:analysis", "codewhisperer:conversations"}

// cliTokenKeys are the sign-in keys a switch or restore touches.
var cliTokenKeys = []string{cliIDCToken, cliSocialToken, cliRegistration, cliLegacyToken}

// errCLIUninitialized means the Kiro CLI database or its auth_kv table does
// not exist yet (run kiro-cli once); tether never creates them.
var errCLIUninitialized = errors.New("kiroacct: kiro-cli store uninitialized")

func cliDSN(path string, write bool) string {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	p := filepath.ToSlash(path)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	var b strings.Builder
	b.WriteString("file://")
	for i := 0; i < len(p); i++ {
		c := p[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("-._~/:", c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	if write {
		return b.String() + "?mode=rw&_pragma=busy_timeout(3000)"
	}
	return b.String() + "?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(3000)"
}

// openCLI opens an existing Kiro CLI database with the auth_kv table; it
// never creates the file or the table.
func openCLI(ctx context.Context, path string, write bool) (*sql.DB, error) {
	st, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil, errCLIUninitialized
	}
	if err != nil || !st.Mode().IsRegular() {
		return nil, fmt.Errorf("kiroacct: kiro-cli store unavailable")
	}
	db, err := sql.Open("sqlite", cliDSN(path, write))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	var name string
	err = db.QueryRowContext(ctx, "SELECT name FROM sqlite_master WHERE type='table' AND name='auth_kv'").Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		db.Close()
		return nil, errCLIUninitialized
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// cliSnapshot is the prior value of each sign-in key: a nil entry means the
// key was absent and should be deleted on restore.
type cliSnapshot map[string]*string

func readCLISnapshot(ctx context.Context, path string) (cliSnapshot, error) {
	db, err := openCLI(ctx, path, false)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	snap := cliSnapshot{}
	for _, k := range cliTokenKeys {
		snap[k] = nil
	}
	rows, err := db.QueryContext(ctx, "SELECT key, value FROM auth_kv")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var k, v string
		if rows.Scan(&k, &v) != nil || len(v) > cliMaxValueBytes {
			return nil, fmt.Errorf("kiroacct: kiro-cli store unreadable")
		}
		if _, ok := snap[k]; ok {
			vv := v
			snap[k] = &vv
		}
	}
	return snap, rows.Err()
}

// writeCLI sets the account's sign-in in auth_kv and removes the other
// sign-in keys, in one immediate transaction. It preserves an existing
// telemetry_generation on the IdC token.
func writeCLI(ctx context.Context, path string, r refreshed) error {
	db, err := openCLI(ctx, path, true)
	if err != nil {
		return err
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()

	var key, value string
	if r.kind == KindBuilderID {
		key = cliIDCToken
		tok := map[string]any{
			"access_token": r.accessToken, "refresh_token": r.refreshToken,
			"expires_at": r.expiresAt.Format(time.RFC3339Nano), "region": r.region,
			"start_url": builderStartURL, "oauth_flow": "Pkce", "scopes": cliScopes,
		}
		if tg := telemetryGeneration(ctx, conn); tg != nil {
			tok["telemetry_generation"] = tg
		}
		b, _ := json.Marshal(tok)
		value = string(b)
		reg, _ := json.Marshal(map[string]any{
			"client_id": r.clientID, "client_secret": r.clientSecret,
			"client_secret_expires_at": r.clientSecretExpiresAt.Format(time.RFC3339Nano),
			"region":                   r.region, "oauth_flow": "Pkce", "scopes": cliScopes,
		})
		if _, err := conn.ExecContext(ctx, "INSERT OR REPLACE INTO auth_kv(key,value) VALUES(?,?)", cliRegistration, string(reg)); err != nil {
			return err
		}
	} else {
		key = cliSocialToken
		b, _ := json.Marshal(map[string]any{
			"access_token": r.accessToken, "refresh_token": r.refreshToken,
			"expires_at": r.expiresAt.Format(time.RFC3339Nano),
			"provider":   strings.ToLower(r.provider), "profile_arn": r.profileArn,
		})
		value = string(b)
	}
	if _, err := conn.ExecContext(ctx, "INSERT OR REPLACE INTO auth_kv(key,value) VALUES(?,?)", key, value); err != nil {
		return err
	}
	for _, other := range cliTokenKeys {
		if other != key && !(r.kind == KindBuilderID && other == cliRegistration) {
			if _, err := conn.ExecContext(ctx, "DELETE FROM auth_kv WHERE key=?", other); err != nil {
				return err
			}
		}
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	committed = true
	return nil
}

func telemetryGeneration(ctx context.Context, conn *sql.Conn) json.RawMessage {
	var v string
	if conn.QueryRowContext(ctx, "SELECT value FROM auth_kv WHERE key=?", cliIDCToken).Scan(&v) != nil {
		return nil
	}
	var m map[string]json.RawMessage
	if json.Unmarshal([]byte(v), &m) != nil {
		return nil
	}
	return m["telemetry_generation"]
}

// restoreCLI puts the sign-in keys back to a snapshot: set those with a
// value, delete those that were absent.
func restoreCLI(ctx context.Context, path string, snap cliSnapshot) error {
	db, err := openCLI(ctx, path, true)
	if err != nil {
		return err
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()
	for _, k := range cliTokenKeys {
		if v := snap[k]; v != nil {
			if _, err := conn.ExecContext(ctx, "INSERT OR REPLACE INTO auth_kv(key,value) VALUES(?,?)", k, *v); err != nil {
				return err
			}
		} else {
			if _, err := conn.ExecContext(ctx, "DELETE FROM auth_kv WHERE key=?", k); err != nil {
				return err
			}
		}
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	committed = true
	return nil
}

// cliIdentity is a token-free description of the CLI's current sign-in.
func cliIdentity(ctx context.Context, path string) (kind, provider string, expires time.Time, present bool) {
	db, err := openCLI(ctx, path, false)
	if err != nil {
		return "", "", time.Time{}, false
	}
	defer db.Close()
	get := func(k string) (map[string]json.RawMessage, bool) {
		var v string
		if db.QueryRowContext(ctx, "SELECT value FROM auth_kv WHERE key=?", k).Scan(&v) != nil {
			return nil, false
		}
		var m map[string]json.RawMessage
		if json.Unmarshal([]byte(v), &m) != nil {
			return nil, false
		}
		return m, true
	}
	str := func(m map[string]json.RawMessage, k string) string {
		var s string
		json.Unmarshal(m[k], &s)
		return s
	}
	if m, ok := get(cliIDCToken); ok {
		exp, _ := time.Parse(time.RFC3339Nano, str(m, "expires_at"))
		return "builder_id", "BuilderId", exp, true
	}
	if m, ok := get(cliSocialToken); ok {
		exp, _ := time.Parse(time.RFC3339Nano, str(m, "expires_at"))
		return "social", str(m, "provider"), exp, true
	}
	return "", "", time.Time{}, false
}
