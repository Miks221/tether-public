package agacct

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"
)

// TestPeekOpensTheKeychainOnce: a listing reads the keychain once, keeps a
// refusal, and reads again after a write.
func TestPeekOpensTheKeychainOnce(t *testing.T) {
	forgetPeek()
	t.Cleanup(forgetPeek)
	body := `{"token":{"access_token":"peek-access","refresh_token":"peek-refresh","expiry":"2026-12-01T00:00:00Z"},"id_token_email":"a@b.c"}` // alloc: fake test fixture
	item := valuePrefix + base64.StdEncoding.EncodeToString([]byte(body))
	finds, refuse := 0, false
	keys := Security{Run: func(_ context.Context, _ string, args []string, stdin []byte) ([]byte, error) {
		if len(args) > 0 && args[0] == "find-generic-password" {
			finds++
			if refuse {
				return nil, errors.New("exit status 128")
			}
			return []byte(item + "\n"), nil
		}
		if i := strings.Index(string(stdin), " -w "); i >= 0 {
			item = strings.TrimSpace(string(stdin)[i+4:])
		}
		return nil, nil
	}}
	s := &Store{Codec: keychainCodec{}, Keys: keys, Ctrl: &fakeCtrl{}, RestartOK: true}
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if a, err := s.Peek(ctx); err != nil || a.Email != "a@b.c" {
			t.Fatalf("peek %d: %v", i, err)
		}
	}
	if finds != 1 {
		t.Fatalf("three listings opened the keychain %d times", finds)
	}

	next := Account{Email: "b@b.c", RefreshToken: "other-refresh-value", Expired: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)} // alloc: fake test fixture
	if _, err := s.Write(ctx, next, false); err != nil {
		t.Fatal(err)
	}
	before := finds
	if a, err := s.Peek(ctx); err != nil || a.Email != "b@b.c" {
		t.Fatalf("a listing after a write shows the old sign-in: %v", err)
	}
	if finds != before+1 {
		t.Fatal("a listing after a write did not read the keychain")
	}

	forgetPeek()
	refuse = true
	before = finds
	for i := 0; i < 3; i++ {
		if _, err := s.Peek(ctx); err == nil {
			t.Fatal("a refused read was reported as a sign-in")
		}
	}
	if finds != before+1 {
		t.Fatalf("a refused keychain was asked %d more times", finds-before)
	}
}
