package dsh

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestBridgeColdHistoryAndOpenQuestion(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	dir := t.TempDir()
	for _, name := range []string{"package.json", "index.js"} {
		raw, err := os.ReadFile(filepath.Join("bridge", name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	key := filepath.Join(dir, "bridge.key")
	if err := os.WriteFile(key, []byte("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	conf, err := json.Marshal(map[string]string{
		"url":     "ws://127.0.0.1:9/dsh-bridge",
		"keyFile": key,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tether.json"), append(conf, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	harness, err := filepath.Abs(filepath.Join("testdata", "bridge_harness.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(nodeBin, harness, "selftest", dir).CombinedOutput()
	if err != nil || !bytes.Contains(out, []byte(`"ok":true`)) {
		t.Fatalf("bridge selftest: %v %s", err, out)
	}
}
