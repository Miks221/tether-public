package node

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/accounts"
	"github.com/Miks221/tether-public/internal/acctpool"
	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/protocol"
)

func TestAccountPasteUnrecognized(t *testing.T) {
	n, logs := newTestNode(t)
	const marker = "MARKER-paste-garbage"
	_, err := call(t, n, string(capability.AccountPaste), `{"text":"hello `+marker+`"}`)
	if code(err) != protocol.CodeBadRequest || err == nil || !strings.Contains(err.Error(), "unrecognized") || strings.Contains(err.Error(), marker) || strings.Contains(logs.String(), marker) {
		t.Fatal("garbage was echoed")
	}
}

func TestAccountPasteAntigravityNeedsPool(t *testing.T) {
	n, logs := newTestNode(t)
	const token = "ag-refresh-needs-pool" // alloc: fake test fixture
	body, _ := json.Marshal(map[string]string{"text": `{"type":"antigravity","refresh_token":"` + token + `","email":"a@x.com"}`})
	_, err := call(t, n, string(capability.AccountPaste), string(body))
	if code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "account pool") || strings.Contains(err.Error(), token) || strings.Contains(logs.String(), token) {
		t.Fatal("paste without a pool")
	}
}

func TestAccountPasteAntigravityUnsupported(t *testing.T) {
	n, logs := newTestNode(t)
	if _, err := accounts.New(n.cfg).Pool.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	const token = "ag-refresh-unsupported" // alloc: fake test fixture
	body, _ := json.Marshal(map[string]string{"text": `{"type":"antigravity","refresh_token":"` + token + `","email":"a@x.com"}`})
	_, err := call(t, n, string(capability.AccountPaste), string(body))
	if code(err) != protocol.CodeUnsupported || strings.Contains(err.Error(), token) || strings.Contains(logs.String(), token) {
		t.Fatal("unsupported paste")
	}
	doc, _, err := accounts.New(n.cfg).Pool.Load(context.Background())
	if err != nil || len(doc.Live(acctpool.AppAntigravity)) != 0 {
		t.Fatal("pool changed after a failed write")
	}
	sealed, err := os.ReadFile(filepath.Join(n.cfg.Paths.Config, "account-pool.json"))
	if err != nil || strings.Contains(string(sealed), token) {
		t.Fatal("token in the pool file")
	}
}

func TestAccountPasteCodex(t *testing.T) {
	n, logs := newTestNode(t)
	if _, err := accounts.New(n.cfg).Pool.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	home := n.cfg.Codex.Home
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("requires_openai_auth = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(`{"tokens":{"refresh_token":"old","id_token":"a.b.c"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const token = "cx-refresh-pasted" // alloc: fake test fixture
	text := `{"tokens":{"refresh_token":"` + token + `","id_token":"a.b.c"}}`
	body, _ := json.Marshal(map[string]any{"text": text, "restart": false})
	got, err := call(t, n, string(capability.AccountPaste), string(body))
	if err != nil {
		t.Fatal("paste failed")
	}
	res, ok := got.(accounts.PasteResult)
	if !ok || res.App != acctpool.AppCodex || res.Note != "codex-custom-provider" {
		t.Fatal("codex result")
	}
	fi, err := os.Lstat(filepath.Join(home, "auth.json"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatal("auth.json mode")
	}
	backups, _ := os.ReadDir(filepath.Join(n.cfg.Paths.State, "login-backups"))
	found := false
	for _, e := range backups {
		if strings.HasPrefix(e.Name(), "codex-") {
			found = true
		}
	}
	if !found {
		t.Fatal("no backup")
	}
	if strings.Contains(logs.String(), token) {
		t.Fatal("token in the log")
	}
	sealed, _ := os.ReadFile(filepath.Join(n.cfg.Paths.Config, "account-pool.json"))
	if strings.Contains(string(sealed), token) {
		t.Fatal("token in the pool file")
	}
}

func TestAccountPasteCodexWithoutAnAccountWritesNothing(t *testing.T) {
	n, _ := newTestNode(t)
	if _, err := accounts.New(n.cfg).Pool.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	home := n.cfg.Codex.Home
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	before := []byte(`{"tokens":{"refresh_token":"old","id_token":"a.b.c"}}` + "\n")
	if err := os.WriteFile(filepath.Join(home, "auth.json"), before, 0o600); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{"text": `{"auth_mode":"chatgpt"}`})
	if _, err := call(t, n, string(capability.AccountPaste), string(body)); code(err) != protocol.CodeBadRequest {
		t.Fatal("a Codex file with no account in it was accepted")
	}
	after, err := os.ReadFile(filepath.Join(home, "auth.json"))
	if err != nil || string(after) != string(before) {
		t.Fatal("auth.json was replaced by a file with no account in it")
	}
}

func TestAccountPasteTokenAlias(t *testing.T) {
	n, logs := newTestNode(t)
	const token = "ag-refresh-alias" // alloc: fake test fixture
	body, _ := json.Marshal(map[string]string{"text": `{"type":"antigravity","refresh_token":"` + token + `"}`})
	_, err := call(t, n, string(capability.AccountToken), string(body))
	if code(err) != protocol.CodeBadRequest || !strings.Contains(err.Error(), "unrecognized") || strings.Contains(err.Error(), token) || strings.Contains(logs.String(), token) {
		t.Fatal("alias echoed a non-cursor paste")
	}
	jwt := sessionJWT("auth0|user_paste")
	body, _ = json.Marshal(map[string]string{"text": jwt})
	_, err = call(t, n, string(capability.AccountToken), string(body))
	if code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "account pool") || strings.Contains(err.Error(), jwt) || strings.Contains(logs.String(), jwt) {
		t.Fatal("alias echoed a cursor paste")
	}
}

