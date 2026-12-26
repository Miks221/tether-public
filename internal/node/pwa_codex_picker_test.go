//go:build uicheck

package node

import (
	"encoding/json"
	"testing"

	"github.com/Miks221/tether-public/internal/capability"
)

func TestPWACodexThirdPartyPicker(t *testing.T) {
	p := pairedHostsPage(t)
	newModelHosts(p, map[string]map[string]any{"codex.models": {hostCodexA: map[string]any{
		"models": []any{
			map[string]any{"id": "blue/alpha", "display": "Alpha", "efforts": []string{"low", "max", "ultra"}},
			map[string]any{"id": "green/alpha", "display": "Alpha", "efforts": []string{"low", "max", "ultra"}},
		},
		"current": map[string]string{"model_id": "blue/alpha", "effort": "low"},
	}}})
	p.open("#/codex/" + hostCodexA)
	p.openModelChoice("model-chip")
	p.until("both providers", `["blue/alpha","green/alpha"].every(x=>document.querySelector("#model-dialog .model-choices").textContent.includes(x))`, uiWait)
	p.pickModel("green/alpha", false)
	p.pickModel("ultra", true)
	p.click("done", "#model-dialog .dialog-actions .btn", "完成")
	p.until("chosen model", noModelDialog+` && `+chipIs("model-chip", "green/alpha · 超高", true)+` && `+chipFlat("model-chip"), uiWait)
	p.sendText("namespaced model")
	a := p.wantAction("codex.conversation.send", "id", hostCodexA)
	if a.args["model"] != "green/alpha" || a.args["effort"] != "ultra" {
		t.Fatal(a.args)
	}
}

func TestPWACodexQuestionPicker(t *testing.T) {
	p := pairedHostsPage(t)
	p.grants([]capability.Action{capability.CodexInteractionRespond}, nil)
	p.open("#/codex/" + hostCodexA)
	card := codexAskCard{ToolCallID: "test-form", Kind: "question", Questions: []codexQuestion{
		{Prompt: "Theme", Options: []AskOption{{ID: "1", Label: "Light — bright"}, {ID: "2", Label: "Dark — dim"}}},
		{Prompt: "Note", Other: true},
	}}
	p.emit(hostCodexA, map[string]any{"type": "codex", "ask": card})
	p.until("no skip or other on closed question", `document.querySelector("#asks .ask-question:not([hidden])")?.textContent.includes("Dark — dim") && !document.querySelector("#asks .ask-skip, #asks .ask-question:not([hidden]) .ask-other")`, uiWait)
	p.click("second option", "#asks .ask-option", "Dark — dim")
	p.until("note", `!!document.querySelector("#asks .ask-question:not([hidden]) .ask-other-text")`, uiWait)
	p.fill("note", "#asks .ask-other-text", "fixture note")
	p.emit(hostCodexA, map[string]any{"type": "codex", "ask": card})
	p.click("submit", "#asks .ask-go", "提交")
	a := p.wantAction("codex.interaction.respond", "tool_call_id", "test-form")
	b, _ := json.Marshal(a.args["answers"])
	if string(b) != `[{"option_ids":["2"],"text":""},{"option_ids":[],"text":"fixture note"}]` || a.args["option_id"] != nil {
		t.Fatalf("%s", b)
	}
}
