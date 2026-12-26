package agacct

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

type memKeys struct {
	v   []byte
	set int
}

func (m *memKeys) Get(context.Context) ([]byte, error) {
	if m.v == nil {
		return nil, ErrNoLogin
	}
	return append([]byte(nil), m.v...), nil
}

func (m *memKeys) Set(_ context.Context, v []byte) error {
	m.v = append([]byte(nil), v...)
	m.set++
	return nil
}

type fakeCtrl struct {
	on                   bool
	prepared, quit, open int
}

func (f *fakeCtrl) Running(context.Context) (bool, error) { return f.on, nil }
func (f *fakeCtrl) Prepare(context.Context) error         { f.prepared++; return nil }
func (f *fakeCtrl) Quit(context.Context) error            { f.quit++; f.on = false; return nil }
func (f *fakeCtrl) Open(context.Context) error            { f.open++; return nil }

func TestAgacctEncodeRoundTrip(t *testing.T) {
	keys := &memKeys{}
	s := &Store{Codec: UnsupportedCodec{}, Keys: keys, Ctrl: &fakeCtrl{}}
	if _, err := s.Read(context.Background()); !errors.Is(err, ErrUnsupported) || keys.set != 0 {
		t.Fatalf("unsupported read touched the keychain: %v sets %d", err, keys.set)
	}
	if _, err := s.Write(context.Background(), Account{Email: "a@b.c", RefreshToken: "rt"}, false); !errors.Is(err, ErrUnsupported) || keys.set != 0 {
		t.Fatalf("unsupported write touched the keychain: %v sets %d", err, keys.set)
	}

	prevBody := []byte(`{"token":{"access_token":"old-access","token_type":"Bearer","refresh_token":"old-refresh","expiry":"2026-01-01T00:00:00Z","expires_in":3600,"keep":true},"auth_method":"consumer","id_token_email":"old@x.com","writer_id":"writer-kept","extra":{"n":1}}`)
	prev := append([]byte(valuePrefix), []byte(base64.StdEncoding.EncodeToString(prevBody))...)
	exp := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	want := Account{Email: "a@b.c", RefreshToken: "refresh-token-value", AccessToken: "access-token-value", Expired: exp, ExpiresIn: 3600}
	blob, note, err := (keychainCodec{}).Encode(prev, want)
	if err != nil || note != "" {
		t.Fatalf("encode note %q: %v", note, err)
	}
	fields := valueObject(t, blob)
	if fields["auth_method"] != "consumer" || fields["writer_id"] != "writer-kept" || fields["id_token_email"] != "a@b.c" {
		t.Fatal("owned fields were not kept")
	}
	extra, _ := fields["extra"].(map[string]any)
	tok, _ := fields["token"].(map[string]any)
	if extra["n"] != float64(1) || tok["keep"] != true || tok["token_type"] != "Bearer" || tok["refresh_token"] != want.RefreshToken {
		t.Fatal("unknown fields were not kept")
	}
	round, err := (keychainCodec{}).Decode(blob)
	if err != nil || round.Email != want.Email || round.RefreshToken != want.RefreshToken || !round.Expired.Equal(exp) {
		t.Fatal("decode mismatch")
	}

	clock := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	ctrl := &fakeCtrl{}
	s = &Store{
		Codec: keychainCodec{}, Keys: keys, Ctrl: ctrl, RestartOK: true,
		BackupDir: t.TempDir(),
		Now: func() time.Time {
			clock = clock.Add(time.Second)
			return clock
		},
	}
	note, err = s.Write(context.Background(), want, false)
	if err != nil || note != noteFresh {
		t.Fatalf("write note %q: %v", note, err)
	}
	got, err := s.Read(context.Background())
	if err != nil || got.Email != want.Email || got.RefreshToken != want.RefreshToken || got.AccessToken != want.AccessToken || !got.Expired.Equal(exp) {
		t.Fatal("round trip mismatch")
	}

	freshKeys := &memKeys{}
	fresh := &Store{Codec: keychainCodec{}, Keys: freshKeys, Ctrl: &fakeCtrl{}, RestartOK: true}
	note, err = fresh.Write(context.Background(), want, false)
	if err != nil || note != noteFresh {
		t.Fatalf("fresh note %q: %v", note, err)
	}
	freshFields := valueObject(t, freshKeys.v)
	if freshFields["auth_method"] != "consumer" || freshFields["writer_id"] != "" {
		t.Fatal("a fresh item did not start from consumer and an empty writer")
	}

	ctrl.on = true
	if _, err := s.Write(context.Background(), want, false); !errors.Is(err, ErrRunning) || keys.set != 1 {
		t.Fatalf("running without restart: %v sets %d", err, keys.set)
	}
	if _, err := s.Write(context.Background(), Account{Email: "b@b.c", RefreshToken: "other-token-value", Expired: exp}, true); err != nil {
		t.Fatal(err)
	}
	if ctrl.quit != 1 || ctrl.open != 1 {
		t.Fatalf("restart: quit %d open %d", ctrl.quit, ctrl.open)
	}
	got, err = s.Read(context.Background())
	if err != nil || got.Email != "b@b.c" {
		t.Fatal("after restart mismatch")
	}
	entries, _ := os.ReadDir(s.BackupDir)
	if len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), "antigravity-") {
		t.Fatalf("backups: %d", len(entries))
	}

	for _, goos := range []string{"linux", "windows"} {
		blocked := &fakeCtrl{on: true}
		refused := &Store{Codec: keychainCodec{}, Keys: keychainFor(goos), Ctrl: blocked, RestartOK: true}
		if _, err := refused.Write(context.Background(), want, true); !errors.Is(err, ErrUnsupported) || blocked.quit != 0 || blocked.open != 0 {
			t.Fatalf("%s: %v quit %d", goos, err, blocked.quit)
		}
	}

	const secret = "refresh-token-value" // alloc: fake test fixture
	blob, _, err = (keychainCodec{}).Encode(nil, Account{RefreshToken: secret, Email: "a@x.com", Expired: exp})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := shellWord(blob); err != nil {
		t.Fatal("encoded value is not one shell word")
	}
	var args []string
	var stdin []byte
	sec := Security{Run: func(_ context.Context, name string, a []string, in []byte) ([]byte, error) {
		args = append([]string(nil), a...)
		stdin = append([]byte(nil), in...)
		return nil, nil
	}}
	if err := sec.Set(context.Background(), blob); err != nil {
		t.Fatal(err)
	}
	if argvHas(args, secret) || argvHas(args, string(blob)) {
		t.Fatal("argv contains the value")
	}
	if !bytes.Contains(stdin, blob) {
		t.Fatal("stdin did not carry the value")
	}
}

