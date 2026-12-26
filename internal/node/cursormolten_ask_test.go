package node

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/cursor/adapters"
	moltenspec "github.com/Miks221/tether-public/internal/cursor/adapters/v3_32_24/molten"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc/rpctest"
	"github.com/Miks221/tether-public/internal/protocol"
)

// MCP auth, connect-scm and create-plan snapshots are not captured yet.
// Their fixtures are synthetic stand-ins (待实测). Exec approval,
// switch-mode and the question query use the measured shape.

const (
	secretCmd   = "SECRET_CMD_XYZ"
	moltenLocal = "请在电脑上处理"
	moltenPlan  = "打开电脑上 Cursor 的 Agents 窗口后会自动处理"
	moltenSnap  = "有待答交互，请在电脑上处理"
	shellHead   = "Shell 命令待批准"
)

type snapHold struct {
	mu    sync.Mutex
	items []any
	empty bool
}

func (h *snapHold) set(items ...any) {
	h.mu.Lock()
	h.items = append([]any(nil), items...)
	h.empty = false
	h.mu.Unlock()
}

func (h *snapHold) clear() {
	h.mu.Lock()
	h.items = nil
	h.empty = true
	h.mu.Unlock()
}

func (h *snapHold) install(d *rpctest.Daemon) {
	d.On(rpc.WatchSessionInteractions(), func(rpctest.Call) rpctest.Reply {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.empty {
			return rpctest.Reply{Body: map[string]any{}}
		}
		return rpctest.Reply{Body: map[string]any{
			"snapshot": map[string]any{"interactions": append([]any(nil), h.items...)},
		}}
	})
}

func awaiting(d *rpctest.Daemon) {
	s := moltenspec.Spec()
	onSessions(d, daemonRow("mol1", s.Enums.SessionAwaitingInput, s.List.RunningTurn, "turn-9"))
}

func running(d *rpctest.Daemon) {
	s := moltenspec.Spec()
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-9"))
}

func show(t *testing.T, f *moltenFixture, d *rpctest.Daemon, h *snapHold, items ...any) {
	t.Helper()
	h.set(items...)
	h.install(d)
	awaiting(d)
	f.step()
}

func onStatus(d *rpctest.Daemon, status string) {
	d.On(rpc.RespondToInteraction(), func(rpctest.Call) rpctest.Reply {
		if status == "success-body" {
			return rpctest.Reply{Body: map[string]any{"success": true}}
		}
		if status == "" {
			return rpctest.Reply{Body: map[string]any{}}
		}
		return rpctest.Reply{Body: map[string]any{"status": status}}
	})
}

func pageMap(t *testing.T, n *Node) (map[string]any, string) {
	t.Helper()
	p := readPage(t, n, "mol1")
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		t.Fatal("page")
	}
	return m, string(raw)
}

func asMaps(t *testing.T, v any) []map[string]any {
	t.Helper()
	raw, _ := json.Marshal(v)
	var out []map[string]any
	if json.Unmarshal(raw, &out) != nil {
		t.Fatalf("not a list: %s", raw)
	}
	return out
}

func mustInteractions(t *testing.T, n *Node) ([]map[string]any, string) {
	t.Helper()
	m, raw := pageMap(t, n)
	v, ok := m["interactions"]
	if !ok {
		t.Fatal("no interactions")
	}
	return asMaps(t, v), raw
}

func asksOf(t *testing.T, n *Node) []map[string]any {
	t.Helper()
	m, _ := pageMap(t, n)
	v, ok := m["asks"]
	if !ok {
		return nil
	}
	return asMaps(t, v)
}

func fieldMap(t *testing.T, card map[string]any) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for _, f := range asMaps(t, card["fields"]) {
		label, _ := f["label"].(string)
		out[label] = f
	}
	return out
}

func actionsOf(card map[string]any) []string {
	raw, _ := json.Marshal(card["actions"])
	var out []string
	_ = json.Unmarshal(raw, &out)
	return out
}

func hasAction(card map[string]any, want string) bool {
	for _, a := range actionsOf(card) {
		if a == want {
			return true
		}
	}
	return false
}

func interact(n *Node, card, decision string, content any) (any, error) {
	body := map[string]any{"id": "mol1", "card": card, "decision": decision}
	if content != nil {
		body["content"] = content
	}
	raw, _ := json.Marshal(body)
	return n.Do(context.Background(), Caller{}, "cursor.interaction.respond", raw)
}

func shellItem(id, cmd string, shellExtra map[string]any) map[string]any {
	shell := map[string]any{
		"command":            cmd,
		"workingDirectory":   "/tmp/work",
		"timeout":            30000,
		"reason":             "need network",
		"isSandboxEnabled":   false,
		"isSandboxAvailable": true,
		"canAllowlist":       true,
		"notAllowedCommands": []any{"rm -rf /"},
	}
	for k, v := range shellExtra {
		shell[k] = v
	}
	return map[string]any{
		"interactionId": id,
		"turnId":        "turn-9",
		"execApproval": map[string]any{
			"operation": map[string]any{
				"type":  "AGENT_HOST_APPROVAL_OPERATION_TYPE_SHELL",
				"shell": shell,
			},
		},
	}
}

func execItem(id, op, branch string, detail map[string]any) map[string]any {
	return map[string]any{
		"interactionId": id,
		"turnId":        "turn-9",
		"execApproval": map[string]any{
			"operation": map[string]any{"type": op, branch: detail},
		},
	}
}

func queryItem(id, key string, body map[string]any) map[string]any {
	return map[string]any{
		"interactionId": id,
		"turnId":        "turn-9",
		"interactionQuery": map[string]any{
			key: body,
		},
	}
}

// askItem is a question in the captured shape: the question sits under
// args, next to the tool call id.
func askItem(id string, args map[string]any) map[string]any {
	return queryItem(id, "askQuestionInteractionQuery", map[string]any{
		"args": args, "toolCallId": "call-" + id,
	})
}

func cardByKind(t *testing.T, cards []map[string]any, kind string) map[string]any {
	t.Helper()
	for _, c := range cards {
		if c["kind"] == kind {
			return c
		}
	}
	t.Fatalf("no %s card in %d", kind, len(cards))
	return nil
}

func assertLocalOnly(t *testing.T, card map[string]any) {
	t.Helper()
	if card["local_only"] != true {
		t.Fatalf("not local_only: %#v", card)
	}
	raw, _ := json.Marshal(card)
	if !strings.Contains(string(raw), moltenLocal) {
		t.Fatalf("phrase missing: %s", raw)
	}
	if hasAction(card, "approve") || hasAction(card, "reject") || hasAction(card, "accept") {
		t.Fatalf("local_only still has actions: %#v", card["actions"])
	}
}

// assertGone: an answer to a card the computer no longer waits on is told
// it was settled there, not refused.
func assertGone(t *testing.T, res any, err error) {
	t.Helper()
	m, _ := res.(map[string]any)
	if err != nil || m["resolved"] != true || m["answered"] != false {
		t.Fatalf("got %#v %v, want resolved", res, err)
	}
}

func respondCalls(d *rpctest.Daemon) int {
	return len(d.CallsTo(rpc.RespondToInteraction()))
}

func answerBody(t *testing.T, d *rpctest.Daemon) map[string]any {
	t.Helper()
	calls := d.CallsTo(rpc.RespondToInteraction())
	if len(calls) == 0 {
		t.Fatal("daemon got no answer")
	}
	return decodeBody(t, calls[len(calls)-1].Body)
}

func assertTarget(t *testing.T, body map[string]any, interactionID string) {
	t.Helper()
	if body["sessionId"] != "mol1" || body["interactionId"] != interactionID {
		t.Fatalf("target %#v", body)
	}
	if _, ok := body["success"]; ok {
		t.Fatal("answer used a success body")
	}
	if _, ok := body["allowlistEntries"]; ok {
		t.Fatal("answer carried allowlistEntries")
	}
}

// capturedAsk is a question frame Cursor 3.32.25 sent, ids shortened.
const capturedAsk = `{"interactionId":"a3f7eb4e-dba3:0","turnId":"turn-9","interactionQuery":{"askQuestionInteractionQuery":{"args":{"title":"Preference","questions":[{"id":"choice","prompt":"Which do you prefer?","options":[{"id":"A","label":"option A"},{"id":"B","label":"option B"}]}]},"toolCallId":"call-5923d3b3-composer_call_pZ0z5oko\nfc_029a8d5b_0"}}}`

func TestMoltenAskCapturedShape(t *testing.T) {
	t.Run("answer", func(t *testing.T) {
		var item map[string]any
		if err := json.Unmarshal([]byte(capturedAsk), &item); err != nil {
			t.Fatal(err)
		}
		f, d := moltenReady(t)
		h := &snapHold{}
		show(t, f, d, h, item)
		asks := asksOf(t, f.n)
		if len(asks) != 1 || asks[0]["title"] != "Preference" {
			t.Fatalf("asks %#v", asks)
		}
		if _, raw := pageMap(t, f.n); strings.Contains(raw, moltenLocal) {
			t.Fatalf("the question was closed to the phone: %s", raw)
		}
		card, _ := asks[0]["tool_call_id"].(string)
		onStatus(d, moltenspec.Spec().Enums.InteractionAccepted)
		if _, err := call(t, f.n, "cursor.ask.respond", `{"id":"mol1","tool_call_id":"`+card+`","answers":{"choice":["B"]},"other":{"choice":"either"}}`); err != nil {
			t.Fatal(err)
		}
		body := answerBody(t, d)
		assertTarget(t, body, "a3f7eb4e-dba3:0")
		raw, _ := json.Marshal(body["interactionResponse"])
		if want := `{"askQuestionInteractionResponse":{"result":{"success":{"answers":[{"freeformText":"either","questionId":"choice","selectedOptionIds":["B"]}]}}}}`; string(raw) != want {
			t.Fatalf("answer %s, want %s", raw, want)
		}
	})
	t.Run("markdown prompt", func(t *testing.T) {
		f, d := moltenReady(t)
		h := &snapHold{}
		show(t, f, d, h, askItem("ask-md", map[string]any{
			"runAsync": false,
			"questions": []any{map[string]any{
				"id": "q1", "promptMarkdown": "Pick **one**", "allowMultiple": true,
				"options": []any{map[string]any{"id": "a", "label": "Alpha"}, map[string]any{"id": "b", "label": "Beta"}},
			}},
		}))
		asks := asksOf(t, f.n)
		if len(asks) != 1 {
			t.Fatal("ask missing")
		}
		qs := asMaps(t, asks[0]["questions"])
		if qs[0]["prompt"] != "Pick **one**" || qs[0]["allow_multiple"] != true {
			t.Fatalf("question %#v", qs[0])
		}
	})
	t.Run("flat shape closes", func(t *testing.T) {
		f, d := moltenReady(t)
		h := &snapHold{}
		show(t, f, d, h, queryItem("ask-flat", "askQuestionInteractionQuery", map[string]any{
			"title": "Pick one",
			"questions": []any{map[string]any{
				"id": "q1", "prompt": "Which?", "options": []any{map[string]any{"id": "a", "label": "Alpha"}},
			}},
		}))
		if len(asksOf(t, f.n)) != 0 {
			t.Fatal("an unknown question shape became answerable")
		}
		cards, _ := mustInteractions(t, f.n)
		assertLocalOnly(t, cards[0])
	})
}

// numberedItem is a query from the second of a run on: the daemon numbers
// it next to its branch, and the answer must carry that number back.
func numberedItem(item map[string]any, id any) map[string]any {
	item["interactionQuery"].(map[string]any)["id"] = id
	return item
}

func TestMoltenQueryNumber(t *testing.T) {
	t.Run("question", func(t *testing.T) {
		f, d := moltenReady(t)
		h := &snapHold{}
		show(t, f, d, h, numberedItem(askItem("ask-n", map[string]any{
			"title": "Second",
			"questions": []any{map[string]any{
				"id": "q1", "prompt": "Which?", "options": []any{map[string]any{"id": "a", "label": "Alpha"}},
			}},
		}), 2))
		asks := asksOf(t, f.n)
		if len(asks) != 1 {
			cards, raw := mustInteractions(t, f.n)
			t.Fatalf("a numbered question is not answerable: %v %s", cards, raw)
		}
		onStatus(d, moltenspec.Spec().Enums.InteractionAccepted)
		card, _ := asks[0]["tool_call_id"].(string)
		if _, err := call(t, f.n, "cursor.ask.respond", `{"id":"mol1","tool_call_id":"`+card+`","answers":{"q1":["a"]}}`); err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(answerBody(t, d)["interactionResponse"])
		if want := `{"askQuestionInteractionResponse":{"result":{"success":{"answers":[{"questionId":"q1","selectedOptionIds":["a"]}]}}},"id":2}`; string(raw) != want {
			t.Fatalf("answer %s, want %s", raw, want)
		}
	})
	t.Run("approval", func(t *testing.T) {
		f, d := moltenReady(t)
		h := &snapHold{}
		show(t, f, d, h, numberedItem(queryItem("search-n", "webSearchRequestQuery", map[string]any{"query": "tether"}), 3))
		cards, _ := mustInteractions(t, f.n)
		if !hasAction(cards[0], "approve") {
			t.Fatalf("a numbered approval is not answerable: %v", cards[0])
		}
		onStatus(d, moltenspec.Spec().Enums.InteractionAccepted)
		if _, err := interact(f.n, cards[0]["card"].(string), "approve", nil); err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(answerBody(t, d)["interactionResponse"])
		if want := `{"id":3,"webSearchRequestResponse":{"approved":{}}}`; string(raw) != want {
			t.Fatalf("answer %s, want %s", raw, want)
		}
	})
	t.Run("zero is left out", func(t *testing.T) {
		f, d := moltenReady(t)
		h := &snapHold{}
		show(t, f, d, h, numberedItem(queryItem("search-0", "webSearchRequestQuery", map[string]any{"query": "tether"}), 0))
		cards, _ := mustInteractions(t, f.n)
		onStatus(d, moltenspec.Spec().Enums.InteractionAccepted)
		if _, err := interact(f.n, cards[0]["card"].(string), "approve", nil); err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(answerBody(t, d)["interactionResponse"])
		if want := `{"webSearchRequestResponse":{"approved":{}}}`; string(raw) != want {
			t.Fatalf("answer %s, want %s", raw, want)
		}
	})
	for _, bad := range []any{"2", -1, 2.5, 4294967296, nil, map[string]any{}} {
		t.Run(fmt.Sprintf("bad %v", bad), func(t *testing.T) {
			f, d := moltenReady(t)
			h := &snapHold{}
			show(t, f, d, h, numberedItem(queryItem("search-bad", "webSearchRequestQuery", map[string]any{"query": "tether"}), bad))
			cards, _ := mustInteractions(t, f.n)
			assertLocalOnly(t, cards[0])
		})
	}
}

