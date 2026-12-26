package main

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/node"
)

func TestClaudeCLI(t *testing.T) {
	server, _, cfg := startCLINode(t, func(cfg *config.Node) { cfg.Claude.Disabled = true })
	sent := make(chan map[string]string, 1)
	server.Handle("claude.conversation.new", func(_ context.Context, _ node.Caller, args json.RawMessage) (any, error) {
		var payload map[string]string
		if err := json.Unmarshal(args, &payload); err != nil {
			return nil, err
		}
		sent <- payload
		return map[string]string{"conversation": "fixture"}, nil
	})
	code, _, stderr := tether(t, "message", "claude", "new", "--config", cfg, "--workspace", "/sample", "--model", "group/luna", "--effort", "high", "--prompt", "-")
	if code != 0 {
		t.Fatal(stderr)
	}
	if got := <-sent; got["text"] != "message" || got["model"] != "group/luna" || got["effort"] != "high" || got["workspace"] != "/sample" {
		t.Fatal("wrong arguments")
	}
	for _, args := range [][]string{{"stop", "--conversation", "one"}, {"answer", "--conversation", "one", "--request", "ask", "--option", "acceptForSession"}, {"new", "--workspace", "/sample", "--prompt", "text", "--permission-mode", "full"}} {
		if code, _, _ := tether(t, "", append([]string{"claude"}, args...)...); code != 2 {
			t.Fatal("unsafe or incomplete command", args)
		}
	}
}
