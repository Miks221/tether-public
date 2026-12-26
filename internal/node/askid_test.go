package node

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/dsh"
	"github.com/Miks221/tether-public/internal/kiro"
)

// A card id is what a command line names; one that does not fit the
// pattern gets a stand-in, and the host still gets its own id back.
func TestAskIDSanitize(t *testing.T) {
	for _, id := range []string{"tc-1", "toolu_01ABCdef", "a.b:c-d_e", "0", strings.Repeat("a", 128)} {
		if got := safeAskID(hostDSH, dshSess, id); got != id {
			t.Fatalf("valid id %q became %q", id, got)
		}
	}
	bad := []string{
		"$(touch /tmp/x)", "`id`", "a;b", "a|b", "a&b", "a b", "a'b", `a"b`, "a\nb", "a\tb", `a\b`,
		"a>b", "a<b", "*", "a?", "!1", "~", "#x", "%s", "{a,b}", "[a]", "a=b", "a,b", "a/b", "a+b", "a@b",
		"中文", strings.Repeat("a", 129), "",
	}
	seen := map[string]bool{}
	for _, id := range bad {
		got := safeAskID(hostDSH, dshSess, id)
		if !askIDPattern.MatchString(got) || !strings.HasPrefix(got, "dsh-ask-") {
			t.Fatalf("%q became %q", id, got)
		}
		if again := safeAskID(hostDSH, dshSess, id); id != "" && again != got {
			t.Fatalf("%q is not stable: %q then %q", id, got, again)
		}
		if seen[got] {
			t.Fatalf("%q collides at %q", id, got)
		}
		seen[got] = true
	}
	if safeAskID(hostDSH, dshSess, "a b") == safeAskID(hostDSH, "session-22222222-2222-4222-8222-222222222222", "a b") {
		t.Fatal("the same bad id in two conversations shares a stand-in")
	}

	// Codex: a missing id and one with shell characters
	for _, raw := range []string{`{"command":"ls"}`, `{"command":"ls","itemId":"$(rm -rf ~)"}`, `{"command":"ls","approvalId":"a b"}`} {
		card := codexAskFrom("item/commandExecution/requestApproval", json.RawMessage(raw))
		if !askIDPattern.MatchString(card.ToolCallID) || !strings.HasPrefix(card.ToolCallID, "codex-ask-") {
			t.Fatalf("%s: card id %q", raw, card.ToolCallID)
		}
	}
	a := codexAskFrom("item/commandExecution/requestApproval", json.RawMessage(`{"command":"ls"}`))
	b := codexAskFrom("item/commandExecution/requestApproval", json.RawMessage(`{"command":"ls"}`))
	if a.ToolCallID == b.ToolCallID {
		t.Fatalf("two cards without an id share %q", a.ToolCallID)
	}

	// Kiro: an id outside the pattern is never a card
	params, _ := json.Marshal(map[string]any{"sessionId": kiroSess, "toolCallId": "a;b", "question": "go?"})
	if _, ok := kiro.ParseAsk(kiro.Incoming{Method: "_kiro/userInput", Request: true, Params: params}); ok {
		t.Fatal("Kiro ask with a bad id was read")
	}

	// Cursor bridge: the stand-in is shown, the window's id goes back
	asks := cursorAsksOf([]CursorAsk{{Conversation: "c1", ToolCallID: "call 1|fc", Questions: []AskQuestion{{ID: "q1", Prompt: "go?", Options: []AskOption{{ID: "y", Label: "yes"}}}}}})
	if len(asks) != 1 || !strings.HasPrefix(asks[0].ToolCallID, "cursor-ask-") || asks[0].hostID() != "call 1|fc" {
		t.Fatalf("cursor asks %+v", asks)
	}

	// DSH: event, read and answer
	n, _ := startDSHNode(t, false)
	fb := dialDSH(t, n, dsh.BridgeProtocol)
	waitFor(t, 2*time.Second, func() bool {
		res, err := doCodex(t, n, "dsh.status", map[string]any{})
		return err == nil && strings.Contains(string(res), `"connected":true`)
	})
	sub := n.Hub.Subscribe(64)
	sub.Watch(dshSess, true)
	const raw = "$(touch /tmp/pwned)"
	fb.event(t, map[string]any{"kind": "ask", "id": dshSess, "ask": map[string]any{
		"tool_call_id": raw, "kind": "question", "title": "Pick?", "options": []any{map[string]any{"name": "Red"}},
	}})
	d := nextDSH(t, sub)
	ask, _ := d["ask"].(map[string]any)
	shown, _ := ask["tool_call_id"].(string)
	if shown != safeAskID(hostDSH, dshSess, raw) || strings.Contains(shown, "$") {
		t.Fatalf("dsh ask event %v", d)
	}
	fb.mu.Lock()
	fb.reply = func(op string, args json.RawMessage) (any, string) {
		if op == "read" {
			return map[string]any{"bubbles": []any{}, "generating": false, "asks": []any{map[string]any{"tool_call_id": raw, "kind": "question", "title": "Pick?", "options": []any{}}}}, ""
		}
		return map[string]any{"answered": true}, ""
	}
	fb.mu.Unlock()
	res, err := doCodex(t, n, "dsh.conversation.read", map[string]any{"id": dshSess})
	if err != nil || strings.Contains(string(res), "touch") || !strings.Contains(string(res), shown) {
		t.Fatalf("dsh read %s %v", res, err)
	}
	if _, err := n.dshRespond(context.Background(), Caller{}, json.RawMessage(`{"id":"`+dshSess+`","tool_call_id":"`+shown+`","text":"Red"}`)); err != nil {
		t.Fatal(err)
	}
	if ops := fb.opsJoined(); !strings.Contains(ops, `"tool_call_id":"$(touch /tmp/pwned)"`) {
		t.Fatalf("the bridge did not get its own id back:\n%s", ops)
	}
	fb.event(t, map[string]any{"kind": "ask_cleared", "id": dshSess, "tool_call_id": raw})
	for {
		if d := nextDSH(t, sub); d["ask_cleared"] != nil {
			if d["ask_cleared"] != shown {
				t.Fatalf("clear names %v", d["ask_cleared"])
			}
			break
		}
	}
}
