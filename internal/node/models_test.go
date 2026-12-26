package node

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/protocol"
)

// modelBridge is a window with c1 in front whose picker offers gpt-5 (the
// current one) and answers set_model with reply.
func modelBridge(t *testing.T, n *Node, setModel func(args json.RawMessage) (any, string)) *fakeBridge {
	t.Helper()
	fb, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{Workspace: "/C:/w/proj", WindowID: 1})
	if err != nil {
		t.Fatal(err)
	}
	fb.mu.Lock()
	fb.reply = func(op string, args json.RawMessage) (any, string) {
		switch op {
		case "open_conversation":
			var a struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(args, &a)
			go fb.send(BridgeState{Active: a.ID, InputReady: true, Focused: true})
		case "models":
			return map[string]any{
				"conversation": "c1",
				"current":      map[string]any{"model_id": "gpt-5", "display": "GPT-5", "max_mode": false, "auto": false},
				"models":       []map[string]any{{"id": "gpt-5", "display": "GPT-5"}, {"id": "opus-max", "display": "Opus", "max_only": true}},
			}, ""
		case "set_model":
			return setModel(args)
		}
		return map[string]bool{"done": true}, ""
	}
	fb.mu.Unlock()
	fb.send(BridgeState{Active: "c1", InputReady: true, Focused: true})
	waitFor(t, time.Second, func() bool {
		c := n.br.focused()
		return c != nil && c.snapshot().Active == "c1"
	})
	return fb
}

