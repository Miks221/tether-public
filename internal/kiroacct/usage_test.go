package kiroacct

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParseUsageLimitsLenient(t *testing.T) {
	raw := []byte(`{
		"userInfo": {"email": "person@example.com"},
		"subscriptionInfo": {"type": "PRO", "subscriptionTitle": "Pro"},
		"usageBreakdownList": [{
			"currentUsage": "5",
			"usageLimit": 100,
			"nextDateReset": 1767225600,
			"freeTrialInfo": {"freeTrialStatus": "ACTIVE", "currentUsage": 1, "usageLimit": "50"},
			"bonuses": [
				{"currentUsage": 2, "usageLimit": 10, "expiresAt": "2026-12-01T00:00:00Z"},
				{"currentUsage": "3", "usageLimit": "5", "expiresAtMs": "1768000000000"}
			]
		}]
	}`)
	snap := ParseUsageLimits(raw)
	if !snap.HasBase || snap.BaseUsed != 5 || snap.BaseLimit != 100 || snap.Plan != "Pro" || snap.Email != "person@example.com" {
		t.Fatalf("base %+v", snap)
	}
	if snap.BaseReset.Unix() != 1767225600 {
		t.Fatalf("reset %s", snap.BaseReset)
	}
	if !snap.HasTrial || snap.TrialUsed != 1 || snap.TrialLimit != 50 {
		t.Fatalf("trial %+v", snap)
	}
	if !snap.HasBonus || snap.BonusUsed != 5 || snap.BonusLimit != 15 {
		t.Fatalf("bonus %+v", snap)
	}
	if snap.BonusReset.IsZero() || !snap.BonusReset.Before(time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("bonus reset %s", snap.BonusReset)
	}
	expired := ParseUsageLimits([]byte(`{"usageBreakdownList":[{"freeTrialInfo":{"status":"EXPIRED","currentUsage":1,"usageLimit":2}}]}`))
	if expired.HasTrial || expired.HasBase {
		t.Fatalf("expired trial should be omitted: %+v", expired)
	}
}

func TestCurrentUsageDoesNotWrite(t *testing.T) {
	dir := t.TempDir()
	var refreshHits int
	mux := http.NewServeMux()
	mux.HandleFunc("/refreshToken", func(w http.ResponseWriter, _ *http.Request) {
		refreshHits++
		w.WriteHeader(http.StatusInternalServerError)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" || r.Header.Get("X-Amz-Target") != "AmazonCodeWhispererService.GetUsageLimits" {
			http.Error(w, "no", http.StatusBadRequest)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"userInfo":           map[string]any{"email": "new@example.com"},
			"subscriptionInfo":   map[string]any{"subscriptionTitle": "Pro"},
			"usageBreakdownList": []map[string]any{{"currentUsage": 5.0, "usageLimit": 100.0}},
		})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	s := &Stores{
		IDECacheDir: filepath.Join(dir, "cache"),
		now:         func() time.Time { return fixedNow },
		http:        srv.Client(),
		ep: endpoints{
			oidc:   func(string) string { return srv.URL + "/token" },
			social: srv.URL + "/refreshToken",
			q:      func(string) string { return srv.URL + "/" },
		},
	}
	if err := os.MkdirAll(s.IDECacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.IDECacheDir, ideTokenName)
	fresh := []byte(`{"accessToken":"ACCESS-LIVE","refreshToken":"REFRESH-LIVE","expiresAt":"2026-12-01T00:00:00Z","authMethod":"social","provider":"Github","profileArn":"arn:aws:codewhisperer::social"}`)
	if err := os.WriteFile(path, fresh, 0o600); err != nil {
		t.Fatal(err)
	}
	snap, err := s.CurrentUsage(context.Background())
	if err != nil || !snap.HasBase || snap.BaseUsed != 5 || snap.BaseLimit != 100 || snap.Plan != "Pro" {
		t.Fatalf("live token: %v %+v", err, snap)
	}
	if refreshHits != 0 {
		t.Fatalf("a live token refreshed %d times", refreshHits)
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, fresh) {
		t.Fatal("live token file changed")
	}

	expired := []byte(`{"accessToken":"ACCESS-OLD","refreshToken":"REFRESH-OLD","expiresAt":"2020-01-01T00:00:00Z","authMethod":"social","provider":"Github","profileArn":"arn:aws:codewhisperer::social"}`)
	if err := os.WriteFile(path, expired, 0o600); err != nil {
		t.Fatal(err)
	}
	// expired: not refreshed (a rotated refresh token not written back would log Kiro desktop out)
	mux2 := http.NewServeMux()
	var hits int
	mux2.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { hits++ })
	srv2 := httptest.NewServer(mux2)
	t.Cleanup(srv2.Close)
	s.http = srv2.Client()
	s.ep.social = srv2.URL + "/refreshToken"
	s.ep.q = func(string) string { return srv2.URL + "/" }
	before, _ := os.ReadFile(path)
	if _, err = s.CurrentUsage(context.Background()); !errors.Is(err, ErrAccessExpired) {
		t.Fatalf("expired token: %v, want ErrAccessExpired", err)
	}
	if hits != 0 {
		t.Fatalf("an expired token made %d requests", hits)
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(before, after) {
		t.Fatal("the token file changed")
	}
}
