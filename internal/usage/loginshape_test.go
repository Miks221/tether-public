package usage

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
	_ "github.com/Miks221/tether-public/internal/cursor/adapters/v3_32_24"
)

func TestUsageCursorEncrypted(t *testing.T) {
	a, ok := adapters.For("3.32.25")
	if !ok || a.LoginShape == nil {
		t.Fatal("3.32.25 login shape")
	}
	token := a.LoginShape().EncryptedPrefix + "usage-blob"
	asked := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = true
		http.Error(w, "no", http.StatusUnauthorized)
	}))
	defer srv.Close()
	rep := Cursor{
		BaseURL: srv.URL,
		Token: func(context.Context) (string, string, string) {
			return token, "person@example.com", ""
		},
	}.Fetch(context.Background())
	raw, _ := json.Marshal(rep)
	if asked || strings.Contains(string(raw), "usage-blob") || strings.Contains(string(raw), token) {
		t.Fatal("encrypted token was sent or kept")
	}
	if rep.Error != ErrUnavailable || rep.Reason != ReasonEncrypted {
		t.Fatalf("report error %q reason %q", rep.Error, rep.Reason)
	}
}
