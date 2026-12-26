package loginsync

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const (
	idcToken     = "kirocli:odic:token"
	socialToken  = "kirocli:social:token"
	registration = "kirocli:odic:device-registration"
	legacyToken  = "codewhisperer:odic:token"
	builderStart = "https://view.awsapps.com/start"
)

var scopes = []string{"codewhisperer:completions", "codewhisperer:analysis", "codewhisperer:conversations"}

type kiroStore struct{ desktop, target string }

type desktopToken struct {
	Access   string `json:"accessToken"`
	Refresh  string `json:"refreshToken"`
	Expires  string `json:"expiresAt"`
	Method   string `json:"authMethod"`
	Provider string `json:"provider"`
	Hash     string `json:"clientIdHash"`
	Region   string `json:"region"`
	Profile  string `json:"profileArn"`
}

type desktopRegistration struct {
	ID      string `json:"clientId"`
	Secret  string `json:"clientSecret"`
	Expires string `json:"expiresAt"`
}

type cliToken struct {
	Access   string   `json:"access_token"`
	Refresh  string   `json:"refresh_token"`
	Expires  string   `json:"expires_at"`
	Region   string   `json:"region,omitempty"`
	StartURL string   `json:"start_url,omitempty"`
	Flow     string   `json:"oauth_flow,omitempty"`
	Scopes   []string `json:"scopes,omitempty"`
	Provider string   `json:"provider,omitempty"`
	Profile  string   `json:"profile_arn,omitempty"`
}

type cliRegistration struct {
	ID      string   `json:"client_id"`
	Secret  string   `json:"client_secret"`
	Expires string   `json:"client_secret_expires_at"`
	Region  string   `json:"region"`
	Flow    string   `json:"oauth_flow"`
	Scopes  []string `json:"scopes"`
}

func identity(parts ...string) string { b, _ := json.Marshal(parts); return string(b) }

// ReadDesktop reads the desktop token and its device registration.
func (s *kiroStore) ReadDesktop(ctx context.Context) (credentials, error) {
	b, err := readFile(s.desktop)
	if os.IsNotExist(err) {
		return credentials{}, nil
	}
	if err != nil {
		return credentials{}, errStore
	}
	c := credentials{present: true}
	var v desktopToken
	if json.Unmarshal(b, &v) != nil {
		c.problem = SourceInvalid
		return c, nil
	}
	c.access = v.Access
	c.refresh = v.Refresh
	if strings.TrimSpace(c.access) == "" || strings.TrimSpace(c.refresh) == "" || v.Expires == "" {
		c.problem = SourceMissing
		return c, nil
	}
	c.expires, err = time.Parse(time.RFC3339Nano, v.Expires)
	if err != nil {
		c.problem = SourceInvalid
		return c, nil
	}
	switch v.Method {
	case "IdC":
		if v.Provider != "BuilderId" && v.Provider != "Enterprise" {
			c.problem = SourceInvalid
			return c, nil
		}
		// A hash is a filename component, never an arbitrary path.
		h, e := hex.DecodeString(v.Hash)
		if e != nil || len(h) != 20 || len(v.Hash) != 40 {
			c.problem = SourceInvalid
			return c, nil
		}
		c.registrationPath = filepath.Join(filepath.Dir(s.desktop), v.Hash+".json")
		b, e = readFile(c.registrationPath)
		if e != nil {
			c.problem = SourceInvalid
			return c, nil
		}
		var r desktopRegistration
		if json.Unmarshal(b, &r) != nil || strings.TrimSpace(r.ID) == "" || strings.TrimSpace(r.Secret) == "" {
			c.problem = SourceInvalid
			return c, nil
		}
		c.clientExpires, e = time.Parse(time.RFC3339Nano, r.Expires)
		if e != nil {
			c.problem = SourceInvalid
			return c, nil
		}
		c.kind = "idc"
		c.region = v.Region
		if c.region == "" {
			c.region = "us-east-1"
		}
		c.startURL = builderStart
		c.clientID = r.ID
		c.clientSecret = r.Secret
		c.identity = identity(c.kind, c.startURL, c.region, c.clientID)
		if v.Provider == "Enterprise" {
			c.warning = "enterprise_start_url_unknown"
		}
	case "social":
		c.kind = "social"
		c.provider = strings.ToLower(v.Provider)
		c.profile = v.Profile
		if (c.provider != "github" && c.provider != "google") || strings.TrimSpace(c.profile) == "" {
			c.problem = SourceInvalid
			return c, nil
		}
		c.identity = identity(c.kind, c.provider, c.profile)
	default:
		c.problem = SourceInvalid
	}
	if ctx.Err() != nil {
		return credentials{}, errStore
	}
	return c, nil
}

// kiroDSN opens only existing databases; writes never create a store.
func kiroDSN(p string, write bool) string {
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	p = filepath.ToSlash(p)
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

func openKiro(ctx context.Context, p string, write bool) (*sql.DB, error) {
	st, err := os.Lstat(p)
	if os.IsNotExist(err) {
		return nil, errUninitialized
	}
	if err != nil || !st.Mode().IsRegular() {
		return nil, errStore
	}
	dsn := kiroDSN(p, write)
	h, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, errStore
	}
	h.SetMaxOpenConns(1)
	h.SetMaxIdleConns(1)
	var name string
	err = h.QueryRowContext(ctx, "SELECT name FROM sqlite_master WHERE type='table' AND name='auth_kv'").Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		h.Close()
		return nil, errUninitialized
	}
	if err != nil {
		h.Close()
		return nil, errStore
	}
	return h, nil
}

