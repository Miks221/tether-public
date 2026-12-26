package kiroacct

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	tokAccess  = "ACCESS-TOKEN-must-not-leak"
	tokRefresh = "REFRESH-TOKEN-must-not-leak"
)

var fixedNow = time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)

func fakeClientSecret(t *testing.T, exp time.Time) string {
	t.Helper()
	payload := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"exp":%d}`, exp.Unix())))
	return "CLIENT-SECRET-must-not-leak." + payload + ".sig"
}

type rig struct {
	s           *Stores
	dir         string
	tokenStatus int // the oidc /token status; 200 unless a test sets it
}

func newRig(t *testing.T) *rig {
	t.Helper()
	dir := t.TempDir()
	r := &rig{dir: dir, tokenStatus: 200}
	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, _ *http.Request) {
		if r.tokenStatus != 200 {
			http.Error(w, "no", r.tokenStatus)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"accessToken": tokAccess, "refreshToken": tokRefresh, "expiresIn": 3600})
	})
	mux.HandleFunc("/refreshToken", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"accessToken": tokAccess, "refreshToken": tokRefresh, "profileArn": "arn:aws:codewhisperer::social", "expiresIn": 3600})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, req *http.Request) {
		switch req.Header.Get("X-Amz-Target") {
		case "AmazonCodeWhispererService.ListAvailableProfiles":
			json.NewEncoder(w).Encode(map[string]any{"profiles": []map[string]any{{"arn": "arn:aws:codewhisperer::builder", "profileName": "Acme"}}})
		case "AmazonCodeWhispererService.GetUsageLimits":
			json.NewEncoder(w).Encode(map[string]any{
				"userInfo":           map[string]any{"email": "new@example.com"},
				"subscriptionInfo":   map[string]any{"subscriptionTitle": "Pro"},
				"usageBreakdownList": []map[string]any{{"currentUsage": 5.0, "usageLimit": 100.0}},
			})
		default:
			http.Error(w, "bad target", 400)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	r.s = &Stores{
		IDECacheDir:  filepath.Join(dir, "aws", "cache"),
		IDEProfile:   filepath.Join(dir, "kiro", "profile.json"),
		CLIPath:      filepath.Join(dir, "cli", "data.sqlite3"),
		CrewDataHome: filepath.Join(dir, "crew"),
		BackupDir:    filepath.Join(dir, "backups"),
		now:          func() time.Time { return fixedNow },
		http:         srv.Client(),
		ep: endpoints{
			oidc:   func(string) string { return srv.URL + "/token" },
			social: srv.URL + "/refreshToken",
			q:      func(string) string { return srv.URL + "/" },
		},
	}
	return r
}

// makeCLI creates a kiro-cli database with the auth_kv table (as kiro-cli's
// own migration would) and optional seed rows.
func (r *rig) makeCLI(t *testing.T, seed map[string]string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(r.s.CLIPath), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", r.s.CLIPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE auth_kv(key TEXT PRIMARY KEY, value TEXT)`); err != nil {
		t.Fatal(err)
	}
	for k, v := range seed {
		if _, err := db.Exec(`INSERT INTO auth_kv(key,value) VALUES(?,?)`, k, v); err != nil {
			t.Fatal(err)
		}
	}
}

