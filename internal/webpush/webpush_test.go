package webpush

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestInitKeepsKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vapid.json")
	if _, err := LoadKeys(path); err != ErrNoKeys {
		t.Fatalf("missing keys: %v", err)
	}
	k, created, err := Init(path)
	if err != nil || !created || k.Public == "" || k.Private == "" {
		t.Fatalf("init: %+v %v %v", k, created, err)
	}
	if runtime.GOOS != "windows" {
		if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
			t.Fatalf("mode %v", info.Mode())
		}
	}
	again, created, err := Init(path)
	if err != nil || created || again != k {
		t.Fatalf("second init must keep the pair: %v %v", created, err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadKeys(path); err == nil {
			t.Fatal("a key pair others can read must be refused")
		}
	}
}

func keys(t *testing.T) (string, string) {
	t.Helper()
	priv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	auth := make([]byte, 16)
	_, _ = rand.Read(auth)
	return base64.RawURLEncoding.EncodeToString(priv.PublicKey().Bytes()), base64.RawURLEncoding.EncodeToString(auth)
}

// A subscription turns off kinds in Kinds order; a store written before
// them loads with nothing muted.
func TestSubscriptionMute(t *testing.T) {
	if got, err := NormMute([]string{KindAsk, KindDone, KindAsk}); err != nil || strings.Join(got, ",") != "done,ask" {
		t.Fatalf("norm: %v %v", got, err)
	}
	if got, err := NormMute([]string{KindNotice, KindAsk, KindDone, KindNotice}); err != nil || strings.Join(got, ",") != "done,ask,notice" {
		t.Fatalf("notice: %v %v", got, err)
	}
	many := make([]string, len(Kinds)*2+1)
	for i := range many {
		many[i] = KindDone
	}
	for _, bad := range [][]string{{"confirm"}, {""}, {"done", "x"}, many} {
		if _, err := NormMute(bad); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
	p, a := keys(t)
	sub := Subscription{Device: "d1", Endpoint: "https://web.push.apple.com/x", P256dh: p, Auth: a, Mute: []string{KindDone}}
	if err := Check(sub); err != nil || !sub.Muted(KindDone) || sub.Muted(KindError) {
		t.Fatalf("check %v", err)
	}
	sub.Mute = []string{KindNotice}
	if err := Check(sub); err != nil || !sub.Muted(KindNotice) || sub.Muted(KindDone) {
		t.Fatalf("notice mute: %v", err)
	}
	for _, mute := range [][]string{{"done", "done"}, {"ask", "done"}, {"settled"}} {
		sub.Mute = mute
		if Check(sub) == nil {
			t.Fatalf("check took %q", mute)
		}
	}
	path := filepath.Join(t.TempDir(), "push.json")
	old := `[{"device":"d1","endpoint":"https://web.push.apple.com/x","p256dh":"` + p + `","auth":"` + a + `","added":1}]`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := OpenSubs(path)
	if err != nil || len(s.All()) != 1 || s.All()[0].Muted(KindDone) || Check(s.All()[0]) != nil {
		t.Fatalf("old store: %+v %v", s, err)
	}
}

func TestCheckEndpoint(t *testing.T) {
	good := []string{
		"https://web.push.apple.com/QGx...",
		"https://fcm.googleapis.com/fcm/send/abc",
		"https://updates.push.services.mozilla.com/wpush/v2/x",
		"https://wns2-par02p.notify.windows.com/w/?token=x",
	}
	for _, u := range good {
		if err := CheckEndpoint(u); err != nil {
			t.Errorf("%s: %v", u, err)
		}
	}
	bad := []string{
		"http://web.push.apple.com/x",
		"https://web.push.apple.com:8443/x",
		"https://user@web.push.apple.com/x",
		"https://evilpush.apple.com.example.org/x",
		"https://notpush.apple.com.evil/x",
		"https://127.0.0.1/x",
		"https://internal.example/x",
		"https://fakepush.apple.com/x",
	}
	for _, u := range bad {
		if err := CheckEndpoint(u); err == nil {
			t.Errorf("%s accepted", u)
		}
	}
}

func TestSubs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "push.json")
	s, err := OpenSubs(path)
	if err != nil {
		t.Fatal(err)
	}
	p, a := keys(t)
	if err := s.Add(Subscription{Device: "d1", Endpoint: "https://web.push.apple.com/1", P256dh: p, Auth: a, Added: 1}); err != nil {
		t.Fatal(err)
	}
	if err := s.Add(Subscription{Device: "d1", Endpoint: "https://web.push.apple.com/1", P256dh: p, Auth: a, Added: 2}); err != nil {
		t.Fatal(err)
	}
	if got := s.All(); len(got) != 1 || got[0].Added != 2 {
		t.Fatalf("same endpoint replaces: %+v", got)
	}
	for i := 3; i < 9; i++ {
		if err := s.Add(Subscription{Device: "d1", Endpoint: "https://web.push.apple.com/" + string(rune('a'+i)), P256dh: p, Auth: a, Added: int64(i)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Add(Subscription{Device: "d2", Endpoint: "https://fcm.googleapis.com/x", P256dh: p, Auth: a, Added: 1}); err != nil {
		t.Fatal(err)
	}
	if n := len(s.All()); n != MaxPerDevice+1 {
		t.Fatalf("per-device cap: %d", n)
	}
	if err := s.Add(Subscription{Device: "d3", Endpoint: "https://web.push.apple.com/z", P256dh: "short", Auth: a}); err == nil {
		t.Fatal("bad key accepted")
	}
	if err := s.Remove("d1", ""); err != nil {
		t.Fatal(err)
	}
	again, err := OpenSubs(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := again.All(); len(got) != 1 || got[0].Device != "d2" {
		t.Fatalf("remove device persisted: %+v", got)
	}
	if err := again.RemoveEndpoint("https://fcm.googleapis.com/x"); err != nil || len(again.All()) != 0 {
		t.Fatalf("remove endpoint: %v", err)
	}
}

func TestSendCarriesNoPlaintext(t *testing.T) {
	var gotBody []byte
	var gotHeader http.Header
	status := http.StatusCreated
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Clone()
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(status)
	}))
	defer srv.Close()
	k, _, err := Init(filepath.Join(t.TempDir(), "vapid.json"))
	if err != nil {
		t.Fatal(err)
	}
	p, a := keys(t)
	sender := Sender{Keys: k, Subject: "https://tether.example", Client: srv.Client()}
	sub := Subscription{Device: "d1", Endpoint: srv.URL + "/push", P256dh: p, Auth: a}
	code, err := sender.Send(context.Background(), sub, Message{Type: "confirm", ID: "dingduty:a1:1", Pending: 1})
	if err != nil || code != http.StatusCreated {
		t.Fatalf("send: %d %v", code, err)
	}
	if bytes.Contains(gotBody, []byte("dingduty")) {
		t.Fatal("payload must be encrypted")
	}
	if !strings.HasPrefix(gotHeader.Get("Authorization"), "vapid t=") || len(gotHeader.Get("Topic")) != 32 || gotHeader.Get("Urgency") != "high" {
		t.Fatalf("headers: %v", gotHeader)
	}
	status = http.StatusGone
	code, err = sender.Send(context.Background(), sub, Message{Type: "settled", ID: "dingduty:a1:1", State: "approved"})
	if err == nil || !Gone(code) {
		t.Fatalf("gone: %d %v", code, err)
	}
}
