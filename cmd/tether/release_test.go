package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/update"
)

func TestReleaseKeygenSignAndVersion(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "release.key")
	var out, errb bytes.Buffer
	if code := run([]string{"release", "keygen", "--out", key}, nil, &out, &errb); code != 0 {
		t.Fatalf("keygen %d %s", code, errb.String())
	}
	pub := strings.TrimSpace(out.String())
	if pub == "" || strings.Contains(pub, "PRIVATE") {
		t.Fatalf("public key line %q", pub)
	}
	fi, err := os.Stat(key)
	if err != nil || fi.Mode().Perm()&0o077 != 0 {
		t.Fatalf("key mode %v %v", fi, err)
	}
	errb.Reset()
	if code := run([]string{"release", "keygen", "--out", key}, nil, &bytes.Buffer{}, &errb); code == 0 {
		t.Fatal("keygen overwrote an existing key")
	}
	errb.Reset()
	if code := run([]string{"release", "keygen", "--node", "https://example.com:443", "--out", filepath.Join(dir, "other.key")}, nil, &bytes.Buffer{}, &errb); code == 0 || !strings.Contains(errb.String(), "not accepted") {
		t.Fatalf("remote keygen %d %s", code, errb.String())
	}
	dist := filepath.Join(dir, "dist")
	if err := os.Mkdir(dist, 0o700); err != nil {
		t.Fatal(err)
	}
	name := "tether-" + runtime.GOOS + "-" + runtime.GOARCH
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if err := os.WriteFile(filepath.Join(dist, name), []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errb.Reset()
	if code := run([]string{"release", "sign", "--key", key, "--version", "0.9.0", "--serial", "3", "--dir", dist}, nil, &out, &errb); code != 0 {
		t.Fatalf("sign %d %s", code, errb.String())
	}
	raw, err := os.ReadFile(filepath.Join(dist, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	sig, err := os.ReadFile(filepath.Join(dist, "manifest.json.sig"))
	if err != nil {
		t.Fatal(err)
	}
	update.SetPublisherKeys(pub)
	t.Cleanup(func() { update.SetPublisherKeys(""); update.SetSerial("") })
	m, err := update.Verify(raw, sig, update.PublisherKeys())
	if err != nil || m.Serial != 3 || m.Version != "0.9.0" {
		t.Fatalf("manifest %+v %v", m, err)
	}
	errb.Reset()
	if code := run([]string{"release", "sign", "--relay", "https://example.com", "--key", key, "--version", "0.9.0", "--serial", "4", "--dir", dist}, nil, &bytes.Buffer{}, &errb); code == 0 || !strings.Contains(errb.String(), "not accepted") {
		t.Fatalf("remote sign %d %s", code, errb.String())
	}
	update.SetSerial("12")
	out.Reset()
	if code := run([]string{"version", "--json"}, nil, &out, &errb); code != 0 {
		t.Fatal(errb.String())
	}
	var got struct {
		Version string `json:"version"`
		Serial  int64  `json:"serial"`
	}
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || got.Version == "" || got.Serial != 12 {
		t.Fatalf("version json %s %v", out.Bytes(), err)
	}
	out.Reset()
	if code := run([]string{"version"}, nil, &out, &errb); code != 0 || !strings.HasPrefix(out.String(), "tether ") || !strings.Contains(out.String(), "protocol v") {
		t.Fatalf("version text %q", out.String())
	}
}
