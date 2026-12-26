package node

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/protocol"
)

func TestFSFindNeedsRoots(t *testing.T) {
	n, logs := newTestNode(t)
	for _, c := range []Caller{{}, {Remote: true, Device: "dev_x"}} {
		_, err := n.Do(context.Background(), c, "fs.find", json.RawMessage(`{"pattern":"*.md"}`))
		if code(err) != protocol.CodeUnauthorized {
			t.Fatalf("no roots configured (%+v): %v", c, err)
		}
	}
	if !strings.Contains(logs.String(), "no-roots") {
		t.Fatal("the refusal reason belongs in the local log")
	}
}

func TestFSFindWithinRoots(t *testing.T) {
	cfg := testConfig(t)
	root := filepath.Join(t.TempDir(), "code")
	if err := os.MkdirAll(filepath.Join(root, "proj"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "proj", "README.md"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.FSFind.Roots = []string{root}
	n, err := New(cfg, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	res, err := call(t, n, "fs.find", `{"pattern":"readme.md","limit":5}`)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(res)
	var out struct {
		Paths []string `json:"paths"`
	}
	_ = json.Unmarshal(raw, &out)
	if len(out.Paths) != 1 || out.Paths[0] != filepath.Join(root, "proj", "README.md") {
		t.Fatalf("paths %s", raw)
	}
	if strings.Contains(string(raw), "\"x\"") {
		t.Fatal("only paths are returned")
	}
	res, err = call(t, n, "fs.find", `{"pattern":"../*"}`)
	if raw, _ := json.Marshal(res); err != nil || string(raw) != `{"paths":[]}` {
		t.Fatalf("escape attempt: %s %v", raw, err)
	}
	if _, err := call(t, n, "fs.find", `{"pattern":"["}`); code(err) != protocol.CodeBadRequest {
		t.Fatalf("bad glob: %v", err)
	}
}
