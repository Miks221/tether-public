package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func TestCLICodex(t *testing.T) {
	_, _, cfg := startCLINode(t)
	code, out, errOut := tether(t, "", "codex", "status", "--config", cfg)
	if code != 0 || !strings.Contains(out, "enabled     yes") || !strings.Contains(out, "installed   no") {
		t.Fatalf("status: exit %d\n%s%s", code, out, errOut)
	}
	code, _, errOut = tether(t, "", "codex", "list", "--config", cfg)
	if code == 0 || !strings.Contains(errOut, "Codex has not run") {
		t.Fatalf("list without Codex: exit %d %s", code, errOut)
	}
	for _, args := range [][]string{
		{"codex", "read", "--config", cfg},
		{"codex", "send", "--config", cfg, "hi"},
		{"codex", "new", "--config", cfg, "--prompt", "hi"},
		{"codex", "stop", "--config", cfg, "extra"},
		{"codex", "models", "--config", cfg, "extra"},
		{"codex", "fly"},
		{"codex"},
	} {
		if code, _, _ := tether(t, "", args...); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
}

// modelCall is what the command line asked a fake node.
type modelCall struct {
	Action string         `json:"action"`
	Args   map[string]any `json:"args"`
}

// runModelCLI runs tether with args (a command and its verb first) against
// a fake node that answers result, and returns what the node was asked.
func runModelCLI(t *testing.T, result string, args ...string) (modelCall, int, string, string) {
	t.Helper()
	var mu sync.Mutex
	var got modelCall
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/local/rpc" || r.Header.Get("Authorization") != "Bearer "+testToken {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		mu.Lock()
		_ = json.NewDecoder(r.Body).Decode(&got)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": json.RawMessage(result)})
	}))
	defer srv.Close()
	cfg, state := writeTestConfig(t, strings.TrimPrefix(srv.URL, "http://"))
	writeToken(t, state, testToken)
	var out, errOut bytes.Buffer
	code := run(append([]string{args[0], args[1], "--config", cfg}, args[2:]...), strings.NewReader(""), &out, &errOut)
	mu.Lock()
	defer mu.Unlock()
	return got, code, out.String(), errOut.String()
}

func TestCLICodexModels(t *testing.T) {
	got, code, out, errOut := runModelCLI(t, `{"sent":true,"turn_id":"turn-7"}`,
		"codex", "send", "--conversation", "c1", "--model", "gpt-6-astra", "--effort", "high", "run", "it")
	want := modelCall{Action: "codex.conversation.send", Args: map[string]any{"id": "c1", "text": "run it", "model": "gpt-6-astra", "effort": "high"}}
	if code != 0 || !reflect.DeepEqual(got, want) || !strings.Contains(out, "turn-7") {
		t.Fatalf("send: exit %d %+v\n%s%s", code, got, out, errOut)
	}
	got, code, out, errOut = runModelCLI(t, `{"continued":true,"turn_id":"turn-8"}`, "codex", "continue", "--conversation", "c1", "--effort", "high")
	if want := (modelCall{Action: "codex.conversation.continue", Args: map[string]any{"id": "c1", "effort": "high"}}); code != 0 || !reflect.DeepEqual(got, want) || !strings.Contains(out, "turn-8") {
		t.Fatalf("continue: exit %d %+v\n%s%s", code, got, out, errOut)
	}
	got, _, _, _ = runModelCLI(t, `{"sent":true}`, "codex", "send", "--conversation", "c1", "hi")
	if want := (modelCall{Action: "codex.conversation.send", Args: map[string]any{"id": "c1", "text": "hi"}}); !reflect.DeepEqual(got, want) {
		t.Fatalf("send without a model: %+v", got)
	}

	models := `{"current":{"model_id":"gpt-6-astra","effort":"xhigh"},"models":[` +
		`{"id":"gpt-6-astra","display":"GPT-6 Astra","efforts":["low","high"],"default_effort":"high"},` +
		`{"id":"gpt-old","display":"Old","efforts":[],"default_effort":"","hidden":true}]}`
	got, code, out, errOut = runModelCLI(t, models, "codex", "models", "--conversation", "c1")
	if want := (modelCall{Action: "codex.models", Args: map[string]any{"id": "c1"}}); code != 0 || !reflect.DeepEqual(got, want) {
		t.Fatalf("models: exit %d %+v %s", code, got, errOut)
	}
	for _, line := range []string{"next turn: model gpt-6-astra, effort xhigh", "GPT-6 Astra", "low high*", "Old (hidden)"} {
		if !strings.Contains(out, line) {
			t.Fatalf("models output lacks %q:\n%s", line, out)
		}
	}
	got, code, out, _ = runModelCLI(t, `{"models":[]}`, "codex", "models")
	if code != 0 || len(got.Args) != 0 || out != "no models\n" {
		t.Fatalf("models without a conversation: exit %d %+v %q", code, got, out)
	}
	if _, code, out, _ = runModelCLI(t, models, "codex", "models", "--json"); code != 0 || !strings.Contains(out, `"default_effort": "high"`) {
		t.Fatalf("models --json: exit %d %s", code, out)
	}
}

func TestCodexAnswerCLI(t *testing.T) {
	clearOriginEnv(t)
	got, code, out, errOut := runModelCLI(t, `{"answered":true}`, "codex", "answer", "--conversation", "c1", "--request", "call-1", "--option", "accept")
	want := modelCall{Action: "codex.interaction.respond", Args: map[string]any{"id": "c1", "tool_call_id": "call-1", "option_id": "accept"}}
	if code != 0 || !reflect.DeepEqual(got, want) || !strings.Contains(out, "answered") {
		t.Fatalf("exit %d %+v\n%s%s", code, got, out, errOut)
	}
	_, code, out, _ = runModelCLI(t, `{"answered":false,"resolved":true}`, "codex", "answer", "--conversation", "c1", "--request", "call-1", "--option", "decline")
	if code != 0 || !strings.Contains(out, "already answered") {
		t.Fatalf("resolved: exit %d %s", code, out)
	}
	for _, args := range [][]string{
		{"codex", "answer", "--conversation", "c1", "--request", "call-1"},
		{"codex", "answer", "--conversation", "c1", "--option", "accept"},
		{"codex", "answer", "--request", "call-1", "--option", "accept", "extra"},
	} {
		if code, _, _ := tether(t, "", args...); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
}

func TestCodexPickerAndNativeQueueCLI(t *testing.T) {
	clearOriginEnv(t)
	got, code, _, msg := runModelCLI(t, `{"answered":true}`, "codex", "answer", "--conversation", "c", "--request", "q", "--answers", `[{"option_ids":["2"]},{"text":"abc"}]`)
	if code != 0 || got.Action != "codex.interaction.respond" || got.Args["option_id"] != nil || len(got.Args["answers"].([]any)) != 2 {
		t.Fatalf("%+v: %v %s", got, code, msg)
	}
	_, code, out, msg := runModelCLI(t, `{"queued":true,"codex_queue":true,"item_id":"q"}`, "codex", "send", "--conversation", "c", "hello")
	if code != 0 || !strings.Contains(out, "queued by Codex") || strings.Contains(out, "sent:") {
		t.Fatalf("%d %s %s", code, out, msg)
	}
}
