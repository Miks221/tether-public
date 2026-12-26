package update

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func serveRelease(t *testing.T, raw, sig []byte) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manifest.json":
			_, _ = w.Write(raw)
		case "/manifest.json.sig":
			_, _ = w.Write(sig)
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestCheckMirrorsThenOrigin(t *testing.T) {
	pub, priv := testKey(t)
	goodRaw, goodSig := signRaw(t, priv, testManifest(8, nil))
	var mirrorHits, originHits atomic.Int32
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mirrorHits.Add(1)
		if r.URL.Path == "/manifest.json.sig" {
			_, _ = w.Write([]byte(base64.StdEncoding.EncodeToString(make([]byte, ed25519.SignatureSize))))
			return
		}
		_, _ = w.Write([]byte(`{"schema":1}`))
	}))
	defer mirror.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originHits.Add(1)
		switch r.URL.Path {
		case "/manifest.json":
			_, _ = w.Write(goodRaw)
		case "/manifest.json.sig":
			_, _ = w.Write(goodSig)
		default:
			http.NotFound(w, r)
		}
	}))
	defer origin.Close()
	out, err := Check(context.Background(), []string{mirror.URL + "/", origin.URL + "/"}, "linux-amd64", 0, []ed25519.PublicKey{pub}, nil)
	if err != nil || !out.OK || out.Manifest.Serial != 8 || out.Base != origin.URL+"/" {
		t.Fatalf("check: %+v %v", out, err)
	}
	if mirrorHits.Load() == 0 || originHits.Load() == 0 {
		t.Fatalf("mirror hits %d origin hits %d", mirrorHits.Load(), originHits.Load())
	}
	if out.Host == "" {
		t.Fatal("no host")
	}
}

func TestCheckKeepsTheHighestVerifiedSerial(t *testing.T) {
	pub, priv := testKey(t)
	lowRaw, lowSig := signRaw(t, priv, testManifest(5, nil))
	highRaw, highSig := signRaw(t, priv, testManifest(8, nil))
	var mirrorHits, originHits atomic.Int32
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mirrorHits.Add(1)
		switch r.URL.Path {
		case "/manifest.json":
			_, _ = w.Write(lowRaw)
		case "/manifest.json.sig":
			_, _ = w.Write(lowSig)
		default:
			http.NotFound(w, r)
		}
	}))
	defer mirror.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originHits.Add(1)
		switch r.URL.Path {
		case "/manifest.json":
			_, _ = w.Write(highRaw)
		case "/manifest.json.sig":
			_, _ = w.Write(highSig)
		default:
			http.NotFound(w, r)
		}
	}))
	defer origin.Close()
	out, err := Check(context.Background(), []string{mirror.URL + "/", origin.URL + "/"}, "linux-amd64", 5, []ed25519.PublicKey{pub}, nil)
	if err != nil || !out.OK || out.Manifest.Serial != 8 || out.Base != origin.URL+"/" {
		t.Fatalf("mirror at the current serial hid the origin: %+v %v", out, err)
	}
	if mirrorHits.Load() == 0 || originHits.Load() == 0 {
		t.Fatalf("mirror hits %d origin hits %d", mirrorHits.Load(), originHits.Load())
	}

	topRaw, topSig := signRaw(t, priv, testManifest(9, nil))
	midRaw, midSig := signRaw(t, priv, testManifest(6, nil))
	mirror2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manifest.json":
			_, _ = w.Write(topRaw)
		case "/manifest.json.sig":
			_, _ = w.Write(topSig)
		default:
			http.NotFound(w, r)
		}
	}))
	defer mirror2.Close()
	origin2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manifest.json":
			_, _ = w.Write(midRaw)
		case "/manifest.json.sig":
			_, _ = w.Write(midSig)
		default:
			http.NotFound(w, r)
		}
	}))
	defer origin2.Close()
	out, err = Check(context.Background(), []string{mirror2.URL + "/", origin2.URL + "/"}, "linux-amd64", 0, []ed25519.PublicKey{pub}, nil)
	if err != nil || !out.OK || out.Manifest.Serial != 9 || out.Base != mirror2.URL+"/" {
		t.Fatalf("highest was not the mirror: %+v %v", out, err)
	}
}

func TestCheckStale(t *testing.T) {
	pub, priv := testKey(t)
	raw, sig := signRaw(t, priv, testManifest(9, nil))
	srv := serveRelease(t, raw, sig)
	defer srv.Close()
	out, err := Check(context.Background(), []string{srv.URL + "/"}, "linux-amd64", 10, []ed25519.PublicKey{pub}, nil)
	if WordOf(err) != "stale" || out.OK || out.Highest != 10 {
		t.Fatalf("stale: %+v %v", out, err)
	}
	path := filepath.Join(t.TempDir(), "update.json")
	if err := Note(path, 10, "t1", ""); err != nil {
		t.Fatal(err)
	}
	if err := Note(path, out.Highest, "t2", "stale"); err != nil {
		t.Fatal(err)
	}
	st, err := Load(path)
	if err != nil || st.HighestSerial != 10 || st.LastError != "stale" {
		t.Fatalf("state %+v %v", st, err)
	}
	if err := Note(path, 4, "t3", ""); err != nil {
		t.Fatal(err)
	}
	st, _ = Load(path)
	if st.HighestSerial != 10 {
		t.Fatalf("serial went backwards: %d", st.HighestSerial)
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm()&0o077 != 0 {
		t.Fatalf("update.json mode %v %v", fi.Mode().Perm(), err)
	}
}

func TestCheckBadSignature(t *testing.T) {
	pub, _ := testKey(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("nope"))
	}))
	defer srv.Close()
	if _, err := Check(context.Background(), []string{srv.URL + "/"}, "linux-amd64", 0, []ed25519.PublicKey{pub}, nil); WordOf(err) != "bad-signature" {
		t.Fatalf("got %v", err)
	}
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer down.Close()
	if _, err := Check(context.Background(), []string{down.URL + "/"}, "linux-amd64", 0, []ed25519.PublicKey{pub}, nil); WordOf(err) != "network" {
		t.Fatalf("down: %v", err)
	}
	if err := ValidBase("http://localhost/releases/"); err == nil {
		t.Fatal("localhost http accepted")
	}
	if err := ValidBase("https://example.com/releases"); err == nil {
		t.Fatal("missing slash accepted")
	}
	if err := ValidBase("http://127.0.0.1:9/releases/"); err != nil {
		t.Fatal(err)
	}
}
