package web

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestPoolNodes checks store.js's handling of the computers the account
// roster names: added once, pinned to the key given, current kept, only for
// this relay host, and never again once forgotten (until paired again).
func TestPoolNodes(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; the JS storage checks run where it is")
	}
	store, _ := filepath.Abs(filepath.Join("app", "store.js"))
	script := `
import * as store from ` + jsString((&url.URL{Scheme: "file", Path: store}).String()) + `;
const A = "dev_AAAAAAAAAAAAAAAAAAAAAAAA", B = "dev_BBBBBBBBBBBBBBBBBBBBBBBB", C = "dev_CCCCCCCCCCCCCCCCCCCCCCCC";
const state = { device: { id: "dev_DDDDDDDDDDDDDDDDDDDDDDDD", pk: "x" }, nodes: [{ id: A, pub: "ka", name: "a", url: "https://r.example", via: "relay" }], current: A };
const list = [
  { id: A, key: "other", name: "a2", relay: "r.example" },
  { id: B, key: "kb", name: "b", relay: "r.example" },
  { id: C, key: "kc", name: "c", relay: "elsewhere.example" },
  { id: "bad", key: "k", name: "x", relay: "r.example" },
];
const first = store.addPoolNodes(state, list, "r.example", "https://r.example").map((n) => n.id);
const cur1 = state.current;
const again = store.addPoolNodes(state, list, "r.example", "https://r.example").length;
const b = state.nodes.find((n) => n.id === B);
const a = state.nodes.find((n) => n.id === A);
store.removeNode(state, B);
const back = store.addPoolNodes(state, list, "r.example", "https://r.example").length;
store.removeNode(state, A);
const backA = store.addPoolNodes(state, list, "r.example", "https://r.example").length;
const dismissed = [...state.dismissed];
store.addNode(state, { id: A, pub: "ka", name: "a", url: "https://r.example", via: "relay" });
console.log(JSON.stringify({ first, again, current: cur1, b, aPub: a.pub, back: back + backA, dismissed, after: state.dismissed }));
`
	path := filepath.Join(t.TempDir(), "pool.mjs")
	if err := os.WriteFile(path, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var stderr strings.Builder
	cmd := exec.CommandContext(ctx, nodeBin, path)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, stderr.String())
	}
	var got struct {
		First   []string `json:"first"`
		Again   int      `json:"again"`
		Current string   `json:"current"`
		B       struct {
			Pub  string `json:"pub"`
			Via  string `json:"via"`
			Pool bool   `json:"pool"`
			URL  string `json:"url"`
		} `json:"b"`
		APub      string   `json:"aPub"`
		Back      int      `json:"back"`
		Dismissed []string `json:"dismissed"`
		After     []string `json:"after"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if len(got.First) != 1 || got.First[0] != "dev_BBBBBBBBBBBBBBBBBBBBBBBB" {
		t.Fatalf("added %v, want only B", got.First)
	}
	if got.Again != 0 || got.Back != 0 {
		t.Fatalf("added again %d, after forgetting %d", got.Again, got.Back)
	}
	if got.Current != "dev_AAAAAAAAAAAAAAAAAAAAAAAA" {
		t.Fatalf("current %q", got.Current)
	}
	if got.B.Pub != "kb" || got.B.Via != "relay" || !got.B.Pool || got.B.URL != "https://r.example" {
		t.Fatalf("B recorded as %+v", got.B)
	}
	if got.APub != "ka" {
		t.Fatalf("a node already paired took the roster's key: %q", got.APub)
	}
	if len(got.Dismissed) != 2 {
		t.Fatalf("dismissed %v: every forgotten node is remembered, paired by hand or not", got.Dismissed)
	}
	if len(got.After) != 1 || got.After[0] != "dev_BBBBBBBBBBBBBBBBBBBBBBBB" {
		t.Fatalf("after pairing A again, dismissed %v", got.After)
	}
}

func jsString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