func TestMoltenAskRespond(t *testing.T) {
	f, d := moltenReady(t)
	h := &snapHold{}
	item := askItem("ask-1", map[string]any{
		"title": "Pick one",
		"questions": []any{map[string]any{
			"id": "q1", "prompt": "Which?",
			"options": []any{
				map[string]any{"id": "a", "label": "Alpha"},
				map[string]any{"id": "b", "label": "Beta"},
			},
		}},
	})
	show(t, f, d, h, item)
	asks := asksOf(t, f.n)
	if len(asks) != 1 || asks[0]["title"] != "Pick one" {
		t.Fatalf("asks %#v", asks)
	}
	qs := asMaps(t, asks[0]["questions"])
	if len(qs) != 1 || qs[0]["prompt"] != "Which?" {
		t.Fatalf("questions %#v", qs)
	}
	card, _ := asks[0]["tool_call_id"].(string)
	if !validCardID(card) {
		t.Fatalf("card %q", card)
	}
	if _, raw := pageMap(t, f.n); strings.Contains(raw, `"interactions"`) {
		t.Fatal("a question is an ask, not an interaction card")
	}
	onStatus(d, moltenspec.Spec().Enums.InteractionAccepted)
	res, err := call(t, f.n, "cursor.ask.respond", `{"id":"mol1","tool_call_id":"`+card+`","answers":{"q1":["a"]}}`)
	if err != nil {
		t.Fatal(err)
	}
	if res.(map[string]bool)["answered"] != true {
		t.Fatalf("%#v", res)
	}
	body := answerBody(t, d)
	assertTarget(t, body, "ask-1")
	raw, _ := json.Marshal(body["interactionResponse"])
	if want := `{"askQuestionInteractionResponse":{"result":{"success":{"answers":[{"questionId":"q1","selectedOptionIds":["a"]}]}}}}`; string(raw) != want {
		t.Fatalf("answer %s, want %s", raw, want)
	}

	h.clear()
	f.step()
	if len(asksOf(t, f.n)) != 0 {
		t.Fatal("ask stayed after the snapshot dropped it")
	}

	before := respondCalls(d)
	// A new interaction id: the one just answered stays buried for the TTL.
	show(t, f, d, h, askItem("ask-2", map[string]any{
		"title": "Pick one",
		"questions": []any{map[string]any{
			"id": "q1", "prompt": "Which?",
			"options": []any{
				map[string]any{"id": "a", "label": "Alpha"},
				map[string]any{"id": "b", "label": "Beta"},
			},
		}},
	}))
	asks = asksOf(t, f.n)
	card, _ = asks[0]["tool_call_id"].(string)
	res, err = call(t, f.n, "cursor.ask.respond", `{"id":"mol1","tool_call_id":"`+card+`","skip":true}`)
	if err != nil {
		t.Fatal(err)
	}
	if res.(map[string]bool)["skipped"] != true {
		t.Fatalf("%#v", res)
	}
	body = answerBody(t, d)
	raw, _ = json.Marshal(body["interactionResponse"])
	if want := `{"askQuestionInteractionResponse":{"result":{"rejected":{"reason":"The user skipped the questions"}}}}`; string(raw) != want {
		t.Fatalf("skip %s, want %s", raw, want)
	}
	if respondCalls(d) != before+1 {
		t.Fatalf("respond calls %d", respondCalls(d))
	}

	f.cur.run(false)
	f.mainLog(logOpensBuiltin)
	f.step()
	watches := len(d.CallsTo(rpc.WatchSessionInteractions()))
	if len(asksOf(t, f.n)) != 0 {
		t.Fatal("Glass still shows a daemon question")
	}
	if _, raw := pageMap(t, f.n); strings.Contains(raw, "Which?") {
		t.Fatal("Glass read still has the question")
	}
	gone, err := call(t, f.n, "cursor.ask.respond", `{"id":"mol1","tool_call_id":"`+card+`","skip":true}`)
	assertGone(t, gone, err)
	if len(d.CallsTo(rpc.WatchSessionInteractions())) != watches || respondCalls(d) != before+1 {
		t.Fatal("Glass talked to the daemon")
	}
}