func TestModelActionsGoThroughTheBridge(t *testing.T) {
	n, logs := startBridgeNodeLogs(t)
	fb := modelBridge(t, n, func(args json.RawMessage) (any, string) {
		var a struct {
			ModelID string `json:"model_id"`
		}
		_ = json.Unmarshal(args, &a)
		switch a.ModelID {
		case "opus-max":
			return nil, "refused: max-only"
		case "old":
			return nil, "unsupported"
		}
		return map[string]any{"conversation": "c2", "model_id": a.ModelID, "max_mode": false}, ""
	})
	out, err := call(t, n, "cursor.models", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	if l := out.(ModelList); l.Conversation != "c1" || l.Current.ModelID != "gpt-5" || len(l.Models) != 2 || !l.Models[1].MaxOnly {
		t.Fatalf("models: %+v", l)
	}
	out, err = call(t, n, "cursor.model.select", `{"id":"c2","model_id":"default"}`)
	if err != nil {
		t.Fatal(err)
	}
	if raw, _ := json.Marshal(out); string(raw) != `{"conversation":"c2","model_id":"default","max_mode":false}` {
		t.Fatalf("select: %s", raw)
	}
	ops := fb.opList()
	if len(ops) != 3 || ops[0] != `models {"conversation":""}` || ops[1] != `open_conversation {"id":"c2"}` || ops[2] != `set_model {"conversation":"c2","model_id":"default"}` {
		t.Fatalf("ops %v", ops)
	}
	for args, want := range map[string]string{
		`{"model_id":"opus-max"}`:                         protocol.CodeBadRequest,
		`{"model_id":"old"}`:                              protocol.CodeUnsupported,
		`{"model_id":""}`:                                 protocol.CodeBadRequest,
		`{"model_id":"a b"}`:                              protocol.CodeBadRequest,
		`{"model_id":"gpt-5","id":"x y"}`:                 protocol.CodeBadRequest,
		`{"model_id":"` + strings.Repeat("m", 129) + `"}`: protocol.CodeBadRequest,
	} {
		if _, err := call(t, n, "cursor.model.select", args); code(err) != want {
			t.Fatalf("%s: %v, want %s", args, err, want)
		}
	}
	if len(fb.opList()) != 5 {
		t.Fatalf("malformed requests reached the bridge: %v", fb.opList())
	}
	if !strings.Contains(logs.String(), `"msg":"cursor model selected"`) {
		t.Fatal("a model pick is not logged")
	}
}

func TestModelActionsWithoutABridge(t *testing.T) {
	n := startBridgeNode(t)
	for _, a := range []string{"cursor.models", "cursor.model.select"} {
		if _, err := call(t, n, a, `{"model_id":"gpt-5"}`); code(err) != protocol.CodeUnavailable {
			t.Fatalf("%s without a window: %v", a, err)
		}
	}
	d := capability.DefaultSet()
	if !d[capability.CursorModels] || !d[capability.CursorModelSelect] {
		t.Fatal("the model actions belong to a new device's default set")
	}
}

// Efforts travel with the model list in the same shape Codex uses, and a
// pick can name one. A bad effort never reaches the bridge.
func TestCursorEffortOnTheModelListAndPick(t *testing.T) {
	n := startBridgeNode(t)
	fb, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{Workspace: "/C:/w/proj", WindowID: 1})
	if err != nil {
		t.Fatal(err)
	}
	fb.mu.Lock()
	fb.reply = func(op string, args json.RawMessage) (any, string) {
		switch op {
		case "models":
			return map[string]any{
				"conversation": "c1",
				"current":      map[string]any{"model_id": "grok-synth", "display": "Grok Synth", "max_mode": false, "auto": false, "effort": "low"},
				"models": []map[string]any{
					{"id": "gpt-5", "display": "GPT-5"},
					{"id": "grok-synth", "display": "Grok Synth", "efforts": []string{"low", "high"}, "default_effort": "high"},
				},
			}, ""
		case "set_model":
			var a struct {
				Effort string `json:"effort"`
			}
			_ = json.Unmarshal(args, &a)
			switch a.Effort {
			case "nope":
				return nil, "refused: unknown effort"
			case "max":
				return nil, "refused: effort needs max"
			case "zen":
				return nil, "refused: no effort choice"
			}
			return map[string]any{"conversation": "c1", "model_id": "grok-synth", "max_mode": false}, ""
		}
		return map[string]bool{"done": true}, ""
	}
	fb.mu.Unlock()
	fb.send(BridgeState{Active: "c1", InputReady: true, Focused: true})
	waitFor(t, time.Second, func() bool {
		c := n.br.focused()
		return c != nil && c.snapshot().Active == "c1"
	})
	out, err := call(t, n, "cursor.models", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	l := out.(ModelList)
	if l.Current.Effort != "low" || len(l.Models) != 2 || l.Models[0].Efforts == nil || len(l.Models[0].Efforts) != 0 || l.Models[0].DefaultEffort != "" ||
		l.Models[1].DefaultEffort != "high" || !slices.Equal(l.Models[1].Efforts, []string{"low", "high"}) {
		t.Fatalf("models: %+v", l)
	}
	if _, err := call(t, n, "cursor.model.select", `{"id":"c1","model_id":"grok-synth","effort":"high"}`); err != nil {
		t.Fatal(err)
	}
	before := len(fb.opList())
	for _, tc := range []struct{ args, text string }{
		{`{"model_id":"grok-synth","effort":"NOPE"}`, "invalid effort"},
		{`{"model_id":"grok-synth","effort":"way-too-long-value"}`, "invalid effort"},
		{`{"id":"c1","model_id":"grok-synth","effort":"nope"}`, "no such effort"},
		{`{"id":"c1","model_id":"grok-synth","effort":"max"}`, "needs Max Mode"},
		{`{"id":"c1","model_id":"grok-synth","effort":"zen"}`, "no reasoning effort"},
	} {
		_, err := call(t, n, "cursor.model.select", tc.args)
		if code(err) != protocol.CodeBadRequest || !strings.Contains(err.Error(), tc.text) {
			t.Fatalf("%s: %v", tc.args, err)
		}
	}
	ops := fb.opList()
	if ops[before-1] != `set_model {"conversation":"c1","effort":"high","model_id":"grok-synth"}` || len(ops) != before+3 {
		t.Fatalf("ops %v", ops)
	}
}