func TestAgacctNoArgv(t *testing.T) {
	const secret = "super-secret-token-value" // alloc: fake test fixture
	var args []string
	var stdin []byte
	sec := Security{Run: func(_ context.Context, name string, a []string, in []byte) ([]byte, error) {
		if name != "/usr/bin/security" {
			t.Fatalf("command %s", name)
		}
		args = append([]string(nil), a...)
		stdin = append([]byte(nil), in...)
		if len(a) == 1 && a[0] == "-i" {
			return nil, nil
		}
		return []byte(secret + "\n"), nil
	}}
	if err := sec.Set(context.Background(), []byte(secret)); err != nil {
		t.Fatal(err)
	}
	if argvHas(args, secret) {
		t.Fatal("argv contains the secret")
	}
	if !bytes.Contains(stdin, []byte(secret)) || !bytes.Contains(stdin, []byte("-s "+service)) || !bytes.Contains(stdin, []byte("-a "+account)) {
		t.Fatal("stdin did not carry the value")
	}
	out, err := sec.Get(context.Background())
	if err != nil || string(out) != secret {
		t.Fatal("get mismatch")
	}
	if argvHas(args, secret) {
		t.Fatal("get argv contains the secret")
	}
	joined := strings.Join(args, "\x00")
	if strings.Contains(joined, secret) {
		t.Fatal("joined argv contains the secret")
	}
}

func valueObject(t *testing.T, item []byte) map[string]any {
	t.Helper()
	raw, err := unwrap(item)
	if err != nil {
		t.Fatal("value is not the known encoding")
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		t.Fatal("value is not json")
	}
	return m
}
