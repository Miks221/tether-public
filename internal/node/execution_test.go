package node

import (
	"context"
	"encoding/json"
	"os"
	"testing"
)

func TestExecutionPolicy(t *testing.T) {
	cfg := testConfig(t)
	start := func() *Node {
		server, err := New(cfg, Options{Version: "test"})
		if err != nil {
			t.Fatal(err)
		}
		return server
	}
	server := start()
	if server.executionMode(hostCodex) != "standard" || server.executionMode(hostKiro) != "native" {
		t.Fatal("unsafe default")
	}
	elevated := json.RawMessage(`{"host":"codex","mode":"full","confirm":true}`)
	if _, err := server.Do(context.Background(), Caller{Remote: true, Device: "paired"}, "execution.set", elevated); err == nil {
		t.Fatal("remote writer")
	}
	for _, bad := range []string{`{"host":"codex","mode":"full"}`, `{"host":"unknown","mode":"native"}`, `{"host":"kiro","mode":"full","confirm":true}`} {
		if _, err := call(t, server, "execution.set", bad); err == nil {
			t.Fatal(bad)
		}
	}
	if _, err := call(t, server, "execution.set", `{"host":"codex","mode":"network"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := call(t, server, "execution.set", `{"host":"cursor","mode":"sandbox"}`); err != nil {
		t.Fatal(err)
	}
	server.Close()
	server = start()
	if server.executionMode(hostCodex) != "network" || server.executionMode(hostCursor) != "sandbox" {
		t.Fatal("lost settings")
	}
	server.Close()
	if err := os.WriteFile(server.executionPath(), []byte(`{"codex":"full","kiro":"bad"}`), 0600); err != nil {
		t.Fatal(err)
	}
	server = start()
	defer server.Close()
	if server.executionMode(hostCodex) != "standard" {
		t.Fatal("partially loaded invalid file")
	}
}