func TestAccountListShape(t *testing.T) {
	n, logs := newTestNode(t)
	s := accounts.New(n.cfg)
	if _, err := s.Pool.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	const leak = "SHOULD-NOT-LEAK"
	_, _, err := s.Pool.Update(context.Background(), func(d *acctpool.Doc) (bool, error) {
		d.Put(acctpool.Entry{
			ID: acctpool.EntryID(acctpool.AppCursor, "auth0|user_1"), App: acctpool.AppCursor,
			Email: "a@x.com", Source: acctpool.SourceCapture,
			Health: &acctpool.Health{Status: "ok", CheckedAt: time.Now().UTC()},
			Secret: json.RawMessage(`{"accessToken":"` + leak + `"}`),
		}, time.Now())
		d.Put(acctpool.Entry{
			ID: acctpool.EntryID(acctpool.AppAntigravity, "a@x.com"), App: acctpool.AppAntigravity,
			Email: "a@x.com", Source: acctpool.SourcePaste,
			Secret: json.RawMessage(`{"refresh_token":"` + leak + `-ag"}`),
		}, time.Now())
		return true, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := call(t, n, string(capability.AccountList), `{}`)
	if err != nil {
		t.Fatal(err)
	}
	view, ok := got.(accounts.View)
	if !ok || !view.Pool || len(view.Apps) != 4 || len(view.Entries) != 2 {
		t.Fatal("list shape")
	}
	for _, name := range []string{acctpool.AppCursor, acctpool.AppKiro, acctpool.AppAntigravity, acctpool.AppCodex} {
		if view.Apps[name].Entries == nil {
			t.Fatal("missing app")
		}
	}
	if view.Apps[acctpool.AppCursor].Entries[0].Health != "ok" {
		t.Fatal("health")
	}
	b, _ := json.Marshal(view)
	if strings.Contains(string(b), leak) || strings.Contains(logs.String(), leak) {
		t.Fatal("secret in the list")
	}
}

func TestPluginAccountAdd(t *testing.T) {
	n, logs := newTestNode(t)
	if _, err := accounts.New(n.cfg).Pool.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	const token = "plugin-refresh-value" // alloc: fake test fixture
	id, email, err := n.pluginAccountAdd(context.Background(), acctpool.AppAntigravity, json.RawMessage(`{"refresh_token":"`+token+`","email":"a@x.com"}`))
	if err != nil || email != "a@x.com" || !strings.HasPrefix(id, "a-") {
		t.Fatal("plugin add")
	}
	b, _ := json.Marshal(map[string]string{"id": id, "email": email})
	if strings.Contains(string(b), token) || strings.Contains(logs.String(), token) {
		t.Fatal("token in the result")
	}
	sealed, _ := os.ReadFile(filepath.Join(n.cfg.Paths.Config, "account-pool.json"))
	if strings.Contains(string(sealed), token) {
		t.Fatal("token in the pool file")
	}
	_, _, err = n.pluginAccountAdd(context.Background(), acctpool.AppAntigravity, json.RawMessage(`{"email":"a@x.com"}`))
	if err == nil || strings.Contains(err.Error(), "a@x.com") {
		t.Fatal("bad payload echoed")
	}
}
