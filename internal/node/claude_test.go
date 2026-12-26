package node

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/claude"
)

func TestClaudeGrantsAndPolicy(t *testing.T) {
	server, _ := newQueueNode(t, testConfig(t))
	if server.executionMode(hostClaude) != "manual" {
		t.Fatal("not manual")
	}
	for _, mode := range []string{"manual", "plan", "acceptEdits", "dontAsk"} {
		raw, _ := json.Marshal(executionChange{Host: hostClaude, Mode: mode})
		if _, err := server.setExecution(t.Context(), Caller{Remote: true}, raw); err == nil {
			t.Fatal("remote changed execution")
		}
		if _, err := server.setExecution(t.Context(), Caller{}, raw); err != nil || server.executionMode(hostClaude) != mode {
			t.Fatalf("%s: %v", mode, err)
		}
	}
	if _, err := server.setExecution(t.Context(), Caller{}, json.RawMessage(`{"host":"claude","mode":"bypassPermissions","confirm":true}`)); err == nil {
		t.Fatal("unsupported mode accepted")
	}
	anyDevice := capability.Device{Grants: []capability.Action{capability.Any}}
	for _, action := range []capability.Action{capability.ClaudeConversationSend, capability.ClaudeConversationNew, capability.ClaudeInteractionRespond, capability.ClaudeInterrupt} {
		if anyDevice.Has(action) || capability.DefaultSet()[action] || !capability.Grantable(action) {
			t.Fatalf("grant %s", action)
		}
	}
	if _, err := server.Do(t.Context(), Caller{Share: "visitor"}, "claude.conversation.new", json.RawMessage(`{}`)); err == nil {
		t.Fatal("guest access")
	}
}

func TestClaudePermissionOnce(t *testing.T) {
	server, _ := newQueueNode(t, testConfig(t))
	event := claude.Event{RequestID: "request", Request: claude.Request{Tool: "Bash", Input: json.RawMessage(`{"command":"pwd"}`)}}
	ask := claudeCard(event)
	if ask == nil || !strings.Contains(ask.card.Detail, "pwd") || len(ask.card.Options) != 2 {
		t.Fatal("approval not shown")
	}
	id, token := uuid4(), uuid4()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	turn := &claudeTurn{id: token, cancel: cancel, ctx: ctx, answers: make(chan claude.Reply, 1), asks: map[string]*claudeAsk{ask.card.ToolCallID: ask}}
	server.claude.mu.Lock()
	server.claude.running[id] = turn
	server.claude.mu.Unlock()
	if _, err := doCodex(t, server, "claude.conversation.interrupt", map[string]string{"id": id, "turn_id": uuid4()}); err == nil || ctx.Err() != nil {
		t.Fatal("stale stop")
	}
	decision := map[string]any{"id": id, "tool_call_id": ask.card.ToolCallID, "option_id": "acceptForSession"}
	if _, err := doCodex(t, server, "claude.interaction.respond", decision); err == nil {
		t.Fatal("session approval")
	}
	decision["option_id"] = "accept"
	decision["updatedInput"] = map[string]string{"command": "changed"}
	if _, err := doCodex(t, server, "claude.interaction.respond", decision); err != nil {
		t.Fatal(err)
	}
	if got := <-turn.answers; got.RequestID != "request" || string(got.Input) != string(event.Request.Input) {
		t.Fatal("untrusted input")
	}
	if _, err := doCodex(t, server, "claude.interaction.respond", decision); err == nil {
		t.Fatal("replay")
	}
	if _, err := doCodex(t, server, "claude.conversation.interrupt", map[string]string{"id": id, "turn_id": token}); err != nil || ctx.Err() == nil {
		t.Fatal("stop")
	}
	event.Request.Input = json.RawMessage(strings.Repeat(" ", maxAskForm) + "{}")
	if claudeCard(event) != nil {
		t.Fatal("oversize card")
	}
}

func TestClaudeAnswers(t *testing.T) {
	event := claude.Event{RequestID: "req", Request: claude.Request{Tool: "AskUserQuestion", Input: json.RawMessage(`{"questions":[{"question":"Which?","multiSelect":true,"options":[{"label":"First"},{"label":"Second"}]},{"question":"Why?","options":[]}]}`)}}
	ask := claudeCard(event)
	if ask == nil || !ask.card.Questions[0].Multi {
		t.Fatal("question lost")
	}
	decision := claudeDecision{Card: ask.card.ToolCallID, Answers: []codexFormAnswer{{IDs: []string{"1", "2"}}, {Text: "custom"}}}
	reply, ok := ask.decide(decision)
	if !ok || !strings.Contains(string(reply.Input), `"Which?":"First, Second"`) || !strings.Contains(string(reply.Input), `"Why?":"custom"`) {
		t.Fatalf("wrong reply %s", reply.Input)
	}
	for _, id := range []string{"1", "3"} {
		decision.Answers[0].IDs = []string{"1", id}
		if _, ok := ask.decide(decision); ok {
			t.Fatal("invalid option accepted")
		}
	}
	decision.Answers = nil
	decision.Dismiss = true
	if reply, ok := ask.decide(decision); !ok || reply.Input != nil {
		t.Fatal("dismiss did not deny")
	}
}
