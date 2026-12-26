package kiroacct

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExportsRoundTrip(t *testing.T) {
	r := newRig(t)
	xs := Exports(builderInput(t) + `{"refreshToken":"R-social","provider":"github"}`)
	if len(xs) != 2 || xs[0].Summary.Kind != string(KindBuilderID) || xs[1].Summary.Provider != "Github" {
		t.Fatalf("exports: %+v", xs)
	}
	// an export is input Switch reads back
	back, err := r.s.Parse(string(xs[0].Raw))
	if err != nil || len(back) != 1 || back[0].Email != "new@example.com" {
		t.Fatalf("parse back: %v %+v", err, back)
	}
	if strings.Contains(string(xs[1].Raw), "clientSecret") {
		t.Fatal("a social export carries a client secret")
	}
}

func TestSwitchHandsOverTheRefreshedAccount(t *testing.T) {
	r := newRig(t)
	r.makeCLI(t, nil)
	var got *Export
	_, err := r.s.Switch(context.Background(), Options{Text: builderInput(t), Refreshed: func(x Export) { got = &x }})
	if err != nil || got == nil {
		t.Fatalf("switch: %v", err)
	}
	// the oidc refresh rotated the refresh token: the pool must get the new one
	if !strings.Contains(string(got.Raw), tokRefresh) || got.Summary.Email != "new@example.com" {
		t.Fatalf("refreshed export: %+v", got.Summary)
	}
}

func TestCaptureIDE(t *testing.T) {
	r := newRig(t)
	if _, err := r.s.CaptureIDE(context.Background()); !errors.Is(err, ErrNoIDELogin) {
		t.Fatalf("no login: %v", err)
	}
	r.makeCLI(t, nil)
	if _, err := r.s.Switch(context.Background(), Options{Text: builderInput(t)}); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(filepath.Join(r.s.IDECacheDir, ideTokenName))
	x, err := r.s.CaptureIDE(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(filepath.Join(r.s.IDECacheDir, ideTokenName))
	if string(before) != string(after) {
		t.Fatal("capture changed the desktop's sign-in")
	}
	accts := Accounts(string(x.Raw))
	if len(accts) != 1 || accts[0].Kind != KindBuilderID || accts[0].refreshToken != tokRefresh || accts[0].clientID == "" {
		t.Fatalf("captured: %+v", x.Summary)
	}
}