func TestMoltenExecApprovalOnce(t *testing.T) {
	f, d := moltenReady(t)
	h := &snapHold{}
	id := "turn-9:host:1"
	show(t, f, d, h, shellItem(id, secretCmd, nil))
	cards, raw := mustInteractions(t, f.n)
	if len(cards) != 1 || !strings.Contains(raw, secretCmd) {
		t.Fatalf("card %s", raw)
	}
	card, _ := cards[0]["card"].(string)
	if !hasAction(cards[0], "approve") || !hasAction(cards[0], "reject") {
		t.Fatalf("actions %#v", cards[0]["actions"])
	}
	onStatus(d, moltenspec.Spec().Enums.InteractionAccepted)
	res, err := interact(f.n, card, "approve", nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.(map[string]any)["done"] != true {
		t.Fatalf("%#v", res)
	}
	body := answerBody(t, d)
	assertTarget(t, body, id)
	exec, _ := body["execApproval"].(map[string]any)
	if exec["approved"] != true {
		t.Fatalf("exec %#v", body)
	}
	if _, ok := body["interactionResponse"]; ok {
		t.Fatal("shell answer was wrapped in interactionResponse")
	}
	if _, ok := exec["reason"]; ok || len(exec) != 1 {
		t.Fatalf("exec carried more than approved: %#v", exec)
	}
	watches := d.CallsTo(rpc.WatchSessionInteractions())
	if len(watches) == 0 || !strings.Contains(string(watches[0].Body), `"sessionId"`) {
		t.Fatal("watch did not name the session")
	}

	res, err = interact(f.n, card, "approve", nil)
	assertGone(t, res, err)
	if respondCalls(d) != 1 {
		t.Fatalf("second approve sent again: %d", respondCalls(d))
	}

	h.clear()
	s := moltenspec.Spec()
	onSessions(d, daemonRow("mol1", s.Enums.SessionIdle, s.List.LastOutcome, s.Enums.OutcomeCompleted))
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return moltenLanded("turn-next", "turn-next") })
	f.step()
	sent, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"after the approval"}`)
	if err != nil {
		t.Fatal(err)
	}
	if sent.(map[string]any)["sent"] != true {
		t.Fatalf("session still not idle after COMPLETED: %#v", sent)
	}

	f2, d2 := moltenReady(t)
	h2 := &snapHold{}
	show(t, f2, d2, h2, shellItem(id, secretCmd, nil))
	cards, _ = mustInteractions(t, f2.n)
	onStatus(d2, s.Enums.InteractionAccepted)
	if _, err := interact(f2.n, cards[0]["card"].(string), "reject", nil); err != nil {
		t.Fatal(err)
	}
	exec, _ = answerBody(t, d2)["execApproval"].(map[string]any)
	if exec["approved"] != false {
		t.Fatalf("reject %#v", exec)
	}
}

func TestMcpSchemaFlat(t *testing.T) {
	flat := `{"type":"object","properties":{"city":{"type":"string","enum":["a","b"]},"n":{"type":"integer"},"ok":{"type":"boolean"},"x":{"type":"number"}},"required":["city"]}`
	nested := `{"type":"object","properties":{"child":{"type":"object","properties":{"a":{"type":"string"}}}}}`
	array := `{"type":"object","properties":{"tags":{"type":"array","items":{"type":"string"}}}}`
	oneOf := `{"oneOf":[{"type":"object"}]}`
	cases := []struct {
		name   string
		schema string
		flat   bool
	}{
		{"flat", flat, true},
		{"nested", nested, false},
		{"array", array, false},
		{"oneOf", oneOf, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, d := moltenReady(t)
			h := &snapHold{}
			show(t, f, d, h, map[string]any{
				"interactionId": "form-1", "turnId": "turn-9",
				"mcpElicitation": map[string]any{"requestedSchemaJson": c.schema, "message": "Where?"},
			})
			cards, _ := mustInteractions(t, f.n)
			if c.flat {
				if cards[0]["local_only"] == true || !hasAction(cards[0], "accept") || !hasAction(cards[0], "decline") || !hasAction(cards[0], "cancel") {
					t.Fatalf("flat schema: %#v", cards[0])
				}
				return
			}
			assertLocalOnly(t, cards[0])
		})
	}
}

func TestMoltenMcpForm(t *testing.T) {
	schema := `{"type":"object","properties":{"city":{"type":"string","enum":["a","b"]},"n":{"type":"integer"},"ok":{"type":"boolean"},"x":{"type":"number"}},"required":["city"]}`
	item := map[string]any{
		"interactionId": "form-1", "turnId": "turn-9",
		"mcpElicitation": map[string]any{"requestedSchemaJson": schema, "message": "Where?"},
	}
	f, d := moltenReady(t)
	h := &snapHold{}
	show(t, f, d, h, item)
	cards, raw := mustInteractions(t, f.n)
	if !strings.Contains(raw, "Where?") {
		t.Fatal("form message not shown")
	}
	card := cards[0]["card"].(string)
	onStatus(d, moltenspec.Spec().Enums.InteractionAccepted)
	res, err := interact(f.n, card, "accept", map[string]any{"city": "a", "n": 2, "ok": true, "x": 1.5})
	if err != nil {
		t.Fatal(err)
	}
	if res.(map[string]any)["done"] != true {
		t.Fatalf("%#v", res)
	}
	body := answerBody(t, d)
	assertTarget(t, body, "form-1")
	if _, ok := body["interactionResponse"]; ok {
		t.Fatal("form answer was wrapped in interactionResponse")
	}
	form, _ := body["mcpElicitation"].(map[string]any)
	accept, _ := form["accept"].(map[string]any)
	content, _ := accept["content"].(map[string]any)
	if content["city"] != "a" {
		t.Fatalf("content %#v", form)
	}

	bad := []any{
		map[string]any{"n": 1},
		map[string]any{"city": "nope"},
		map[string]any{"city": "a", "n": 1.5},
		map[string]any{"city": "a", "ok": "yes"},
		map[string]any{"city": strings.Repeat("a", 4001)},
		map[string]any{"city": "a", "extra": "no"},
	}
	for i, content := range bad {
		f, d := moltenReady(t)
		h := &snapHold{}
		show(t, f, d, h, item)
		cards, _ := mustInteractions(t, f.n)
		onStatus(d, moltenspec.Spec().Enums.InteractionAccepted)
		_, err := interact(f.n, cards[0]["card"].(string), "accept", content)
		if code(err) != protocol.CodeBadRequest {
			t.Fatalf("case %d: %v", i, err)
		}
		if respondCalls(d) != 0 {
			t.Fatalf("case %d sent", i)
		}
	}

	f, d = moltenReady(t)
	h = &snapHold{}
	show(t, f, d, h, item)
	cards, _ = mustInteractions(t, f.n)
	card = cards[0]["card"].(string)
	onStatus(d, moltenspec.Spec().Enums.InteractionAccepted)
	if _, err := interact(f.n, card, "decline", map[string]any{"city": "a"}); err != nil {
		t.Fatal(err)
	}
	form, _ = answerBody(t, d)["mcpElicitation"].(map[string]any)
	if _, ok := form["decline"]; !ok {
		t.Fatalf("decline %#v", form)
	}
	if _, ok := form["accept"]; ok {
		t.Fatal("decline sent content")
	}
}

func TestMoltenDecisionKinds(t *testing.T) {
	cases := []struct {
		kind, query, response, field, value string
		extra                               map[string]any
	}{
		{"search", "webSearchRequestQuery", "webSearchRequestResponse", "query", "tether docs", nil},
		{"fetch", "webFetchRequestQuery", "webFetchRequestResponse", "url", "https://example.test/a", nil},
		{"image", "generateImageRequestQuery", "generateImageRequestResponse", "description", "a cat", map[string]any{"path": "/tmp/cat.png"}},
	}
	for _, c := range cases {
		t.Run(c.kind, func(t *testing.T) {
			body := map[string]any{c.field: c.value}
			for k, v := range c.extra {
				body[k] = v
			}
			for _, decision := range []string{"approve", "reject"} {
				f, d := moltenReady(t)
				h := &snapHold{}
				show(t, f, d, h, queryItem(c.kind+"-1", c.query, body))
				cards, raw := mustInteractions(t, f.n)
				if !strings.Contains(raw, c.value) || !hasAction(cards[0], "approve") || !hasAction(cards[0], "reject") {
					t.Fatalf("%s card %s", decision, raw)
				}
				onStatus(d, moltenspec.Spec().Enums.InteractionAccepted)
				if _, err := interact(f.n, cards[0]["card"].(string), decision, nil); err != nil {
					t.Fatal(err)
				}
				got := answerBody(t, d)
				assertTarget(t, got, c.kind+"-1")
				ir, _ := got["interactionResponse"].(map[string]any)
				br, _ := ir[c.response].(map[string]any)
				key := "approved"
				if decision == "reject" {
					key = "rejected"
				}
				if _, ok := br[key]; !ok {
					t.Fatalf("%s %#v", decision, got)
				}
			}
		})
	}
}

func TestMoltenSwitchModeEscalates(t *testing.T) {
	moltenModesHook = func() []adapters.Mode {
		return []adapters.Mode{{ID: "agent", Name: "Agent", Autonomy: adapters.AutonomyEdits}}
	}
	t.Cleanup(func() { moltenModesHook = nil })
	f, d := moltenReady(t)
	h := &snapHold{}
	h.set(queryItem("mode-1", "switchModeRequestQuery", map[string]any{
		"args": map[string]any{"targetModeId": "agent", "explanation": "to edit"},
	}))
	h.install(d)
	running(d)
	f.step()
	cards, _ := mustInteractions(t, f.n)
	if cards[0]["escalates"] != true {
		t.Fatalf("escalates %#v", cards[0])
	}
	fields := fieldMap(t, cards[0])
	if fields["目标模式"]["value"] != "Agent" {
		t.Fatalf("fields %#v", fields)
	}
	if !hasAction(cards[0], "approve") || !hasAction(cards[0], "reject") {
		t.Fatalf("actions %#v", cards[0]["actions"])
	}
}

func TestMoltenSwitchModePlanReject(t *testing.T) {
	f, d := moltenReady(t)
	h := &snapHold{}
	h.set(queryItem("mode-1", "switchModeRequestQuery", map[string]any{
		"args": map[string]any{"targetModeId": "plan", "explanation": "think first"},
	}))
	h.install(d)
	running(d)
	f.step()
	cards, raw := mustInteractions(t, f.n)
	if cards[0]["escalates"] == true || !strings.Contains(raw, "Plan") {
		t.Fatalf("%s", raw)
	}
	if !hasAction(cards[0], "approve") || !hasAction(cards[0], "reject") {
		t.Fatalf("actions %#v", cards[0]["actions"])
	}
	onStatus(d, moltenspec.Spec().Enums.InteractionAccepted)
	if _, err := interact(f.n, cards[0]["card"].(string), "reject", nil); err != nil {
		t.Fatal(err)
	}
	body := answerBody(t, d)
	assertTarget(t, body, "mode-1")
	ir, _ := body["interactionResponse"].(map[string]any)
	br, _ := ir["switchModeRequestResponse"].(map[string]any)
	if _, ok := br["rejected"]; !ok {
		t.Fatalf("reject %#v", body)
	}
	if _, ok := br["approved"]; ok {
		t.Fatal("reject sent approved")
	}
}

func TestMoltenSwitchModeLateResolve(t *testing.T) {
	t.Run("gone", func(t *testing.T) {
		f, d := moltenReady(t)
		h := &snapHold{}
		show(t, f, d, h, queryItem("mode-1", "switchModeRequestQuery", map[string]any{
			"args": map[string]any{"targetModeId": "plan"},
		}))
		cards, _ := mustInteractions(t, f.n)
		h.clear()
		onStatus(d, moltenspec.Spec().Enums.InteractionAccepted)
		res, err := interact(f.n, cards[0]["card"].(string), "reject", nil)
		assertGone(t, res, err)
		if respondCalls(d) != 0 {
			t.Fatal("answered a card that was already gone")
		}
	})
	t.Run("already resolved", func(t *testing.T) {
		f, d := moltenReady(t)
		h := &snapHold{}
		show(t, f, d, h, queryItem("mode-1", "switchModeRequestQuery", map[string]any{
			"args": map[string]any{"targetModeId": "plan"},
		}))
		cards, _ := mustInteractions(t, f.n)
		onStatus(d, moltenspec.Spec().Enums.InteractionResolved)
		res, err := interact(f.n, cards[0]["card"].(string), "reject", nil)
		assertGone(t, res, err)
		if respondCalls(d) != 1 {
			t.Fatalf("calls %d", respondCalls(d))
		}
	})
}

func TestMoltenSwitchModeUnknownLocalOnly(t *testing.T) {
	f, d := moltenReady(t)
	h := &snapHold{}
	show(t, f, d, h, queryItem("mode-1", "switchModeRequestQuery", map[string]any{
		"args": map[string]any{"targetModeId": "no-such-mode"},
	}))
	cards, raw := mustInteractions(t, f.n)
	assertLocalOnly(t, cards[0])
	if strings.Contains(raw, "no-such-mode") {
		t.Fatal("unknown mode id was shown")
	}
	onStatus(d, moltenspec.Spec().Enums.InteractionAccepted)
	_, err := interact(f.n, cards[0]["card"].(string), "approve", nil)
	if code(err) != protocol.CodeUnsupported || respondCalls(d) != 0 {
		t.Fatalf("%v calls %d", err, respondCalls(d))
	}
}

func TestMoltenAuthKindsRejectOnly(t *testing.T) {
	cases := []struct {
		name, query, response string
		body                  map[string]any
		visible               string
	}{
		// 待实测: MCP auth and connect-scm snapshots.
		{"mcp auth", "mcpAuthRequestQuery", "mcpAuthRequestResponse", map[string]any{"serverName": "docs"}, "docs"},
		{"scm", "connectScmRequestQuery", "connectScmRequestResponse", map[string]any{"repoUrl": "https://example.test/r"}, "https://example.test/r"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, d := moltenReady(t)
			h := &snapHold{}
			show(t, f, d, h, queryItem("auth-1", c.query, c.body))
			cards, raw := mustInteractions(t, f.n)
			if !strings.Contains(raw, c.visible) || !hasAction(cards[0], "reject") || hasAction(cards[0], "approve") {
				t.Fatalf("%s", raw)
			}
			onStatus(d, moltenspec.Spec().Enums.InteractionAccepted)
			_, err := interact(f.n, cards[0]["card"].(string), "approve", nil)
			if code(err) != protocol.CodeUnsupported || respondCalls(d) != 0 {
				t.Fatalf("approve %v calls %d", err, respondCalls(d))
			}
			if _, err := interact(f.n, cards[0]["card"].(string), "reject", nil); err != nil {
				t.Fatal(err)
			}
			body := answerBody(t, d)
			assertTarget(t, body, "auth-1")
			ir, _ := body["interactionResponse"].(map[string]any)
			br, _ := ir[c.response].(map[string]any)
			rej, _ := br["rejected"].(map[string]any)
			if rej["reason"] != "在手机上拒绝" {
				t.Fatalf("reject %#v", body)
			}
		})
	}
}

func TestMoltenCreatePlanDisplayOnly(t *testing.T) {
	f, d := moltenReady(t)
	h := &snapHold{}
	// 待实测: create-plan snapshot.
	show(t, f, d, h, queryItem("plan-1", "createPlanRequestQuery", map[string]any{
		"name": "Ship", "overview": "Do the thing", "steps": []any{"SECRET_STEP", "b", "c"},
	}))
	cards, raw := mustInteractions(t, f.n)
	if !strings.Contains(raw, "Ship") || !strings.Contains(raw, "Do the thing") || !strings.Contains(raw, moltenPlan) {
		t.Fatalf("%s", raw)
	}
	if strings.Contains(raw, "SECRET_STEP") {
		t.Fatal("plan steps were forwarded")
	}
	fields := fieldMap(t, cards[0])
	if fields["条目数"]["value"] != "3" {
		t.Fatalf("count %#v", fields)
	}
	if len(actionsOf(cards[0])) != 0 || cards[0]["local_only"] == true {
		t.Fatalf("plan card %#v", cards[0])
	}
	onStatus(d, moltenspec.Spec().Enums.InteractionAccepted)
	_, err := interact(f.n, cards[0]["card"].(string), "approve", nil)
	if code(err) != protocol.CodeUnsupported || respondCalls(d) != 0 {
		t.Fatalf("%v calls %d", err, respondCalls(d))
	}
}

func TestMoltenCloudKindsLocalOnly(t *testing.T) {
	items := []any{
		queryItem("vm-1", "setupVmEnvironmentRequestQuery", map[string]any{"script": "SECRET_SCRIPT", "dockerfile": "FROM scratch"}),
		queryItem("env-1", "replaceEnvironmentRequestQuery", map[string]any{"script": "SECRET_SCRIPT"}),
		queryItem("pr-1", "prManagementRequestQuery", map[string]any{"repo": "SECRET_REPO", "title": "SECRET_PR"}),
	}
	f, d := moltenReady(t)
	h := &snapHold{}
	show(t, f, d, h, items...)
	cards, raw := mustInteractions(t, f.n)
	if len(cards) != 3 {
		t.Fatalf("%d cards", len(cards))
	}
	if strings.Contains(raw, "SECRET_") {
		t.Fatal("cloud card showed a parameter")
	}
	onStatus(d, moltenspec.Spec().Enums.InteractionAccepted)
	for _, c := range cards {
		assertLocalOnly(t, c)
		_, err := interact(f.n, c["card"].(string), "approve", nil)
		if code(err) != protocol.CodeUnsupported {
			t.Fatal(err)
		}
	}
	if respondCalls(d) != 0 {
		t.Fatal("a cloud answer was sent")
	}
	for _, call := range d.CallsTo(rpc.RespondToInteraction()) {
		if strings.Contains(string(call.Body), "success") {
			t.Fatal("success body")
		}
	}
}

func TestInteractionShellSuggestedAllowlistStaysAnswerable(t *testing.T) {
	f, d := moltenReady(t)
	h := &snapHold{}
	item := shellItem("turn-9:host:1", "echo hi", map[string]any{
		"suggestedAllowlistEntries": []any{},
	})
	item["execApproval"].(map[string]any)["toolCallId"] = "call-1"
	item["execApproval"].(map[string]any)["offeredAllowlistEntries"] = []any{"echo"}
	show(t, f, d, h, item)
	cards, _ := mustInteractions(t, f.n)
	if cards[0]["local_only"] == true || !hasAction(cards[0], "approve") || !hasAction(cards[0], "reject") {
		t.Fatalf("empty suggestion list closed the card: %#v", cards[0])
	}
	if fieldMap(t, cards[0])["可加入允许"]["value"] != "echo" {
		t.Fatalf("offered entries %#v", fieldMap(t, cards[0]))
	}
	h.set(shellItem("turn-9:host:1", "echo hi", map[string]any{
		"suggestedAllowlistEntries": []any{"echo"},
		"smartModeApprovalReason":   "the command is a print",
		"hookSource":                "USER",
	}))
	f.step()
	cards, _ = mustInteractions(t, f.n)
	if cards[0]["local_only"] == true {
		t.Fatalf("known shell extras closed the card: %#v", cards[0])
	}
	fields := fieldMap(t, cards[0])
	if fields["建议允许"]["value"] != "echo" || fields["智能模式"]["value"] != "the command is a print" || fields["来源"]["value"] != "USER" {
		t.Fatalf("%#v", fields)
	}
	onStatus(d, moltenspec.Spec().Enums.InteractionAccepted)
	if _, err := interact(f.n, cards[0]["card"].(string), "approve", nil); err != nil {
		t.Fatal(err)
	}
	if respondCalls(d) != 1 {
		t.Fatal("the shell card was not answered")
	}
}

func TestInteractionUnknownFailsClosed(t *testing.T) {
	shell := shellItem("turn-9:host:1", secretCmd, map[string]any{"sneaky": "SECRET_SNEAKY"})
	cases := []struct {
		name string
		item map[string]any
	}{
		{"new branch", queryItem("u1", "brandNewQuery", map[string]any{"x": "SECRET_NEW"})},
		{"new field", shell},
		{"unspecified full", execItem("u2", "AGENT_HOST_APPROVAL_OPERATION_TYPE_UNSPECIFIED", "shell", map[string]any{"command": secretCmd})},
		{"unspecified bare", execItem("u3", "UNSPECIFIED", "shell", map[string]any{"command": secretCmd})},
		{"reply", map[string]any{"interactionId": "u4", "send_message_reply_response": map[string]any{"text": "SECRET_REPLY"}}},
		{"two branches", map[string]any{
			"interactionId": "u5",
			"execApproval":  shellItem("u5", secretCmd, nil)["execApproval"],
			"interactionQuery": map[string]any{
				"webSearchRequestQuery": map[string]any{"query": "x"},
			},
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, d := moltenReady(t)
			h := &snapHold{}
			show(t, f, d, h, c.item)
			cards, raw := mustInteractions(t, f.n)
			assertLocalOnly(t, cards[0])
			if strings.Contains(raw, "SECRET_") {
				t.Fatalf("leaked: %s", raw)
			}
			onStatus(d, moltenspec.Spec().Enums.InteractionAccepted)
			_, err := interact(f.n, cards[0]["card"].(string), "approve", nil)
			if code(err) != protocol.CodeUnsupported || respondCalls(d) != 0 {
				t.Fatalf("%v calls %d", err, respondCalls(d))
			}
		})
	}
}

func TestMoltenRespondKindMismatch(t *testing.T) {
	f, d := moltenReady(t)
	h := &snapHold{}
	show(t, f, d, h, shellItem("turn-9:host:1", secretCmd, nil))
	cards, _ := mustInteractions(t, f.n)
	shellCard := cards[0]["card"].(string)
	onStatus(d, moltenspec.Spec().Enums.InteractionAccepted)
	_, err := call(t, f.n, "cursor.ask.respond", `{"id":"mol1","tool_call_id":"`+shellCard+`","skip":true}`)
	if code(err) != protocol.CodeUnauthorized || respondCalls(d) != 0 {
		t.Fatalf("ask on a shell card: %v calls %d", err, respondCalls(d))
	}

	h.set(askItem("ask-1", map[string]any{
		"title": "Pick one",
		"questions": []any{map[string]any{
			"id": "q1", "prompt": "Which?",
			"options": []any{map[string]any{"id": "a", "label": "Alpha"}},
		}},
	}))
	f.step()
	asks := asksOf(t, f.n)
	if len(asks) != 1 {
		t.Fatal("ask missing")
	}
	askCard, _ := asks[0]["tool_call_id"].(string)
	_, err = interact(f.n, askCard, "approve", nil)
	if code(err) != protocol.CodeUnauthorized || respondCalls(d) != 0 {
		t.Fatalf("interaction on an ask: %v calls %d", err, respondCalls(d))
	}
}

func TestMoltenRespondStatusMapping(t *testing.T) {
	s := moltenspec.Spec()
	cases := []struct {
		name, status string
		done         bool
	}{
		{"accepted", s.Enums.InteractionAccepted, true},
		{"already resolved", s.Enums.InteractionResolved, false},
		{"not found", "AGENT_HOST_INTERACTION_RESPONSE_STATUS_NOT_FOUND", false},
		{"empty", "", false},
		{"success body", "success-body", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, d := moltenReady(t)
			h := &snapHold{}
			show(t, f, d, h, shellItem("turn-9:host:1", secretCmd, nil))
			cards, _ := mustInteractions(t, f.n)
			onStatus(d, c.status)
			res, err := interact(f.n, cards[0]["card"].(string), "approve", nil)
			if c.done {
				if err != nil || res.(map[string]any)["done"] != true {
					t.Fatalf("%v %#v", err, res)
				}
			} else {
				assertGone(t, res, err)
			}
			for _, call := range d.CallsTo(rpc.RespondToInteraction()) {
				if strings.Contains(string(call.Body), "success") {
					t.Fatal("request used success")
				}
			}
		})
	}
}

func TestMoltenRespondGoneRemovesCardAfterRecheck(t *testing.T) {
	f, d := moltenReady(t)
	h := &snapHold{}
	show(t, f, d, h, shellItem("turn-9:host:1", "one", nil))
	cards, _ := mustInteractions(t, f.n)
	cardID := cards[0]["card"].(string)
	sub := f.n.Hub.Subscribe(16)
	defer sub.Close()
	var watches atomic.Int32
	d.On(rpc.WatchSessionInteractions(), func(rpctest.Call) rpctest.Reply {
		if watches.Add(1) > 1 {
			return rpctest.Reply{Body: map[string]any{}}
		}
		return rpctest.Reply{Body: map[string]any{
			"snapshot": map[string]any{"interactions": []any{shellItem("turn-9:host:1", "one", nil)}},
		}}
	})
	onStatus(d, moltenspec.Spec().Enums.InteractionAccepted)
	res, err := interact(f.n, cardID, "approve", nil)
	assertGone(t, res, err)
	if respondCalls(d) != 0 {
		t.Fatal("responded after the card disappeared during recheck")
	}
	if watches.Load() < 2 {
		t.Fatalf("gone came before the recheck after admission: %d reads", watches.Load())
	}
	if tbl := f.n.moltenCards(); tbl != nil {
		tbl.mu.Lock()
		row := tbl.by[cardID]
		tbl.mu.Unlock()
		if row != nil {
			t.Fatalf("row kept after gone: %+v", *row)
		}
	}
	answered := false
	deadline := time.After(2 * time.Second)
	for !answered {
		select {
		case ev := <-sub.Events():
			if strings.Contains(string(ev.Data), `"answered"`) && strings.Contains(string(ev.Data), cardID) {
				answered = true
			}
		case <-deadline:
			t.Fatal("no answered interrupt after gone recheck")
		}
	}
	m, raw := pageMap(t, f.n)
	if v, ok := m["interactions"]; ok {
		if left := asMaps(t, v); len(left) != 0 {
			t.Fatalf("interaction card stayed on the page: %s", raw)
		}
	}
}

func TestMoltenRespondDigestRecheckedBeforeCall(t *testing.T) {
	f, d := moltenReady(t)
	h := &snapHold{}
	show(t, f, d, h, shellItem("turn-9:host:1", "one", nil))
	cards, _ := mustInteractions(t, f.n)
	var watches atomic.Int32
	d.On(rpc.WatchSessionInteractions(), func(rpctest.Call) rpctest.Reply {
		n := watches.Add(1)
		cmd := "one"
		if n > 1 {
			cmd = "two"
		}
		return rpctest.Reply{Body: map[string]any{
			"snapshot": map[string]any{"interactions": []any{shellItem("turn-9:host:1", cmd, nil)}},
		}}
	})
	onStatus(d, moltenspec.Spec().Enums.InteractionAccepted)
	_, err := interact(f.n, cards[0]["card"].(string), "approve", nil)
	if code(err) != protocol.CodeBadRequest || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("%v", err)
	}
	if respondCalls(d) != 0 {
		t.Fatal("sent after the summary changed during admission")
	}
	if watches.Load() < 2 {
		t.Fatalf("the summary was not read again after admission: %d", watches.Load())
	}
	again, _ := mustInteractions(t, f.n)
	if fieldMap(t, again[0])["命令"]["value"] != "two" {
		t.Fatalf("page kept the old command: %#v", fieldMap(t, again[0])["命令"])
	}
}

func TestMoltenRespondDigestChanged(t *testing.T) {
	f, d := moltenReady(t)
	h := &snapHold{}
	show(t, f, d, h, shellItem("turn-9:host:1", "one", nil))
	cards, _ := mustInteractions(t, f.n)
	h.set(shellItem("turn-9:host:1", "two", nil))
	onStatus(d, moltenspec.Spec().Enums.InteractionAccepted)
	_, err := interact(f.n, cards[0]["card"].(string), "approve", nil)
	if code(err) != protocol.CodeBadRequest || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("%v", err)
	}
	if respondCalls(d) != 0 {
		t.Fatal("sent after the snapshot changed")
	}
}

func TestMoltenRespondUnauthorized(t *testing.T) {
	f, d := moltenReady(t)
	h := &snapHold{}
	show(t, f, d, h, shellItem("turn-9:host:1", secretCmd, nil), askItem("ask-1", map[string]any{
		"title": "Pick one",
		"questions": []any{map[string]any{
			"id": "q1", "prompt": "Which?",
			"options": []any{map[string]any{"id": "a", "label": "Alpha"}},
		}},
	}))
	cards, _ := mustInteractions(t, f.n)
	asks := asksOf(t, f.n)
	srv := httptest.NewServer(f.n.rem)
	t.Cleanup(srv.Close)
	phone := pairDevice(t, f.n, srv)
	cl := dialRemote(t, srv)
	res := cl.do(signed(f.n, phone, "cursor.interaction.respond", `{"id":"mol1","card":"`+cards[0]["card"].(string)+`","decision":"approve"}`))
	if res.OK || res.Error == nil || res.Error.Code != protocol.CodeUnauthorized {
		t.Fatalf("%+v", res)
	}
	if _, err := f.n.rem.roster.SetGrants(phone.ID(), nil, []capability.Action{capability.CursorAskRespond}); err != nil {
		t.Fatal(err)
	}
	res = cl.do(signed(f.n, phone, "cursor.ask.respond", `{"id":"mol1","tool_call_id":"`+asks[0]["tool_call_id"].(string)+`","skip":true}`))
	if res.OK || res.Error == nil || res.Error.Code != protocol.CodeUnauthorized {
		t.Fatalf("ask %+v", res)
	}
	if respondCalls(d) != 0 {
		t.Fatal("an ungranted answer reached the daemon")
	}
}

func TestMoltenInteractionEventsNoContent(t *testing.T) {
	f, d := moltenReady(t)
	logs := &syncBuffer{}
	f.n.log = slog.New(slog.NewJSONHandler(logs, nil))
	h := &snapHold{}
	show(t, f, d, h, shellItem("turn-9:host:1", secretCmd, nil))
	var note protocol.Event
	found := false
	for _, ev := range f.n.Events.Recent("mol1", 20) {
		if strings.Contains(string(ev.Data), `"notify"`) && strings.Contains(string(ev.Data), shellHead) {
			note = ev
			found = true
		}
		if strings.Contains(string(ev.Data), secretCmd) {
			t.Fatalf("event stored the command: %s", ev.Data)
		}
	}
	if !found {
		t.Fatal("no category interrupt")
	}
	var payload map[string]any
	if json.Unmarshal(note.Data, &payload) != nil || payload["class"] != "approval" || payload["action"] != "notify" || payload["text"] != shellHead || payload["card_id"] == "" {
		t.Fatalf("payload %#v", payload)
	}
	if strings.Contains(logs.String(), secretCmd) {
		t.Fatal("log stored the command")
	}
	h.clear()
	f.step()
	answered := false
	for _, ev := range f.n.Events.Recent("mol1", 20) {
		if strings.Contains(string(ev.Data), `"answered"`) && strings.Contains(string(ev.Data), payload["card_id"].(string)) {
			answered = true
		}
		if strings.Contains(string(ev.Data), secretCmd) {
			t.Fatal("answered event stored the command")
		}
	}
	if !answered {
		t.Fatal("no answered interrupt")
	}
	if strings.Contains(logs.String(), secretCmd) {
		t.Fatal("log stored the command after it left")
	}
}

func TestInteractionFieldsShell(t *testing.T) {
	f, d := moltenReady(t)
	h := &snapHold{}
	show(t, f, d, h, shellItem("turn-9:host:1", "echo hi\nnext", nil))
	cards, _ := mustInteractions(t, f.n)
	fields := fieldMap(t, cards[0])
	for _, label := range []string{"命令", "工作目录", "沙箱启用", "沙箱可用", "将在沙箱外执行", "超时", "原因", "不允许的命令"} {
		if fields[label] == nil {
			t.Fatalf("missing %s in %#v", label, fields)
		}
	}
	if fields["命令"]["value"] != "echo hi\nnext" || fields["命令"]["mono"] != true || fields["命令"]["lines"] != 2.0 && fields["命令"]["lines"] != float64(2) {
		t.Fatalf("command %#v", fields["命令"])
	}
	if fields["工作目录"]["value"] != "/tmp/work" || fields["超时"]["value"] != "30000" || fields["原因"]["value"] != "need network" {
		t.Fatalf("%#v", fields)
	}
	if !strings.Contains(fields["不允许的命令"]["value"].(string), "rm -rf /") {
		t.Fatalf("denied %#v", fields["不允许的命令"])
	}
	if _, ok := fields["放行名单"]; ok {
		t.Fatal("allowlist was shown")
	}

	h.set(shellItem("turn-9:host:1", "echo hi", map[string]any{"isSandboxEnabled": true, "isSandboxAvailable": true}))
	f.step()
	cards, _ = mustInteractions(t, f.n)
	fields = fieldMap(t, cards[0])
	if _, ok := fields["将在沙箱外执行"]; ok {
		t.Fatal("sandbox-on card says it runs outside")
	}
	if fields["沙箱启用"]["value"] != "是" || fields["沙箱可用"]["value"] != "是" {
		t.Fatalf("%#v", fields)
	}
}

func TestInteractionFieldsAllKinds(t *testing.T) {
	diff := "--- a/x\n+++ b/x\n@@ -1 +1 @@\n-SECRET_DIFF_OLD\n+SECRET_DIFF_NEW\n"
	items := []any{
		shellItem("s1", "echo hi", nil),
		execItem("w1", "AGENT_HOST_APPROVAL_OPERATION_TYPE_WRITE", "write", map[string]any{
			"path": "/tmp/a.go", "isNewFile": true, "reason": "edit",
			"diffString": diff, "before": "SECRET_BEFORE", "after": "SECRET_AFTER",
		}),
		execItem("r1", "AGENT_HOST_APPROVAL_OPERATION_TYPE_READ", "read", map[string]any{"path": "/tmp/r"}),
		execItem("d1", "AGENT_HOST_APPROVAL_OPERATION_TYPE_DELETE", "delete", map[string]any{"path": "/tmp/d"}),
		execItem("m1", "AGENT_HOST_APPROVAL_OPERATION_TYPE_MCP", "mcp", map[string]any{
			"name": "docs", "toolName": "raw", "toolTitle": "Pretty",
			"providerIdentifier": "p1", "args": map[string]any{"q": "hello"}, "destructiveHint": true,
		}),
		queryItem("search-1", "webSearchRequestQuery", map[string]any{"query": "tether"}),
		queryItem("fetch-1", "webFetchRequestQuery", map[string]any{"url": "https://example.test/a"}),
		queryItem("image-1", "generateImageRequestQuery", map[string]any{"description": "a cat", "path": "/tmp/cat.png"}),
		queryItem("mode-1", "switchModeRequestQuery", map[string]any{"args": map[string]any{"targetModeId": "plan", "explanation": "think"}}),
		queryItem("plan-1", "createPlanRequestQuery", map[string]any{"name": "Ship", "overview": "Do", "steps": []any{"a"}}),
	}
	f, d := moltenReady(t)
	h := &snapHold{}
	show(t, f, d, h, items...)
	cards, raw := mustInteractions(t, f.n)
	if strings.Contains(raw, "SECRET_BEFORE") || strings.Contains(raw, "SECRET_AFTER") || strings.Contains(raw, "SECRET_DIFF") {
		t.Fatal("write body was forwarded")
	}
	write := cardByKind(t, cards, "write")
	wf := fieldMap(t, write)
	if wf["路径"]["value"] != "/tmp/a.go" || wf["新文件"]["value"] != "是" || wf["改动行数"]["value"] != "2" {
		t.Fatalf("write %#v", wf)
	}
	if wf["字节数"]["value"] != jsonNumber(len(diff)) {
		t.Fatalf("bytes %#v len %d", wf["字节数"], len(diff))
	}
	if !hasAction(write, "approve") {
		t.Fatal("write is not answerable")
	}
	read := cardByKind(t, cards, "read")
	del := cardByKind(t, cards, "delete")
	if fieldMap(t, read)["路径"]["value"] != "/tmp/r" || fieldMap(t, del)["路径"]["value"] != "/tmp/d" {
		t.Fatal("paths")
	}
	mcp := cardByKind(t, cards, "mcp")
	mf := fieldMap(t, mcp)
	if mf["服务"]["value"] != "docs" || mf["工具"]["value"] != "Pretty" || mf["提供者"]["value"] != "p1" || mf["破坏性"]["value"] != "是" {
		t.Fatalf("mcp %#v", mf)
	}
	if !strings.Contains(raw, "tether") || !strings.Contains(raw, "https://example.test/a") || !strings.Contains(raw, "a cat") || !strings.Contains(raw, "Plan") || !strings.Contains(raw, "Ship") {
		t.Fatal("a kind's parameter is missing")
	}
}

func jsonNumber(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestInteractionFieldsMcpArgs(t *testing.T) {
	f, d := moltenReady(t)
	h := &snapHold{}
	show(t, f, d, h, execItem("m1", "AGENT_HOST_APPROVAL_OPERATION_TYPE_MCP", "mcp", map[string]any{
		"name": "docs", "toolName": "search", "providerIdentifier": "p1",
		"args":            map[string]any{"city": "Paris", "meta": map[string]any{"a": 1}},
		"destructiveHint": false,
	}))
	cards, raw := mustInteractions(t, f.n)
	if !strings.Contains(raw, "city") || !strings.Contains(raw, "Paris") || !strings.Contains(raw, "meta") || !strings.Contains(raw, `"a":1`) && !strings.Contains(raw, `"a": 1`) {
		t.Fatalf("%s", raw)
	}
	if cards[0]["kind"] != "mcp" {
		t.Fatalf("%#v", cards[0])
	}
}

func TestInteractionOverLimitLocalOnly(t *testing.T) {
	t.Run("one field", func(t *testing.T) {
		huge := strings.Repeat("a", 4001)
		f, d := moltenReady(t)
		h := &snapHold{}
		show(t, f, d, h, shellItem("turn-9:host:1", huge, nil))
		cards, raw := mustInteractions(t, f.n)
		assertLocalOnly(t, cards[0])
		if strings.Contains(raw, huge) || strings.Contains(raw, strings.Repeat("a", 100)) {
			t.Fatal("truncated command was sent")
		}
		onStatus(d, moltenspec.Spec().Enums.InteractionAccepted)
		_, err := interact(f.n, cards[0]["card"].(string), "approve", nil)
		if code(err) != protocol.CodeUnsupported || respondCalls(d) != 0 {
			t.Fatalf("%v", err)
		}
	})
	t.Run("card total", func(t *testing.T) {
		piece := strings.Repeat("b", 3500)
		args := map[string]any{}
		for _, name := range []string{"a", "b", "c", "d", "e"} {
			args[name] = piece
		}
		f, d := moltenReady(t)
		h := &snapHold{}
		show(t, f, d, h, execItem("m1", "AGENT_HOST_APPROVAL_OPERATION_TYPE_MCP", "mcp", map[string]any{
			"name": "docs", "toolName": "search", "args": args, "destructiveHint": false,
		}))
		cards, raw := mustInteractions(t, f.n)
		assertLocalOnly(t, cards[0])
		if strings.Contains(raw, piece) {
			t.Fatal("over-limit args were sent")
		}
	})
	t.Run("at the limit", func(t *testing.T) {
		cmd := strings.Repeat("c", 4000)
		f, d := moltenReady(t)
		h := &snapHold{}
		show(t, f, d, h, shellItem("turn-9:host:1", cmd, map[string]any{
			"workingDirectory": "", "reason": "", "notAllowedCommands": []any{},
		}))
		cards, raw := mustInteractions(t, f.n)
		if cards[0]["local_only"] == true || !strings.Contains(raw, cmd) {
			t.Fatal("a 4000-unit command was refused")
		}
	})
}

func TestEscapeInvisible(t *testing.T) {
	chars := []rune{
		0x01, 0x7f, 0x85, 0x061C, 0x200E, 0x200F, 0x202A, 0x202E, 0x2066, 0x2069,
		0x00AD, 0x180E, 0x200B, 0x200D, 0x2060, 0x2064, 0xFEFF, 0x2028, 0x2029,
		0x115F, 0x1160, 0x3164, 0xFFA0, 0xFFF9, 0xFFFB, 0xE0001,
	}
	var b strings.Builder
	b.WriteString("go")
	b.WriteByte('\t')
	for _, r := range chars {
		b.WriteRune(r)
	}
	b.WriteString("\nnext")
	f, d := moltenReady(t)
	h := &snapHold{}
	show(t, f, d, h, shellItem("turn-9:host:1", b.String(), nil))
	cards, _ := mustInteractions(t, f.n)
	fields := fieldMap(t, cards[0])
	cmd := fields["命令"]
	value, _ := cmd["value"].(string)
	if cmd["escaped"] != true {
		t.Fatalf("not escaped: %#v", cmd)
	}
	if !strings.Contains(value, "\t") || !strings.Contains(value, "\n") {
		t.Fatal("tab or newline was eaten")
	}
	lines, _ := cmd["lines"].(float64)
	if lines < 2 {
		t.Fatalf("lines %#v", cmd["lines"])
	}
	for _, r := range chars {
		want := "\\u{" + upperHex(r) + "}"
		if !strings.Contains(value, want) {
			t.Fatalf("missing %s in %q", want, value)
		}
		if strings.ContainsRune(value, r) {
			t.Fatalf("raw %U still in the field", r)
		}
	}
}

func upperHex(r rune) string {
	const digits = "0123456789ABCDEF"
	var b [8]byte
	i := len(b)
	for {
		i--
		b[i] = digits[r&0xF]
		r >>= 4
		if r == 0 && len(b)-i >= 4 {
			break
		}
	}
	return string(b[i:])
}

func TestMoltenSnapshotTooLargeLocalOnly(t *testing.T) {
	f, d := moltenReady(t)
	d.On(rpc.WatchSessionInteractions(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{FrameLen: 8<<20 + 1}
	})
	awaiting(d)
	f.step()
	cards, raw := mustInteractions(t, f.n)
	if !strings.Contains(raw, moltenSnap) || cards[0]["local_only"] != true {
		t.Fatalf("%s", raw)
	}
	res, err := call(t, f.n, "conversations.list", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	listed, _ := json.Marshal(res)
	if !strings.Contains(string(listed), "mol1") {
		t.Fatal("list failed closed with the snapshot")
	}
	onStatus(d, moltenspec.Spec().Enums.InteractionAccepted)
	_, err = interact(f.n, cards[0]["card"].(string), "approve", nil)
	if code(err) != protocol.CodeUnsupported || respondCalls(d) != 0 {
		t.Fatalf("%v calls %d", err, respondCalls(d))
	}
}

func TestCardIDOpaqueAndValid(t *testing.T) {
	f, d := moltenReady(t)
	h := &snapHold{}
	show(t, f, d, h, shellItem("turn-9:host:1", secretCmd, nil))
	cards, _ := mustInteractions(t, f.n)
	card, _ := cards[0]["card"].(string)
	if !validCardID(card) || !strings.HasPrefix(card, "mi") || len(card) != 24 {
		t.Fatalf("card %q", card)
	}
	if strings.Contains(card, ":") || strings.Contains(card, "9") || strings.Contains(card, "1") || strings.Contains(card, "turn-9:host:1") {
		t.Fatalf("card leaks the interaction id: %s", card)
	}
	f.step()
	again, _ := mustInteractions(t, f.n)
	if again[0]["card"] != card {
		t.Fatalf("id changed %v -> %v", card, again[0]["card"])
	}
	res, err := interact(f.n, "miabcdefghijklmnopqrstuv", "approve", nil)
	assertGone(t, res, err)
	if respondCalls(d) != 0 {
		t.Fatal("a random card was sent")
	}
}

func TestCardTableBounded(t *testing.T) {
	items := make([]any, 257)
	for i := range items {
		items[i] = shellItem("id-"+jsonNumber(i), "MARK-"+jsonNumber(i), map[string]any{
			"workingDirectory": "/tmp", "reason": "", "notAllowedCommands": []any{},
			"timeout": 1, "isSandboxEnabled": true, "isSandboxAvailable": true, "canAllowlist": false,
		})
	}
	f, d := moltenReady(t)
	h := &snapHold{}
	show(t, f, d, h, items...)
	cards, raw := mustInteractions(t, f.n)
	if len(cards) != 256 {
		t.Fatalf("kept %d", len(cards))
	}
	if strings.Contains(raw, "MARK-0") || !strings.Contains(raw, "MARK-256") {
		t.Fatal("the oldest card was kept or the newest was dropped")
	}
}

func shellWithout(id, cmd string, drop ...string) map[string]any {
	item := shellItem(id, cmd, nil)
	shell := item["execApproval"].(map[string]any)["operation"].(map[string]any)["shell"].(map[string]any)
	for _, key := range drop {
		delete(shell, key)
	}
	return item
}

func TestMoltenRequiredFieldsLocalOnly(t *testing.T) {
	const (
		write = "AGENT_HOST_APPROVAL_OPERATION_TYPE_WRITE"
		read  = "AGENT_HOST_APPROVAL_OPERATION_TYPE_READ"
		del   = "AGENT_HOST_APPROVAL_OPERATION_TYPE_DELETE"
		mcp   = "AGENT_HOST_APPROVAL_OPERATION_TYPE_MCP"
	)
	items := []any{
		shellWithout("sh-miss", "echo", "command"),
		shellItem("sh-blank", "   ", nil),
		shellWithout("sh-en", "echo", "isSandboxEnabled"),
		shellWithout("sh-av", "echo", "isSandboxAvailable"),
		execItem("w-miss", write, "write", map[string]any{"reason": "edit"}),
		execItem("w-blank", write, "write", map[string]any{"path": "  ", "diffString": "x"}),
		execItem("w-nodiff", write, "write", map[string]any{"path": "/tmp/a.go"}),
		execItem("r-miss", read, "read", map[string]any{}),
		execItem("r-blank", read, "read", map[string]any{"path": " "}),
		execItem("d-miss", del, "delete", map[string]any{}),
		execItem("d-blank", del, "delete", map[string]any{"path": "\t"}),
		execItem("m-name", mcp, "mcp", map[string]any{"name": " ", "toolName": "search", "destructiveHint": false}),
		execItem("m-tool", mcp, "mcp", map[string]any{"name": "docs", "toolName": "", "toolTitle": " ", "destructiveHint": true}),
		queryItem("s-miss", "webSearchRequestQuery", map[string]any{}),
		queryItem("s-blank", "webSearchRequestQuery", map[string]any{"query": "  "}),
		queryItem("f-blank", "webFetchRequestQuery", map[string]any{"url": " \n"}),
		shellItem("ok", "echo hi", map[string]any{"workingDirectory": "", "reason": ""}),
	}
	f, d := moltenReady(t)
	h := &snapHold{}
	show(t, f, d, h, items...)
	cards, _ := mustInteractions(t, f.n)
	good := 0
	for _, card := range cards {
		if hasAction(card, "approve") {
			good++
			if fieldMap(t, card)["命令"]["value"] != "echo hi" {
				t.Fatalf("answerable card %#v", card)
			}
			continue
		}
		assertLocalOnly(t, card)
		_, err := interact(f.n, card["card"].(string), "approve", nil)
		if code(err) != protocol.CodeUnsupported {
			t.Fatalf("%v", err)
		}
	}
	if good != 1 {
		t.Fatalf("answerable cards %d", good)
	}
	if respondCalls(d) != 0 {
		t.Fatal("a card with a missing field was sent")
	}
}

func TestMoltenMcpArgNames(t *testing.T) {
	t.Run("bidi", func(t *testing.T) {
		name := "a\u202eb"
		f, d := moltenReady(t)
		h := &snapHold{}
		show(t, f, d, h, execItem("m1", "AGENT_HOST_APPROVAL_OPERATION_TYPE_MCP", "mcp", map[string]any{
			"name": "docs", "toolName": "search", "destructiveHint": false,
			"args": map[string]any{name: "1"},
		}))
		cards, _ := mustInteractions(t, f.n)
		if !hasAction(cards[0], "approve") {
			t.Fatal("a short escaped name was refused")
		}
		var label string
		var escaped bool
		for _, field := range asMaps(t, cards[0]["fields"]) {
			text, _ := field["label"].(string)
			if strings.Contains(text, `\u{202E}`) {
				label = text
				escaped = field["escaped"] == true
			}
		}
		if label == "" || !escaped || strings.ContainsRune(label, '\u202e') {
			t.Fatalf("label %q escaped %v", label, escaped)
		}
		_ = d
	})
	t.Run("over limit", func(t *testing.T) {
		name := strings.Repeat("a", 4001)
		f, d := moltenReady(t)
		h := &snapHold{}
		show(t, f, d, h, execItem("m1", "AGENT_HOST_APPROVAL_OPERATION_TYPE_MCP", "mcp", map[string]any{
			"name": "docs", "toolName": "search", "destructiveHint": false,
			"args": map[string]any{name: "1"},
		}))
		cards, raw := mustInteractions(t, f.n)
		assertLocalOnly(t, cards[0])
		escaped := false
		for _, field := range asMaps(t, cards[0]["fields"]) {
			if field["escaped"] == true {
				escaped = true
			}
		}
		if !escaped || strings.Contains(raw, strings.Repeat("a", 100)) {
			t.Fatal("the long name was copied onto the page")
		}
		onStatus(d, moltenspec.Spec().Enums.InteractionAccepted)
		_, err := interact(f.n, cards[0]["card"].(string), "approve", nil)
		if code(err) != protocol.CodeUnsupported || respondCalls(d) != 0 {
			t.Fatalf("%v calls %d", err, respondCalls(d))
		}
	})
}

func TestMoltenOnceOnlyCap(t *testing.T) {
	f, d := moltenReady(t)
	h := &snapHold{}
	keep := shellItem("keep", "KEEP-DONE", nil)
	show(t, f, d, h, keep)
	cards, _ := mustInteractions(t, f.n)
	id := cards[0]["card"].(string)
	onStatus(d, moltenspec.Spec().Enums.InteractionAccepted)
	if _, err := interact(f.n, id, "approve", nil); err != nil {
		t.Fatal(err)
	}
	crowd := []any{keep}
	for i := 0; i < 256; i++ {
		crowd = append(crowd, shellItem(fmt.Sprintf("n-%d", i), fmt.Sprintf("MARK-%d", i), nil))
	}
	h.set(crowd...)
	f.step()
	f.step()
	res, err := interact(f.n, id, "approve", nil)
	assertGone(t, res, err)
	if respondCalls(d) != 1 {
		t.Fatalf("answered again: %d", respondCalls(d))
	}

	send := shellItem("send", "KEEP-SEND", nil)
	h.set(send)
	f.step()
	cards, _ = mustInteractions(t, f.n)
	sendID := cards[0]["card"].(string)
	if _, st := f.n.moltenClaim(sendID); st != claimOK {
		t.Fatalf("claim %v", st)
	}
	bulk := make([]any, 257)
	for i := range bulk {
		bulk[i] = shellItem(fmt.Sprintf("b-%d", i), fmt.Sprintf("BULK-%d", i), nil)
	}
	h.set(bulk...)
	f.step()
	if _, st := f.n.moltenClaim(sendID); st != claimBusy {
		t.Fatalf("sending card was evicted: %v", st)
	}
	f.n.moltenRelease(sendID)
}

func TestMoltenOnceOnlyTTL(t *testing.T) {
	f, d := moltenReady(t)
	start := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	f.n.now = func() time.Time { return start }
	h := &snapHold{}
	item := shellItem("turn-9:host:1", secretCmd, nil)
	show(t, f, d, h, item)
	cards, _ := mustInteractions(t, f.n)
	id := cards[0]["card"].(string)
	onStatus(d, moltenspec.Spec().Enums.InteractionAccepted)
	if _, err := interact(f.n, id, "approve", nil); err != nil {
		t.Fatal(err)
	}
	h.clear()
	f.step()
	h.set(item)
	f.step()
	res, err := interact(f.n, id, "approve", nil)
	assertGone(t, res, err)
	if respondCalls(d) != 1 {
		t.Fatalf("rebuilt inside the TTL: %d", respondCalls(d))
	}
	f.n.now = func() time.Time { return start.Add(moltenCardTTL + time.Minute) }
	f.step()
	cards, _ = mustInteractions(t, f.n)
	if cards[0]["card"] != id || !hasAction(cards[0], "approve") {
		t.Fatalf("not answerable again: %#v", cards[0]["card"])
	}
	if _, err := interact(f.n, id, "approve", nil); err != nil {
		t.Fatal(err)
	}
	if respondCalls(d) != 2 {
		t.Fatalf("calls %d", respondCalls(d))
	}
}

func TestMoltenCallStuck(t *testing.T) {
	if !moltenCallStuck(rpc.ErrTransport) || !moltenCallStuck(fmt.Errorf("wrap: %w", rpc.ErrDecode)) || !moltenCallStuck(&rpc.Error{Status: 500, Code: "internal"}) || !moltenCallStuck(fmt.Errorf("%w: ListSessions answer", rpc.ErrAnswerTooLarge)) {
		t.Fatal("a request that may have left was treated as local")
	}
	for _, err := range []error{nil, rpc.ErrUnavailable, rpc.ErrPeer, rpc.ErrNotAllowed, rpc.ErrTooLarge, rpc.ErrHandshake, rpc.ErrVersion, rpc.ErrSnapshotTooLarge} {
		if moltenCallStuck(err) {
			t.Fatalf("pre-write stuck: %v", err)
		}
	}
}

func TestMoltenTransportTombstone(t *testing.T) {
	cases := []struct {
		name  string
		reply rpctest.Reply
	}{
		{"drop", rpctest.Reply{Drop: true}},
		{"http", rpctest.Reply{Status: 500, Code: "internal"}},
		{"decode", rpctest.Reply{ContentType: "text/plain", Body: []byte("nope")}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, d := moltenReady(t)
			h := &snapHold{}
			show(t, f, d, h, shellItem("turn-9:host:1", secretCmd, nil))
			cards, _ := mustInteractions(t, f.n)
			id := cards[0]["card"].(string)
			d.On(rpc.RespondToInteraction(), func(rpctest.Call) rpctest.Reply { return c.reply })
			_, err := interact(f.n, id, "approve", nil)
			if code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "may have gone out") {
				t.Fatalf("%v", err)
			}
			res, err := interact(f.n, id, "approve", nil)
			assertGone(t, res, err)
			if respondCalls(d) != 1 {
				t.Fatalf("calls %d", respondCalls(d))
			}
		})
	}
}

func TestMoltenPreWriteReleases(t *testing.T) {
	f, d := moltenReady(t)
	h := &snapHold{}
	show(t, f, d, h, shellItem("turn-9:host:1", secretCmd, nil))
	cards, _ := mustInteractions(t, f.n)
	id := cards[0]["card"].(string)
	rec, st := f.n.moltenClaim(id)
	if st != claimOK {
		t.Fatalf("claim %v", st)
	}
	b, _ := f.n.moltenBundle()
	cl, _ := f.n.moltenClient()
	sent, err := f.n.moltenPost(context.Background(), cl, b, rec, map[string]any{"blob": strings.Repeat("x", 300<<10)}, Caller{}, "approve")
	if sent || err == nil || strings.Contains(err.Error(), "may have gone out") || strings.Contains(err.Error(), "gone") {
		t.Fatalf("sent %v err %v", sent, err)
	}
	f.n.moltenRelease(id)
	onStatus(d, moltenspec.Spec().Enums.InteractionAccepted)
	if _, err := interact(f.n, id, "approve", nil); err != nil {
		t.Fatal(err)
	}
	if respondCalls(d) != 1 {
		t.Fatalf("calls %d", respondCalls(d))
	}
}

func TestMoltenFormFields(t *testing.T) {
	schema := `{"type":"object","properties":{"city":{"type":"string","enum":["a","b"]},"n":{"type":"integer"},"ok":{"type":"boolean"},"x":{"type":"number"}},"required":["city"]}`
	f, d := moltenReady(t)
	h := &snapHold{}
	show(t, f, d, h, map[string]any{
		"interactionId": "form-1", "turnId": "turn-9",
		"mcpElicitation": map[string]any{"requestedSchemaJson": schema, "message": "Where?"},
	})
	cards, _ := mustInteractions(t, f.n)
	fields := fieldMap(t, cards[0])
	if fields["说明"]["value"] != "Where?" {
		t.Fatalf("说明 %#v", fields["说明"])
	}
	city, _ := fields["city"]["value"].(string)
	if !strings.Contains(city, "字符串") || !strings.Contains(city, "必填") || !strings.Contains(city, "a") || !strings.Contains(city, "b") {
		t.Fatalf("city %q", city)
	}
	n, _ := fields["n"]["value"].(string)
	if !strings.Contains(n, "整数") || strings.Contains(n, "必填") {
		t.Fatalf("n %q", n)
	}
	ok, _ := fields["ok"]["value"].(string)
	if !strings.Contains(ok, "布尔") {
		t.Fatalf("ok %q", ok)
	}
	_ = d
}

func TestMoltenFormReencoded(t *testing.T) {
	schema := `{"type":"object","properties":{"city":{"type":"string","enum":["a","b"]},"n":{"type":"integer"},"ok":{"type":"boolean"},"x":{"type":"number"}},"required":["city"]}`
	f, d := moltenReady(t)
	h := &snapHold{}
	show(t, f, d, h, map[string]any{
		"interactionId": "form-1", "turnId": "turn-9",
		"mcpElicitation": map[string]any{"requestedSchemaJson": schema, "message": "Where?"},
	})
	cards, _ := mustInteractions(t, f.n)
	card := cards[0]["card"].(string)
	onStatus(d, moltenspec.Spec().Enums.InteractionAccepted)
	raw := `{"id":"mol1","card":"` + card + `","decision":"accept","content":{"x" : 1.5, "city" : "a", "ok" : true, "n" : 2}}`
	if _, err := f.n.Do(context.Background(), Caller{}, "cursor.interaction.respond", []byte(raw)); err != nil {
		t.Fatal(err)
	}
	body := string(d.CallsTo(rpc.RespondToInteraction())[0].Body)
	if !strings.Contains(body, `"city":"a"`) || strings.Contains(body, `"city" :`) || !strings.Contains(body, `"n":2`) || !strings.Contains(body, `"x":1.5`) {
		t.Fatalf("%s", body)
	}
}

func TestMoltenAskEscapesText(t *testing.T) {
	f, d := moltenReady(t)
	h := &snapHold{}
	show(t, f, d, h, askItem("ask-1", map[string]any{
		"title": "标\u202e题",
		"questions": []any{map[string]any{
			"id": "q1", "prompt": "左\u202e右",
			"options": []any{map[string]any{"id": "a", "label": "选\u202e项"}},
		}},
	}))
	asks := asksOf(t, f.n)
	if len(asks) != 1 {
		t.Fatal("ask missing")
	}
	title, _ := asks[0]["title"].(string)
	qs := asMaps(t, asks[0]["questions"])
	prompt, _ := qs[0]["prompt"].(string)
	opts := asMaps(t, qs[0]["options"])
	label, _ := opts[0]["label"].(string)
	for _, text := range []string{title, prompt, label} {
		if !strings.Contains(text, `\u{202E}`) || strings.ContainsRune(text, '\u202e') {
			t.Fatalf("text %q", text)
		}
	}
	if opts[0]["id"] != "a" || qs[0]["id"] != "q1" {
		t.Fatalf("ids changed %#v %#v", qs[0]["id"], opts[0]["id"])
	}
	card, _ := asks[0]["tool_call_id"].(string)
	onStatus(d, moltenspec.Spec().Enums.InteractionAccepted)
	res, err := call(t, f.n, "cursor.ask.respond", `{"id":"mol1","tool_call_id":"`+card+`","answers":{"q1":["a"]}}`)
	if err != nil || res.(map[string]bool)["answered"] != true {
		t.Fatalf("%v %#v", err, res)
	}
}

func TestMoltenDigestRefreshesCard(t *testing.T) {
	f, d := moltenReady(t)
	h := &snapHold{}
	show(t, f, d, h, shellItem("turn-9:host:1", "one", nil))
	cards, _ := mustInteractions(t, f.n)
	h.set(shellItem("turn-9:host:1", "two", nil))
	onStatus(d, moltenspec.Spec().Enums.InteractionAccepted)
	_, err := interact(f.n, cards[0]["card"].(string), "approve", nil)
	if code(err) != protocol.CodeBadRequest || !strings.Contains(err.Error(), "changed") || respondCalls(d) != 0 {
		t.Fatalf("%v calls %d", err, respondCalls(d))
	}
	again, _ := mustInteractions(t, f.n)
	if fieldMap(t, again[0])["命令"]["value"] != "two" {
		t.Fatalf("page kept the old command: %#v", fieldMap(t, again[0])["命令"])
	}
}

func TestMoltenClaimBusy(t *testing.T) {
	f, d := moltenReady(t)
	h := &snapHold{}
	show(t, f, d, h, shellItem("turn-9:host:1", secretCmd, nil))
	cards, _ := mustInteractions(t, f.n)
	id := cards[0]["card"].(string)
	var start, done sync.WaitGroup
	start.Add(1)
	got := [2]claimState{}
	for i := range got {
		done.Add(1)
		go func(i int) {
			defer done.Done()
			start.Wait()
			_, got[i] = f.n.moltenClaim(id)
		}(i)
	}
	start.Done()
	done.Wait()
	ok, busy := 0, 0
	for _, st := range got {
		switch st {
		case claimOK:
			ok++
		case claimBusy:
			busy++
		}
	}
	if ok != 1 || busy != 1 {
		t.Fatalf("claims %v", got)
	}
	f.n.moltenRelease(id)
	_ = d
}

func TestMoltenMcpObjectEscape(t *testing.T) {
	t.Run("bidi value", func(t *testing.T) {
		f, d := moltenReady(t)
		h := &snapHold{}
		show(t, f, d, h, execItem("m1", "AGENT_HOST_APPROVAL_OPERATION_TYPE_MCP", "mcp", map[string]any{
			"name": "docs", "toolName": "search", "destructiveHint": false,
			"args": map[string]any{
				"meta": map[string]any{"q": "左\u202e右"},
				"tags": []any{"a", "选\u202e项"},
			},
		}))
		cards, raw := mustInteractions(t, f.n)
		if !json.Valid([]byte(raw)) {
			t.Fatal("conversation.read did not encode")
		}
		if !strings.Contains(raw, `\u{202E}`) || strings.ContainsRune(raw, '\u202e') {
			t.Fatal("the object argument was not escaped on the page")
		}
		if !hasAction(cards[0], "approve") {
			t.Fatal("a safely escaped object was refused")
		}
		for _, field := range asMaps(t, cards[0]["fields"]) {
			switch field["value"].(type) {
			case map[string]any, []any:
				b, err := json.Marshal(field["value"])
				if err != nil || !json.Valid(b) {
					t.Fatalf("raw field %v", field["label"])
				}
			}
		}
		_ = d
	})
}

func TestMoltenFrameUnknownKeyLocalOnly(t *testing.T) {
	f, d := moltenReady(t)
	h := &snapHold{}
	item := shellItem("turn-9:host:1", secretCmd, nil)
	show(t, f, d, h, item)
	d.On(rpc.WatchSessionInteractions(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Body: map[string]any{
			"snapshot": map[string]any{"interactions": []any{item}},
			"extra":    true,
		}}
	})
	f.step()
	cards, raw := mustInteractions(t, f.n)
	assertLocalOnly(t, cards[0])
	if strings.Contains(raw, secretCmd) {
		t.Fatal("an unrecognized frame stayed approvable")
	}
	onStatus(d, moltenspec.Spec().Enums.InteractionAccepted)
	_, err := interact(f.n, cards[0]["card"].(string), "approve", nil)
	if code(err) != protocol.CodeUnsupported || respondCalls(d) != 0 {
		t.Fatalf("%v calls %d", err, respondCalls(d))
	}
}

func TestMoltenShownLiteral(t *testing.T) {
	const literal = "a<b>c&d"
	t.Run("mcp object", func(t *testing.T) {
		f, d := moltenReady(t)
		h := &snapHold{}
		show(t, f, d, h, execItem("m1", "AGENT_HOST_APPROVAL_OPERATION_TYPE_MCP", "mcp", map[string]any{
			"name": "docs", "toolName": "search", "destructiveHint": false,
			"args": map[string]any{"meta": map[string]any{"q": literal}},
		}))
		cards, raw := mustInteractions(t, f.n)
		if !hasAction(cards[0], "approve") {
			t.Fatalf("object was refused: %s", raw)
		}
		meta := fieldMap(t, cards[0])["meta"]
		obj, ok := meta["value"].(map[string]any)
		if !ok || obj["q"] != literal {
			t.Fatalf("meta %#v", meta["value"])
		}
		b, err := json.Marshal(meta["value"])
		if err != nil || !json.Valid(b) {
			t.Fatalf("raw field %s %v", b, err)
		}
		_ = d
	})
	t.Run("decision extra", func(t *testing.T) {
		f, d := moltenReady(t)
		h := &snapHold{}
		show(t, f, d, h, queryItem("image-1", "generateImageRequestQuery", map[string]any{
			"description":     "a cat",
			"referenceImages": []any{literal, "左\u202e右"},
		}))
		cards, raw := mustInteractions(t, f.n)
		if !hasAction(cards[0], "approve") {
			t.Fatalf("extra was refused: %s", raw)
		}
		field := fieldMap(t, cards[0])["参考图"]
		got, _ := field["value"].(string)
		if !strings.Contains(got, literal) || strings.Contains(got, `\u003c`) || strings.Contains(got, `\u003e`) || strings.Contains(got, `\u0026`) {
			t.Fatalf("shown %q", got)
		}
		if !strings.Contains(got, `\u{202E}`) || strings.ContainsRune(got, '\u202e') || field["escaped"] != true {
			t.Fatalf("escaped flag %#v value %q", field["escaped"], got)
		}
		if !json.Valid([]byte(got)) {
			t.Fatalf("not json: %q", got)
		}
		_ = d
	})
	t.Run("big integer", func(t *testing.T) {
		const n = "9007199254740993"
		f, d := moltenReady(t)
		h := &snapHold{}
		show(t, f, d, h, execItem("m1", "AGENT_HOST_APPROVAL_OPERATION_TYPE_MCP", "mcp", map[string]any{
			"name": "docs", "toolName": "search", "destructiveHint": false,
			"args": map[string]any{"n": json.Number(n)},
		}))
		cards, _ := mustInteractions(t, f.n)
		if fieldMap(t, cards[0])["n"]["value"] != n || !hasAction(cards[0], "approve") {
			t.Fatalf("%#v", fieldMap(t, cards[0])["n"])
		}
		_ = d
	})
}

func TestMoltenDuplicateKeyLocalOnly(t *testing.T) {
	cases := []struct {
		name string
		item any
	}{
		{"mcp nested", json.RawMessage(`{"interactionId":"m-dup","turnId":"turn-9","execApproval":{"operation":{"type":"AGENT_HOST_APPROVAL_OPERATION_TYPE_MCP","mcp":{"name":"docs","toolName":"search","destructiveHint":false,"args":{"outer":{"k":1,"k":2}}}}}}`)},
		{"form", map[string]any{
			"interactionId": "form-dup", "turnId": "turn-9",
			"mcpElicitation": map[string]any{
				"message":             "Where?",
				"requestedSchemaJson": `{"type":"object","properties":{"city":{"type":"string"},"city":{"type":"number"}},"required":["city"]}`,
			},
		}},
		{"shell object", json.RawMessage(`{"interactionId":"sh-dup","turnId":"turn-9","execApproval":{"operation":{"type":"AGENT_HOST_APPROVAL_OPERATION_TYPE_SHELL","shell":{"command":"echo one","command":"echo two","workingDirectory":"/tmp/work","timeout":30000,"reason":"need network","isSandboxEnabled":false,"isSandboxAvailable":true,"canAllowlist":false,"notAllowedCommands":[]}}}}`)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if raw, ok := c.item.(json.RawMessage); ok && !json.Valid(raw) {
				t.Fatal("fixture is not json")
			}
			f, d := moltenReady(t)
			h := &snapHold{}
			show(t, f, d, h, c.item)
			cards, _ := mustInteractions(t, f.n)
			assertLocalOnly(t, cards[0])
			onStatus(d, moltenspec.Spec().Enums.InteractionAccepted)
			_, err := interact(f.n, cards[0]["card"].(string), "approve", nil)
			if code(err) != protocol.CodeUnsupported || respondCalls(d) != 0 {
				t.Fatalf("%v calls %d", err, respondCalls(d))
			}
		})
	}
}

func TestMoltenDuplicateJSONKeysTruncated(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		dup     bool
		wantErr bool
	}{
		{name: "cut", raw: `{"a":`, wantErr: true},
		{name: "open", raw: `{`, wantErr: true},
		{name: "nested cut", raw: `{"a":{"b":`, wantErr: true},
		{name: "ok", raw: `{"a":1}`},
		{name: "dup", raw: `{"a":1,"a":2}`, dup: true},
		{name: "nested dup", raw: `{"a":{"b":1,"b":2}}`, dup: true},
		{name: "array reuse", raw: `[{"a":1},{"a":2}]`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dup, err := duplicateJSONKeys([]byte(c.raw))
			if c.wantErr {
				if err == nil || dup {
					t.Fatalf("dup %v err %v", dup, err)
				}
				return
			}
			if err != nil || dup != c.dup {
				t.Fatalf("dup %v err %v", dup, err)
			}
		})
	}
}

func TestMoltenDuplicateDirectKeys(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		dup     bool
		wantErr bool
	}{
		{name: "wrapper", raw: `{"interactions":[{"interactionId":"a"}],"interactions":[{"interactionId":"b"}]}`, dup: true},
		{name: "nested", raw: `{"interactions":[{"k":1,"k":2}]}`},
		{name: "top nested", raw: `{"snapshot":{"interactions":[{"k":1,"k":2}]}}`},
		{name: "cut", raw: `{"a":`, wantErr: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dup, err := duplicateDirectKeys([]byte(c.raw))
			if c.wantErr {
				if err == nil || dup {
					t.Fatalf("dup %v err %v", dup, err)
				}
				return
			}
			if err != nil || dup != c.dup {
				t.Fatalf("dup %v err %v", dup, err)
			}
		})
	}
}

func TestMoltenWrapperDuplicateKeyLocalOnly(t *testing.T) {
	shell, err := json.Marshal(shellItem("turn-9:host:1", secretCmd, nil))
	if err != nil {
		t.Fatal(err)
	}
	closed := func(t *testing.T, body string) {
		t.Helper()
		if !json.Valid([]byte(body)) {
			t.Fatal("fixture is not json")
		}
		f, d := moltenReady(t)
		d.On(rpc.WatchSessionInteractions(), func(rpctest.Call) rpctest.Reply {
			return rpctest.Reply{Body: json.RawMessage(body)}
		})
		awaiting(d)
		f.step()
		cards, raw := mustInteractions(t, f.n)
		assertLocalOnly(t, cards[0])
		if strings.Contains(raw, secretCmd) {
			t.Fatal("a repeated key stayed approvable")
		}
		onStatus(d, moltenspec.Spec().Enums.InteractionAccepted)
		_, err := interact(f.n, cards[0]["card"].(string), "approve", nil)
		if code(err) != protocol.CodeUnsupported || respondCalls(d) != 0 {
			t.Fatalf("%v calls %d", err, respondCalls(d))
		}
	}
	t.Run("interactions", func(t *testing.T) {
		closed(t, `{"snapshot":{"interactions":[{"interactionId":"other"}],"interactions":[`+string(shell)+`]}}`)
	})
	t.Run("snapshot", func(t *testing.T) {
		closed(t, `{"snapshot":{"interactions":[{"interactionId":"other"}]},"snapshot":{"interactions":[`+string(shell)+`]}}`)
	})
	t.Run("nested stays", func(t *testing.T) {
		const bad = `{"interactionId":"m-dup","turnId":"turn-9","execApproval":{"operation":{"type":"AGENT_HOST_APPROVAL_OPERATION_TYPE_MCP","mcp":{"name":"docs","toolName":"search","destructiveHint":false,"args":{"outer":{"k":1,"k":2}}}}}}`
		body := `{"snapshot":{"interactions":[` + bad + `,` + string(shell) + `]}}`
		if !json.Valid([]byte(body)) {
			t.Fatal("fixture is not json")
		}
		f, d := moltenReady(t)
		d.On(rpc.WatchSessionInteractions(), func(rpctest.Call) rpctest.Reply {
			return rpctest.Reply{Body: json.RawMessage(body)}
		})
		awaiting(d)
		f.step()
		cards, raw := mustInteractions(t, f.n)
		if len(cards) != 2 || !strings.Contains(raw, secretCmd) {
			t.Fatalf("a repeat inside one item closed the frame: %s", raw)
		}
		var shellCard, localCard map[string]any
		for _, c := range cards {
			if c["local_only"] == true {
				localCard = c
				continue
			}
			shellCard = c
		}
		if localCard == nil || shellCard == nil || !hasAction(shellCard, "approve") || fieldMap(t, shellCard)["命令"]["value"] != secretCmd {
			t.Fatalf("%#v", cards)
		}
	})
}

func TestMoltenSendingSurvivesUnlist(t *testing.T) {
	f, d := moltenReady(t)
	h := &snapHold{}
	show(t, f, d, h, shellItem("turn-9:host:1", secretCmd, nil))
	cards, _ := mustInteractions(t, f.n)
	id := cards[0]["card"].(string)
	if _, st := f.n.moltenClaim(id); st != claimOK {
		t.Fatalf("claim %v", st)
	}
	onSessions(d)
	f.step()
	if _, st := f.n.moltenClaim(id); st != claimBusy {
		t.Fatalf("sending card left with the session: %v", st)
	}
	f.n.moltenRelease(id)
	for i := 0; i < moltenOmitPolls; i++ {
		f.step()
	}
	if _, st := f.n.moltenClaim(id); st != claimMissing {
		t.Fatalf("released card stayed: %v", st)
	}
}

// A question answered on the phone tells every subscriber at once. The
// event names the card and not the question.
func TestMoltenAskRespondEmitsAnswered(t *testing.T) {
	f, d := moltenReady(t)
	h := &snapHold{}
	show(t, f, d, h, askItem("ask-1", map[string]any{
		"title": "Pick one",
		"questions": []any{map[string]any{
			"id": "q1", "prompt": "Which?",
			"options": []any{
				map[string]any{"id": "a", "label": "Alpha"},
				map[string]any{"id": "b", "label": "Beta"},
			},
		}},
	}))
	asks := asksOf(t, f.n)
	if len(asks) != 1 {
		t.Fatalf("asks %#v", asks)
	}
	card, _ := asks[0]["tool_call_id"].(string)
	onStatus(d, moltenspec.Spec().Enums.InteractionAccepted)
	if _, err := call(t, f.n, "cursor.ask.respond", `{"id":"mol1","tool_call_id":"`+card+`","answers":{"q1":["a"]}}`); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, ev := range f.n.Events.Recent("mol1", 20) {
		raw := string(ev.Data)
		if strings.Contains(raw, `"action":"answered"`) && strings.Contains(raw, card) {
			found = true
			if strings.Contains(raw, "Which?") || strings.Contains(raw, "Alpha") {
				t.Fatalf("answered event carried the question: %s", raw)
			}
		}
	}
	if !found {
		t.Fatal("a successful answer did not emit answered")
	}
}

func TestMoltenAskKeepsLongText(t *testing.T) {
	f, d := moltenReady(t)
	h := &snapHold{}
	prompt := strings.Repeat("p", 20000)
	opts := make([]any, 40)
	for i := range opts {
		opts[i] = map[string]any{"id": fmt.Sprintf("o%02d", i), "label": "label-" + strings.Repeat("L", 40)}
	}
	show(t, f, d, h, askItem("ask-long", map[string]any{
		"title": "Long",
		"questions": []any{map[string]any{
			"id": "q1", "prompt": prompt, "allowMultiple": false, "options": opts,
		}},
	}))
	asks := asksOf(t, f.n)
	if len(asks) != 1 {
		t.Fatalf("asks %#v", asks)
	}
	qs := asMaps(t, asks[0]["questions"])
	gotOpts := asMaps(t, qs[0]["options"])
	if asks[0]["oversize"] == true || qs[0]["prompt"] != prompt || len(gotOpts) != 40 || gotOpts[39]["label"] != "label-"+strings.Repeat("L", 40) {
		t.Fatalf("long ask title %v prompt %d opts %d", asks[0]["title"], len(fmt.Sprint(qs[0]["prompt"])), len(gotOpts))
	}

	f, d = moltenReady(t)
	h = &snapHold{}
	many := make([]any, maxAskQuestions+1)
	for i := range many {
		many[i] = map[string]any{
			"id": fmt.Sprintf("q%02d", i), "prompt": "secret-prompt",
			"options": []any{map[string]any{"id": "a", "label": "secret-label"}},
		}
	}
	show(t, f, d, h, askItem("ask-over", map[string]any{"title": "secret-title", "questions": many}))
	asks = asksOf(t, f.n)
	raw, _ := json.Marshal(asks)
	if len(asks) != 1 || asks[0]["oversize"] != true || asks[0]["title"] != nil && asks[0]["title"] != "" || strings.Contains(string(raw), "secret") {
		t.Fatalf("oversize %s", raw)
	}
}

// A card or question the computer settled, or one never seen, answers a
// late reply with resolved and sends nothing.
func TestMoltenAnswerGoneResolved(t *testing.T) {
	f, d := moltenReady(t)
	h := &snapHold{}
	show(t, f, d, h, shellItem("turn-9:host:1", "ls", nil), askItem("ask-g", map[string]any{
		"title": "Pick one",
		"questions": []any{map[string]any{
			"id": "q1", "prompt": "Which?",
			"options": []any{map[string]any{"id": "a", "label": "Alpha"}},
		}},
	}))
	cards, _ := mustInteractions(t, f.n)
	card := cards[0]["card"].(string)
	asks := asksOf(t, f.n)
	ask, _ := asks[0]["tool_call_id"].(string)
	h.clear()
	f.step()
	res, err := interact(f.n, card, "approve", nil)
	assertGone(t, res, err)
	res, err = interact(f.n, "mizzzzzzzzzzzzzzzzzzzzzz", "reject", nil)
	assertGone(t, res, err)
	res, err = call(t, f.n, "cursor.ask.respond", `{"id":"mol1","tool_call_id":"`+ask+`","answers":{"q1":["a"]}}`)
	if err != nil {
		t.Fatal(err)
	}
	if m, ok := res.(map[string]any); ok {
		assertGone(t, m, nil)
	} else if raw, _ := json.Marshal(res); !strings.Contains(string(raw), `"resolved":true`) {
		t.Fatalf("question answered after it left: %s", raw)
	}
	if respondCalls(d) != 0 {
		t.Fatalf("sent %d answers to what was gone", respondCalls(d))
	}
}

// The card Cursor 3.32.25 shows for a tool of a server in the user's own
// configuration, as its daemon sent it: no destructive mark, the name is
// the provider and the tool joined, and three fields about the allowlist.
const realMCPCard = `{"interactionId":"turn-9:host:1","turnId":"turn-9","execApproval":{"toolCallId":"0_tool_90df91e6","operation":{"type":"AGENT_HOST_APPROVAL_OPERATION_TYPE_MCP","mcp":{"name":"user-pulse-collections-collection_search","toolName":"collection_search","providerIdentifier":"user-pulse-collections","args":{"limit":1,"query":"tether"},"reason":"MCP tool: collection_search","canAllowlist":true,"allowlistEntry":"user-pulse-collections:collection_search"}},"offeredAllowlistEntries":["user-pulse-collections:collection_search"]}}`

func TestRealMCPCardAnswerable(t *testing.T) {
	f, d := moltenReady(t)
	h := &snapHold{}
	show(t, f, d, h, json.RawMessage(realMCPCard))
	cards, raw := mustInteractions(t, f.n)
	if cards[0]["kind"] != "mcp" || cards[0]["local_only"] == true || !hasAction(cards[0], "approve") || !hasAction(cards[0], "reject") {
		t.Fatalf("%s", raw)
	}
	for _, want := range []string{`"user-pulse-collections"`, `"collection_search"`, `"tether"`, "MCP tool: collection_search"} {
		if !strings.Contains(raw, want) {
			t.Fatalf("no %s in %s", want, raw)
		}
	}
	if strings.Contains(raw, "user-pulse-collections-collection_search") || strings.Contains(raw, "破坏性") {
		t.Fatalf("%s", raw)
	}
	tbl := f.n.moltenCards()
	tbl.mu.Lock()
	row := tbl.by[cards[0]["card"].(string)]
	tbl.mu.Unlock()
	if row == nil || row.mcp == nil || row.mcp.server != "pulse-collections" || row.mcp.tool != "collection_search" || row.mcp.destructive {
		t.Fatalf("%+v", row)
	}
}

func TestMCPCardUnknownFieldLocalOnly(t *testing.T) {
	for name, extra := range map[string]any{
		"unknown":        map[string]any{"later": "x"},
		"hook":           map[string]any{"hookSource": map[string]any{"name": "h"}},
		"computer use":   map[string]any{"computerUseApp": map[string]any{"name": "a"}},
		"allowlist type": map[string]any{"canAllowlist": "yes"},
		"allowlist null": map[string]any{"canAllowlist": nil},
		"reason type":    map[string]any{"reason": 1},
		"long reason":    map[string]any{"reason": strings.Repeat("a", 4001)},
		"escaped reason": map[string]any{"reason": strings.Repeat("\u202e", 1000)},
		"card total": map[string]any{
			"reason": strings.Repeat("a", 3900), "source": strings.Repeat("b", 3900),
			"smartModeApprovalReason": strings.Repeat("c", 3900),
			"args":                    map[string]any{"x": strings.Repeat("d", 3900), "y": strings.Repeat("e", 3900)},
		},
	} {
		t.Run(name, func(t *testing.T) {
			detail := map[string]any{"name": "user-docs-search", "toolName": "search", "providerIdentifier": "user-docs"}
			for k, v := range extra.(map[string]any) {
				detail[k] = v
			}
			f, d := moltenReady(t)
			h := &snapHold{}
			show(t, f, d, h, execItem("m1", "AGENT_HOST_APPROVAL_OPERATION_TYPE_MCP", "mcp", detail))
			cards, _ := mustInteractions(t, f.n)
			assertLocalOnly(t, cards[0])
		})
	}
}

func TestMCPCardRepeatedFieldLocalOnly(t *testing.T) {
	for _, field := range []string{`"reason":"a","reason":"b"`, `"canAllowlist":true,"canAllowlist":false`, `"allowlistEntry":"a","allowlistEntry":"b"`, `"source":"a","source":"b"`} {
		f, d := moltenReady(t)
		h := &snapHold{}
		show(t, f, d, h, json.RawMessage(`{"interactionId":"m1","turnId":"turn-9","execApproval":{"operation":{"type":"AGENT_HOST_APPROVAL_OPERATION_TYPE_MCP","mcp":{"name":"user-docs-search","toolName":"search","providerIdentifier":"user-docs",`+field+`}}}}`))
		cards, _ := mustInteractions(t, f.n)
		assertLocalOnly(t, cards[0])
	}
}

// What the card shows as the server, and whether the agent that started
// the conversation may answer it, both follow the provider.
func TestMCPCardServerFollowsProvider(t *testing.T) {
	n, _ := newDelegateNode(t, "docs/search")
	ws := t.TempDir()
	b := moltenspec.Spec()
	for _, tc := range []struct {
		name, detail      string
		service, provider string
		delegable         bool
	}{
		{"user server", `{"name":"user-docs-search","toolName":"search","providerIdentifier":"user-docs"}`, "user-docs", "", true},
		{"marked safe", `{"name":"user-docs-search","toolName":"search","providerIdentifier":"user-docs","destructiveHint":false}`, "user-docs", "", true},
		{"empty extras", `{"name":"user-docs-search","toolName":"search","providerIdentifier":"user-docs","reason":null,"source":null,"allowlistEntry":null}`, "user-docs", "", true},
		{"destructive", `{"name":"user-docs-search","toolName":"search","providerIdentifier":"user-docs","destructiveHint":true}`, "user-docs", "", false},
		{"project server", `{"name":"project-0-ws-docs-search","toolName":"search","providerIdentifier":"project-0-ws-docs"}`, "project-0-ws-docs", "", false},
		{"name says user", `{"name":"user-docs-search","toolName":"search","providerIdentifier":"plugin-x-docs"}`, "user-docs-search", "plugin-x-docs", false},
		{"no provider", `{"name":"user-docs-search","toolName":"search"}`, "user-docs-search", "", false},
		{"title only", `{"name":"user-docs-search","toolTitle":"search","providerIdentifier":"user-docs"}`, "user-docs-search", "user-docs", false},
		{"other tool", `{"name":"user-docs-fetch","toolName":"fetch","providerIdentifier":"user-docs"}`, "user-docs", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := parseMCP(&b, "i1", "d1", json.RawMessage(tc.detail))
			if p.local || p.mcp == nil {
				t.Fatalf("%+v", p)
			}
			shown := map[string]string{}
			for _, f := range p.view.Fields {
				shown[f.Label] = f.Value
			}
			if shown["服务"] != tc.service || shown["提供者"] != tc.provider {
				t.Fatalf("shows %v", shown)
			}
			if got := n.delegable(moltenAskInfo(&moltenCard{local: p.local, mcp: p.mcp}), ws); got != tc.delegable {
				t.Fatalf("delegable %v, mcp %+v", got, p.mcp)
			}
		})
	}
}

func TestParseMCPKeepsStructured(t *testing.T) {
	for _, tc := range []struct {
		name, provider, server string
		destructive            any
	}{
		{"safe", "user-docs", "docs", false},
		{"destructive", "user-docs", "docs", true},
		{"no mark", "user-docs", "docs", nil},
		{"project server", "project-0-ws-docs", "", false},
		{"bare prefix", "user-", "", false},
		{"no provider", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, d := moltenReady(t)
			h := &snapHold{}
			detail := map[string]any{
				"name": tc.provider + "-search", "toolName": "search", "toolTitle": "Search docs",
				"args": map[string]any{"q": "x"},
			}
			if tc.provider != "" {
				detail["providerIdentifier"] = tc.provider
			}
			if tc.destructive != nil {
				detail["destructiveHint"] = tc.destructive
			}
			show(t, f, d, h, execItem("m1", "AGENT_HOST_APPROVAL_OPERATION_TYPE_MCP", "mcp", detail))
			cards, _ := mustInteractions(t, f.n)
			tbl := f.n.moltenCards()
			tbl.mu.Lock()
			row := tbl.by[cards[0]["card"].(string)]
			tbl.mu.Unlock()
			if row == nil || row.mcp == nil || row.mcp.server != tc.server || row.mcp.tool != "search" || row.mcp.destructive != (tc.destructive == true) {
				t.Fatalf("%+v", row)
			}
		})
	}
	f, d := moltenReady(t)
	h := &snapHold{}
	show(t, f, d, h, shellItem("turn-9:host:1", "ls", nil))
	cards, _ := mustInteractions(t, f.n)
	tbl := f.n.moltenCards()
	tbl.mu.Lock()
	defer tbl.mu.Unlock()
	if row := tbl.by[cards[0]["card"].(string)]; row == nil || row.mcp != nil {
		t.Fatalf("a shell card carries MCP fields: %+v", row)
	}
}