type querier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func readKiro(ctx context.Context, q querier) (credentials, error) {
	rows, err := q.QueryContext(ctx, "SELECT key, value FROM auth_kv WHERE key IN (?, ?, ?)", idcToken, socialToken, registration)
	if err != nil {
		return credentials{}, errStore
	}
	defer rows.Close()
	values := map[string]string{}
	for rows.Next() {
		var k, v string
		if rows.Scan(&k, &v) != nil || len(v) > maxStoreSize {
			return credentials{}, errStore
		}
		values[k] = v
	}
	if rows.Err() != nil {
		return credentials{}, errStore
	}
	var found []credentials
	for _, k := range []string{idcToken, socialToken} {
		raw, ok := values[k]
		if !ok {
			continue
		}
		c := credentials{present: true}
		var t cliToken
		if json.Unmarshal([]byte(raw), &t) != nil {
			c.problem = TargetUnrecognized
			found = append(found, c)
			continue
		}
		var fields map[string]json.RawMessage
		if json.Unmarshal([]byte(raw), &fields) != nil {
			return credentials{}, errStore
		}
		emptyTokens := strings.TrimSpace(string(fields["access_token"])) == "\"\"" && strings.TrimSpace(string(fields["refresh_token"])) == "\"\""
		c.access = t.Access
		c.refresh = t.Refresh
		c.expires, err = time.Parse(time.RFC3339Nano, t.Expires)
		if err != nil || (!emptyTokens && (strings.TrimSpace(t.Access) == "" || strings.TrimSpace(t.Refresh) == "")) {
			c.problem = TargetUnrecognized
		}
		if k == idcToken {
			var r cliRegistration
			if json.Unmarshal([]byte(values[registration]), &r) != nil || r.ID == "" || r.Secret == "" || t.StartURL == "" || t.Region == "" {
				c.problem = TargetUnrecognized
			}
			c.kind = "idc"
			c.clientID = r.ID
			c.region = t.Region
			c.startURL = t.StartURL
			c.identity = identity(c.kind, t.StartURL, t.Region, r.ID)
		} else {
			c.kind = "social"
			c.provider = strings.ToLower(t.Provider)
			c.profile = t.Profile
			if c.provider == "" || c.profile == "" {
				c.problem = TargetUnrecognized
			}
			c.identity = identity(c.kind, c.provider, c.profile)
		}
		if c.problem == "" && emptyTokens {
			c.problem = SourceMissing
		}
		found = append(found, c)
	}
	if len(found) == 0 {
		return credentials{}, nil
	}
	selected := found[0]
	selected.alternatives = found[1:]
	return selected, nil
}

// ReadCLI reads current token candidates from an existing CLI database.
func (s *kiroStore) ReadCLI(ctx context.Context) (credentials, error) {
	h, err := openKiro(ctx, s.target, false)
	if err != nil {
		return credentials{}, err
	}
	defer h.Close()
	return readKiro(ctx, h)
}

// WriteCLI rechecks and replaces CLI tokens in one immediate transaction.
func (s *kiroStore) WriteCLI(ctx context.Context, source credentials, allow func(credentials) bool) error {
	h, err := openKiro(ctx, s.target, true)
	if err != nil {
		return err
	}
	defer h.Close()
	conn, err := h.Conn(ctx)
	if err != nil {
		return errStore
	}
	defer conn.Close()
	if _, err = conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return errStore
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()
	current, err := readKiro(ctx, conn)
	if err != nil {
		return err
	}
	if !allow(current) {
		return errChanged
	}
	token := cliToken{Access: source.access, Refresh: source.refresh, Expires: source.expires.Format(time.RFC3339Nano)}
	key := socialToken
	if source.kind == "idc" {
		key = idcToken
		token.Region = source.region
		token.StartURL = source.startURL
		token.Flow = "Pkce"
		token.Scopes = scopes
		reg := cliRegistration{ID: source.clientID, Secret: source.clientSecret, Expires: source.clientExpires.Format(time.RFC3339Nano), Region: source.region, Flow: "Pkce", Scopes: scopes}
		b, _ := json.Marshal(reg)
		if _, err = conn.ExecContext(ctx, "INSERT OR REPLACE INTO auth_kv(key,value) VALUES(?,?)", registration, string(b)); err != nil {
			return errStore
		}
	} else {
		token.Provider = source.provider
		token.Profile = source.profile
	}
	b, _ := json.Marshal(token)
	if _, err = conn.ExecContext(ctx, "INSERT OR REPLACE INTO auth_kv(key,value) VALUES(?,?)", key, string(b)); err != nil {
		return errStore
	}
	for _, other := range []string{idcToken, socialToken, legacyToken} {
		if other != key {
			if _, err = conn.ExecContext(ctx, "DELETE FROM auth_kv WHERE key=?", other); err != nil {
				return errStore
			}
		}
	}
	if _, err = conn.ExecContext(ctx, "COMMIT"); err != nil {
		return errStore
	}
	committed = true
	return nil
}