func (r *rig) cliKeys(t *testing.T) map[string]string {
	t.Helper()
	db, err := sql.Open("sqlite", r.s.CLIPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT key, value FROM auth_kv`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		rows.Scan(&k, &v)
		out[k] = v
	}
	return out
}

func builderInput(t *testing.T) string {
	return `说明\n{"email":"new@example.com","accessToken":"old","refreshToken":"R-builder","clientId":"cid","clientSecret":"` +
		fakeClientSecret(t, fixedNow.Add(60*24*time.Hour)) + `","authMethod":"IdC","provider":"BuilderId"}\n末尾`
}

func TestSwitchBuilderAllTargets(t *testing.T) {
	r := newRig(t)
	r.makeCLI(t, nil)
	res, err := r.s.Switch(context.Background(), Options{Text: builderInput(t)})
	if err != nil {
		t.Fatal(err)
	}
	actions := map[string]string{}
	for _, tr := range res.Targets {
		actions[tr.Target] = tr.Action + ":" + tr.Reason
	}
	if actions[TargetIDE] != "written:" || actions[TargetCLI] != "written:" || actions[TargetCrew] != "written:follows_cli" {
		t.Fatalf("targets = %+v", res.Targets)
	}
	if res.Email != "new@example.com" || res.Subscription != "Pro" || res.Usage != "5/100" || !res.Verified {
		t.Fatalf("verify info not folded in: %+v", res)
	}
	// IDE token file
	var tok map[string]any
	readJSON(t, filepath.Join(r.s.IDECacheDir, ideTokenName), &tok)
	if tok["provider"] != "BuilderId" || tok["authMethod"] != "IdC" || tok["accessToken"] != tokAccess {
		t.Fatalf("ide token = %+v", tok)
	}
	if _, err := os.Stat(filepath.Join(r.s.IDECacheDir, clientIDHash()+".json")); err != nil {
		t.Fatalf("registration file missing: %v", err)
	}
	// CLI keys
	keys := r.cliKeys(t)
	if _, ok := keys[cliIDCToken]; !ok {
		t.Fatalf("idc token not written: %v", mapKeys(keys))
	}
	if _, ok := keys[cliRegistration]; !ok {
		t.Fatalf("registration not written")
	}
	if _, ok := keys[cliSocialToken]; ok {
		t.Fatalf("social token should be gone")
	}
	// backup exists
	if res.Backup == "" {
		t.Fatal("no backup recorded")
	}
	if _, err := os.Stat(res.Backup); err != nil {
		t.Fatalf("backup file missing: %v", err)
	}
	assertNoTokenLeak(t, res, r.s.Status(context.Background()))
}

func TestSwitchSocial(t *testing.T) {
	r := newRig(t)
	r.makeCLI(t, nil)
	in := `{"email":"s@example.com","refreshToken":"R-social","provider":"Github"}`
	res, err := r.s.Switch(context.Background(), Options{Text: in})
	if err != nil {
		t.Fatal(err)
	}
	var tok map[string]any
	readJSON(t, filepath.Join(r.s.IDECacheDir, ideTokenName), &tok)
	if tok["authMethod"] != "social" || tok["provider"] != "Github" || tok["profileArn"] != "arn:aws:codewhisperer::social" {
		t.Fatalf("social ide token = %+v", tok)
	}
	var cliTok map[string]any
	if err := json.Unmarshal([]byte(r.cliKeys(t)[cliSocialToken]), &cliTok); err != nil {
		t.Fatal(err)
	}
	if cliTok["provider"] != "github" {
		t.Fatalf("cli social provider should be lowercased: %+v", cliTok)
	}
	assertNoTokenLeak(t, res, nil)
}

func TestSwitchOnlyIDE(t *testing.T) {
	r := newRig(t)
	r.makeCLI(t, map[string]string{cliSocialToken: `{"access_token":"keep","provider":"github"}`})
	_, err := r.s.Switch(context.Background(), Options{Text: builderInput(t), Targets: []string{TargetIDE}})
	if err != nil {
		t.Fatal(err)
	}
	if keys := r.cliKeys(t); keys[cliSocialToken] != `{"access_token":"keep","provider":"github"}` {
		t.Fatalf("cli should be untouched: %v", mapKeys(keys))
	}
}

func TestSwitchCLIUninitializedWritesNothing(t *testing.T) {
	r := newRig(t) // no makeCLI: the database does not exist
	res, err := r.s.Switch(context.Background(), Options{Text: builderInput(t)})
	if !errors.Is(err, errCLIUninitialized) {
		t.Fatalf("err = %v, want cli uninitialized", err)
	}
	if _, statErr := os.Stat(filepath.Join(r.s.IDECacheDir, ideTokenName)); statErr == nil {
		t.Fatal("ide must not be written when a selected store fails precheck")
	}
	if len(res.Targets) != 0 {
		t.Fatalf("no target should report written: %+v", res.Targets)
	}
}

func TestSwitchRefreshRejectedWritesNothing(t *testing.T) {
	r := newRig(t)
	r.makeCLI(t, nil)
	r.tokenStatus = 400
	res, err := r.s.Switch(context.Background(), Options{Text: builderInput(t)})
	var f *Failure
	if !errors.As(err, &f) || f.Reason != ReasonRefreshRejected {
		t.Fatalf("err = %v, want refresh_rejected", err)
	}
	if _, statErr := os.Stat(filepath.Join(r.s.IDECacheDir, ideTokenName)); statErr == nil {
		t.Fatal("nothing should be written on refresh failure")
	}
	if len(res.Targets) != 0 {
		t.Fatalf("no writes: %+v", res.Targets)
	}
}

func TestUndoRestoresPrior(t *testing.T) {
	r := newRig(t)
	prior := `{"access_token":"PRIOR","refresh_token":"PRIOR-R","provider":"github","profile_arn":"arn:old"}`
	r.makeCLI(t, map[string]string{cliSocialToken: prior})
	// a prior IDE token too
	if err := os.MkdirAll(r.s.IDECacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	priorIDE := `{"accessToken":"PRIOR","authMethod":"social","provider":"Github"}`
	os.WriteFile(filepath.Join(r.s.IDECacheDir, ideTokenName), []byte(priorIDE), 0o600)

	if _, err := r.s.Switch(context.Background(), Options{Text: builderInput(t)}); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.cliKeys(t)[cliIDCToken]; !ok {
		t.Fatal("switch did not write idc")
	}
	if _, err := r.s.Undo(context.Background()); err != nil {
		t.Fatal(err)
	}
	keys := r.cliKeys(t)
	if keys[cliSocialToken] != prior {
		t.Fatalf("cli social not restored: %v", mapKeys(keys))
	}
	if _, ok := keys[cliIDCToken]; ok {
		t.Fatal("idc token should be gone after undo")
	}
	var tok map[string]any
	readJSON(t, filepath.Join(r.s.IDECacheDir, ideTokenName), &tok)
	if tok["accessToken"] != "PRIOR" {
		t.Fatalf("ide not restored: %+v", tok)
	}
	// the prior (social) account had no registration file; undo must remove
	// the Builder ID one the switch created, so no client secret lingers.
	if _, err := os.Stat(filepath.Join(r.s.IDECacheDir, clientIDHash()+".json")); !os.IsNotExist(err) {
		t.Fatal("undo left the builder registration file behind")
	}
}

func TestParseAndPick(t *testing.T) {
	r := newRig(t)
	two := "[" + `{"refreshToken":"R1","clientId":"c","clientSecret":"s"}` + "," + `{"refreshToken":"R2","provider":"github","email":"two@x.com"}` + "]"
	sums, err := r.s.Parse(two)
	if err != nil || len(sums) != 2 {
		t.Fatalf("parse = %v %v", sums, err)
	}
	r.makeCLI(t, nil)
	if _, err := r.s.Switch(context.Background(), Options{Text: two}); !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("want ambiguous, got %v", err)
	}
	res, err := r.s.Switch(context.Background(), Options{Text: two, Pick: 2})
	if err != nil {
		t.Fatal(err)
	}
	if res.Account.Provider != "Github" {
		t.Fatalf("pick 2 should be the social account: %+v", res.Account)
	}
}

// TestStatusSameAccountIgnoresProviderCase: the desktop app writes
// "Github", the CLI "github"; one social login is the same account.
func TestStatusSameAccountIgnoresProviderCase(t *testing.T) {
	r := newRig(t)
	r.makeCLI(t, nil)
	if _, err := r.s.Switch(context.Background(), Options{Text: `{"refreshToken":"R-social","provider":"Github"}`}); err != nil {
		t.Fatal(err)
	}
	if rep := r.s.Status(context.Background()); !rep.SameAccount || rep.IDE.Provider == rep.CLI.Provider {
		t.Fatalf("status = %+v", rep)
	}
}

func TestBadTargetRejected(t *testing.T) {
	r := newRig(t)
	if _, err := r.s.Switch(context.Background(), Options{Text: builderInput(t), Targets: []string{"servers"}}); !errors.Is(err, ErrBadTarget) {
		t.Fatalf("want bad target, got %v", err)
	}
}

// helpers

func readJSON(t *testing.T, path string, out any) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, out); err != nil {
		t.Fatal(err)
	}
}

func mapKeys(m map[string]string) []string {
	var k []string
	for key := range m {
		k = append(k, key)
	}
	return k
}

func assertNoTokenLeak(t *testing.T, values ...any) {
	t.Helper()
	for _, v := range values {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{tokAccess, tokRefresh, "CLIENT-SECRET-must-not-leak", "R-builder", "R-social"} {
			if strings.Contains(string(b), secret) {
				t.Fatalf("token leaked into output %T: %s", v, secret)
			}
		}
	}
}
