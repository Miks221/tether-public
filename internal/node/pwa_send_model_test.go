//go:build uicheck

package node

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/protocol"
)

// The model of a send is chosen next to the send button of every host, from
// the host's own list (cursor.models, codex.models, kiro.models), and goes
// with the next send only. Every model, list and answer here is made up.

// modelHosts answers the hosts' model lists by conversation id ("" for a new
// conversation) and notes the sends and new conversations the page asks
// for. A refusal set for an action answers in place of its list, or of a
// send that names a model or an effort.
type modelHosts struct {
	mu      sync.Mutex
	refused map[string]error
}

func newModelHosts(p *hostsPage, lists map[string]map[string]any) *modelHosts {
	m := &modelHosts{refused: map[string]error{}}
	for action, byID := range lists {
		p.n.Handle(action, func(_ context.Context, _ Caller, raw json.RawMessage) (any, error) {
			var a struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(raw, &a); err != nil {
				return nil, err
			}
			if err := m.refusal(action); err != nil {
				return nil, err
			}
			if r, ok := byID[a.ID]; ok {
				return r, nil
			}
			return nil, protocol.NewError(protocol.CodeBadRequest, "no models for this synthetic conversation")
		})
	}
	for action, answer := range map[string]map[string]any{
		"conversation.send":       {"sent": true},
		"agent.continue":          {"sent": true},
		"conversation.new":        {},
		"codex.conversation.send": {"sent": true},
		"codex.conversation.new":  {"conversation": hostCodexA},
		"kiro.conversation.send":  {"sent": true},
	} {
		p.n.Handle(action, func(_ context.Context, _ Caller, raw json.RawMessage) (any, error) {
			var args map[string]any
			if err := json.Unmarshal(raw, &args); err != nil {
				return nil, err
			}
			p.rig.calls <- hostAction{action, args}
			if err := m.refusal(action); err != nil && (args["model"] != nil || args["effort"] != nil) {
				return nil, err
			}
			return answer, nil
		})
	}
	return m
}

func (m *modelHosts) refuse(action string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refused[action] = err
}

func (m *modelHosts) refusal(action string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.refused[action]
}

// codexModelsAnswer is a list as codex.models answers it, with the model in
// use (and its effort) when given; gpt-5-legacy is one Codex hides from its
// own picker.
func codexModelsAnswer(using, effort string) map[string]any {
	r := map[string]any{"models": []map[string]any{
		{"id": "gpt-6-astra", "display": "GPT-6 Astra", "efforts": []string{"low", "medium", "high"}, "default_effort": "medium"},
		{"id": "gpt-6-mini", "display": "GPT-6 Mini", "efforts": []string{"low", "medium"}, "default_effort": "low"},
		{"id": "gpt-5-legacy", "display": "GPT-5 Legacy", "efforts": []string{"medium"}, "default_effort": "medium", "hidden": true},
	}}
	if using != "" {
		current := map[string]any{"model_id": using}
		if effort != "" {
			current["effort"] = effort
		}
		r["current"] = current
	}
	return r
}

// cursorModelsAnswer is a list as cursor.models answers it: Auto is not in
// it, and a model only Max Mode runs is there to be shown, not offered.
func cursorModelsAnswer(conv string) map[string]any {
	return map[string]any{
		"conversation": conv,
		"current":      map[string]any{"model_id": "synthetic-sonnet", "display": "Synthetic Sonnet", "max_mode": false, "auto": false},
		"multi_model":  false,
		"models": []map[string]any{
			{"id": "synthetic-sonnet", "display": "Synthetic Sonnet"},
			{"id": "synthetic-opus-max", "display": "Synthetic Opus Max", "max_only": true},
			{"id": "synthetic-gpt", "display": "Synthetic GPT", "efforts": []string{"low", "high"}, "default_effort": "high", "fast": true, "default_fast": false},
		},
	}
}

func kiroModelsAnswer() map[string]any {
	return map[string]any{
		"models":  []map[string]any{{"id": "kiro-opus", "display": "Synthetic Kiro Opus"}, {"id": "kiro-sonnet", "display": "Synthetic Kiro Sonnet"}},
		"current": map[string]any{"model_id": "kiro-sonnet"},
	}
}

// modelOptionsJS is what the open model choice offers: the models' values
// ("-" for 默认 on a new conversation, "!" after one that is shown and not offered), then
// after "|" the effort levels, then the level the thumb sits on.
const modelOptionsJS = `((d) => {
  if (!d?.open) return "";
  const values = (sel) => [...d.querySelectorAll(sel)].map((b) => (b.dataset.value || "-") + (b.disabled ? "!" : "")).join(",");
  const range = d.querySelector(".effort-slider:not([hidden]) input");
  const stops = range?.dataset.stops || "";
  const at = range ? (stops.split(",")[Number(range.value)] || "") : "";
  return values(".model-choices .model-option") + "|" + stops + (range ? "|" + at : "");
})(document.getElementById("model-dialog"))`

const noModelDialog = `!document.querySelector("dialog[open]")`

// chipIs is a condition: the model chip id is shown with text, and a choice
// is made or not.
func chipIs(id, text string, chosen bool) string {
	return fmt.Sprintf(`((c) => !!c && !c.hidden && c.textContent === %s && c.dataset.chosen === "%t")(document.getElementById(%s))`, jsonString(text), chosen, jsonString(id))
}

// chipFlat is a condition: the chip has no fill and no focus ring, and the
// box around it is not darkened by the chip holding focus.
func chipFlat(id string) string {
	return fmt.Sprintf(`((c) => { const s = getComputedStyle(c); const bg = s.backgroundColor; const box = c.closest(".new-prompt, .composer"); return !!c && (bg === "rgba(0, 0, 0, 0)" || bg === "transparent") && s.outlineStyle === "none" && document.activeElement !== c && !!box && !box.matches(":focus-within"); })(document.getElementById(%s))`, jsonString(id))
}

// openModelChoice opens a model chip's list and waits for the host's answer.
func (p *hostsPage) openModelChoice(chip string) {
	p.t.Helper()
	p.click("model choice", "#"+chip, "")
	p.until("the host's models", `((s) => !!s && !s.textContent.startsWith("正在读取"))(document.querySelector("#model-dialog .model-load-state"))`, uiWait)
}

// pickModel takes a model of the open choice, or an effort.
func (p *hostsPage) pickModel(value string, effort bool) {
	p.t.Helper()
	if effort {
		raw := p.eval(`(() => {
		  const range = document.querySelector("#model-dialog .effort-slider:not([hidden]) input");
		  if (!range) return false;
		  const stops = (range.dataset.stops || "").split(",");
		  const i = stops.indexOf(` + jsonString(value) + ` || "-");
		  if (i < 0) return false;
		  range.value = String(i);
		  range.dispatchEvent(new Event("input", { bubbles: true }));
		  return true;
		})()`)
		if string(raw) != "true" {
			p.t.Fatalf("effort %s was not on the slider", value)
		}
		return
	}
	p.click("option "+value, `#model-dialog .model-choices .model-option[data-value="`+value+`"]`, "")
}

// shows waits for the open conversation's messages to include text.
func (p *hostsPage) shows(text string) {
	p.t.Helper()
	p.until("the conversation with "+text, `document.getElementById("thread")?.textContent.includes(`+jsonString(text)+`)`, uiWait)
}

func (p *hostsPage) sendText(text string) {
	p.t.Helper()
	p.fill("message", "#msg", text)
	p.click("send", ".composer .primary", "发送")
}

func addCodexBeta(p *hostsPage) {
	p.rig.mu.Lock()
	defer p.rig.mu.Unlock()
	p.rig.history[hostCodexB] = []db.Bubble{{ID: "u1", RowID: 1, Role: "user", Text: "synthetic codex beta question", CreatedAt: time.Now().UnixMilli() - 60_000}}
}

func TestPWASegmentsAndLongModel(t *testing.T) {
	p := pairedHostsPage(t)
	model := codexModelsAnswer("gpt-6-astra", "high")
	model["models"].([]map[string]any)[0]["display"] = "GPT-6.3 Astra · DeepSpaceCode UltraFast"
	newModelHosts(p, map[string]map[string]any{"codex.models": {hostCodexA: model}})
	p.desktop = true
	p.viewport(1060, 824)
	p.open("#/codex/" + hostCodexA)
	p.until("Codex placeholder", `document.getElementById("msg")?.placeholder === "发消息给 Codex"`, uiWait)
	for _, ui := range []string{"classic", "tone"} {
		if ui == "tone" {
			p.click("switch to Tone", "#ui-switch", "")
		}
		p.openModelChoice("model-chip")
		p.until("one line and one check "+ui, `(() => {
		 const q=s=>document.querySelector(s), label=q('.model-option[aria-selected=true] .model-option-label'), tick=q('.effort-stop.is-current');
		 if(!label || !tick || !label.textContent.includes('UltraFast'))return false;
		 const range=document.createRange();range.selectNodeContents(label);
		 const radius=e=>parseFloat(getComputedStyle(e).borderTopLeftRadius);
		 return range.getClientRects().length===1 && !q('.model-current') && !!q('.model-option[aria-selected=true] .model-check') && radius(tick)===6;
		})()`, uiWait)
		p.screenshot(filepath.Join(screenshotDir(t), "long-model-"+ui+".png"), 1060, 824)
		p.eval(`document.querySelector('#model-dialog').close(), true`)
		p.until("closed", `!document.querySelector('#model-dialog[open]')`, uiWait)
	}
}

func TestPWAModelKeyboardFocus(t *testing.T) {
	page := pairedHostsPage(t)
	newModelHosts(page, map[string]map[string]any{"codex.models": {hostCodexA: codexModelsAnswer("gpt-6-astra", "high")}})
	page.open("#/codex/" + hostCodexA)
	page.until("model ready", chipIs("model-chip", "GPT-6 Astra · 高", false), uiWait)
	for _, mode := range []string{"classic", "tone"} {
		if mode == "tone" {
			page.click("switch to Tone", "#ui-switch", "")
		}
		pressKey(page.cdpPage, "Tab", "Tab", 9)
		page.eval(`document.getElementById("model-chip").focus(); true`)
		page.until("model keyboard focus "+mode, `document.activeElement.matches("#model-chip:focus-visible") &&
		  getComputedStyle(document.activeElement).outlineWidth === "1px"`, uiWait)
		pressKey(page.cdpPage, "Enter", "Enter", 13)
		page.until("effort options "+mode, `!!document.querySelector("#model-dialog[open] .effort-stop.is-current")`, uiWait)
		page.eval(`document.querySelector("#model-dialog .effort-slider input").focus(); true`)
		page.until("keyboard focus follows the effort "+mode, `document.activeElement.matches(".effort-slider input:focus-visible") &&
		  getComputedStyle(document.querySelector(".effort-stop.is-current")).outlineWidth === "1px"`, uiWait)
		pressKey(page.cdpPage, "Escape", "Escape", 27)
		page.until("model dialog closes", noModelDialog, uiWait)
	}
}

func TestPWASendNamesTheModelChosen(t *testing.T) {
	p := pairedHostsPage(t)
	addCodexBeta(p)
	newModelHosts(p, map[string]map[string]any{
		"cursor.models": {uiConv: cursorModelsAnswer(uiConv)},
		"codex.models":  {hostCodexA: codexModelsAnswer("gpt-6-astra", "high"), hostCodexB: codexModelsAnswer("gpt-5-legacy", "")},
		"kiro.models":   {hostKiroA: kiroModelsAnswer(), hostKiroB: map[string]any{"models": []any{}}},
	})

	// The chip reads the current model and effort without making a send choice.
	p.open("#/codex/" + hostCodexA)
	p.until("the choice", chipIs("model-chip", "GPT-6 Astra · 高", false), uiWait)
	if n := p.asked("codex.models"); n != 1 {
		t.Fatalf("the current model was read %d times, want once", n)
	}
	p.openModelChoice("model-chip")
	// what the conversation uses is known; the model Codex hides is left out
	p.until("Codex's models, and the efforts of the one in use", modelOptionsJS+` === "gpt-6-astra,gpt-6-mini|low,medium,high|high"`, uiWait)
	p.until("what it uses now", chipIs("model-chip", "GPT-6 Astra · 高", false)+` && document.querySelector('#model-dialog .model-option[data-value="gpt-6-astra"][aria-selected="true"] .model-check') && !document.querySelector("#model-dialog .model-current") && !document.querySelector('#model-dialog .model-option[data-value=""]')`, uiWait)
	for _, width := range []int{320, 768} {
		p.viewport(width, 844)
		for _, issue := range p.layout(width) {
			t.Errorf("Codex's model choice at %d: %s", width, issue)
		}
		p.screenshot(filepath.Join(screenshotDir(t), fmt.Sprintf("model-choice-codex-%d.png", width)), width, 844)
	}
	p.viewport(390, 844)

	// a model and an effort; the efforts follow the model
	p.pickModel("gpt-6-mini", false)
	p.until("the efforts of the model chosen", modelOptionsJS+` === "gpt-6-astra,gpt-6-mini|low,medium|low"`, uiWait)
	p.pickModel("low", true)
	p.click("done", "#model-dialog .dialog-actions .btn", "完成")
	p.until("on the chip", noModelDialog+` && `+chipIs("model-chip", "GPT-6 Mini · 低", true)+` && `+chipFlat("model-chip"), uiWait)
	for _, width := range []int{320, 768} {
		p.viewport(width, 844)
		for _, issue := range p.layout(width) {
			t.Errorf("Codex's composer with a model chosen at %d: %s", width, issue)
		}
	}
	p.viewport(390, 844)
	p.sendText("synthetic message with a model")
	if a := p.wantAction("codex.conversation.send", "id", hostCodexA); a.args["model"] != "gpt-6-mini" || a.args["effort"] != "low" || a.args["text"] != "synthetic message with a model" {
		t.Fatalf("send %+v", a.args)
	}
	// Codex goes on with it: the choice is back to 不变, and shows what is used now
	p.until("sent, and back to 不变", toastHas("已发送 · 本轮起改用 GPT-6 Mini · 低，之后沿用")+` && `+chipIs("model-chip", "GPT-6 Mini · 低", false), uiWait)
	p.sendText("synthetic message without a model")
	if a := p.wantAction("codex.conversation.send", "id", hostCodexA); a.args["model"] != nil || a.args["effort"] != nil {
		t.Fatalf("the send after the one that named a model named %+v", a.args)
	}
	p.until("sent", `document.getElementById("msg").value === ""`, uiWait)

	// an effort alone; the list is kept a few minutes
	p.openModelChoice("model-chip")
	p.until("what it uses now, as the send left it", modelOptionsJS+` === "gpt-6-astra,gpt-6-mini|low,medium|low"`, uiWait)
	p.pickModel("medium", true)
	p.click("done", "#model-dialog .dialog-actions .btn", "完成")
	p.until("on the chip", noModelDialog+` && `+chipIs("model-chip", "力度 中", true), uiWait)
	p.sendText("synthetic message with an effort")
	if a := p.wantAction("codex.conversation.send", "id", hostCodexA); a.args["model"] != nil || a.args["effort"] != "medium" {
		t.Fatalf("send %+v", a.args)
	}
	p.until("back to 不变", chipIs("model-chip", "GPT-6 Mini · 中", false), uiWait)
	if n := p.asked("codex.models"); n != 1 {
		t.Fatalf("the model list was read %d times, want once", n)
	}

	// a conversation that uses a model Codex hides is offered that model
	p.open("#/codex/" + hostCodexB)
	p.shows("synthetic codex beta question")
	p.openModelChoice("model-chip")
	p.until("the hidden model in use is offered", modelOptionsJS+` === "gpt-6-astra,gpt-6-mini,gpt-5-legacy|medium|medium"`, uiWait)
	p.click("close", "#model-dialog .btn", "关闭模型选择")
	p.until("closed", noModelDialog+` && `+chipIs("model-chip", "GPT-5 Legacy", false), uiWait)

	// Kiro: models without efforts; the choice closes as soon as one is taken
	p.open("#/kiro/" + hostKiroA)
	p.shows("synthetic kiro question")
	p.openModelChoice("model-chip")
	p.until("Kiro's models", modelOptionsJS+` === "kiro-opus,kiro-sonnet|" && !document.getElementById("model-effort-head")`, uiWait)
	p.pickModel("kiro-opus", false)
	p.until("closed, on the chip", noModelDialog+` && `+chipIs("model-chip", "Synthetic Kiro Opus", true), uiWait)
	p.sendText("synthetic kiro message with a model")
	if a := p.wantAction("kiro.conversation.send", "id", hostKiroA); a.args["model"] != "kiro-opus" || a.args["effort"] != nil {
		t.Fatalf("send %+v", a.args)
	}
	p.until("back to 不变", toastHas("本轮起改用 Synthetic Kiro Opus，之后沿用")+` && `+chipIs("model-chip", "Synthetic Kiro Opus", false), uiWait)

	// a Kiro that offers no model says so
	p.open("#/kiro/" + hostKiroB)
	p.shows("synthetic kiro docs request")
	p.openModelChoice("model-chip")
	p.until("nothing to choose", modelOptionsJS+` === "|" && document.querySelector("#model-dialog .model-load-state").textContent === "Kiro 没有给出可选的模型"`, uiWait)
	p.click("close", "#model-dialog .btn", "关闭模型选择")
	p.until("closed", noModelDialog, uiWait)

	// Cursor: Auto and the models of its window; one only Max Mode runs is shown, not offered
	p.open("#/c/" + uiConv)
	p.shows(uiUser)
	p.openModelChoice("model-chip")
	p.until("Cursor's models", modelOptionsJS+` === "default,synthetic-sonnet,synthetic-opus-max!,synthetic-gpt|" && document.querySelector("#model-dialog .fast-row").hidden`, uiWait)
	p.pickModel("synthetic-gpt", false)
	p.until("its efforts", modelOptionsJS+` === "default,synthetic-sonnet,synthetic-opus-max!,synthetic-gpt|low,high|high" && (() => { const row = document.querySelector("#model-dialog .fast-row"); return !!row && !row.hidden && row.querySelector(".fast-switch")?.getAttribute("aria-checked") === "false"; })()`, uiWait)
	// effort and Fast are one group under the list; the head is a single line beside its note
	p.until("effort and Fast under the list", `((d) => {
  const s = d.querySelector(".model-settings"), h = d.querySelector(".effort-head");
  return !!s && !s.hidden && !!s.querySelector(".effort-head + .effort-slider + .fast-row") &&
    d.querySelector(".model-choices").getBoundingClientRect().bottom <= s.getBoundingClientRect().top &&
    h.getBoundingClientRect().height < 28 && !h.querySelector(".effort-readout").textContent.includes("高");
})(document.getElementById("model-dialog"))`, uiWait)
	for _, scheme := range []string{"light", "dark"} {
		p.scheme(scheme)
		p.shotFixed(filepath.Join(screenshotDir(t), "model-dialog-390-"+scheme+".png"), 390, 844)
	}
	p.scheme("light")
	p.viewport(390, 844)
	p.pickModel("high", true)
	p.click("done", "#model-dialog .dialog-actions .btn", "完成")
	p.until("on the chip", noModelDialog+` && `+chipIs("model-chip", "Synthetic GPT · 高", true), uiWait)
	for _, width := range []int{320, 768} {
		p.viewport(width, 844)
		for _, issue := range p.layout(width) {
			t.Errorf("Cursor's composer with a model chosen at %d: %s", width, issue)
		}
		p.screenshot(filepath.Join(screenshotDir(t), fmt.Sprintf("model-chip-cursor-%d.png", width)), width, 844)
	}
	p.viewport(390, 844)
	p.sendText("synthetic cursor message with a model")
	if a := p.wantAction("conversation.send", "id", uiConv); a.args["model"] != "synthetic-gpt" || a.args["effort"] != "high" {
		t.Fatalf("send %+v", a.args)
	}
	p.until("sent, and back to 不变", toastHas("已发送 · 本轮起改用 Synthetic GPT · 高，之后沿用")+` && `+chipIs("model-chip", "Synthetic GPT · 高", false), uiWait)

	// an effort alone: Cursor takes an effort only with its model, so the send names the one in use
	p.openModelChoice("model-chip")
	p.until("the efforts of the model in use", modelOptionsJS+` === "default,synthetic-sonnet,synthetic-opus-max!,synthetic-gpt|low,high|high"`, uiWait)
	p.pickModel("low", true)
	p.click("done", "#model-dialog .dialog-actions .btn", "完成")
	p.until("on the chip", noModelDialog+` && `+chipIs("model-chip", "力度 低", true), uiWait)
	p.sendText("synthetic cursor message with an effort")
	if a := p.wantAction("conversation.send", "id", uiConv); a.args["model"] != "synthetic-gpt" || a.args["effort"] != "low" {
		t.Fatalf("send with an effort alone %+v", a.args)
	}
	p.until("back to 不变", chipIs("model-chip", "Synthetic GPT · 低", false), uiWait)

	// 继续 names the model chosen too
	p.openModelChoice("model-chip")
	p.pickModel("default", false)
	p.until("Auto on the chip", noModelDialog+` && `+chipIs("model-chip", "Auto", true), uiWait)
	p.click("continue", ".composer .btn", "让它继续")
	if a := p.wantAction("agent.continue", "id", uiConv); a.args["model"] != "default" {
		t.Fatalf("continue %+v", a.args)
	}
	p.until("continued, and back to 不变", toastHas("已发送「继续」 · 本轮起改用 Auto，之后沿用")+` && `+chipIs("model-chip", "Auto", false), uiWait)
	p.noAction()
	p.clean("the model of a send")
}

// A model list the node will not give takes the choice away, one it cannot
// give now says so in the choice, and a model a host does not take leaves
// the message in the box.
func TestPWAModelChoiceGoesWhereRefused(t *testing.T) {
	p := pairedHostsPage(t)
	addCodexBeta(p)
	m := newModelHosts(p, map[string]map[string]any{
		"cursor.models": {uiConv: cursorModelsAnswer(uiConv), "": cursorModelsAnswer("")},
		"codex.models":  {hostCodexA: codexModelsAnswer("gpt-6-astra", "high"), hostCodexB: codexModelsAnswer("gpt-6-astra", "")},
		"kiro.models":   {hostKiroA: kiroModelsAnswer(), hostKiroB: kiroModelsAnswer()},
	})
	msgIs := func(text string) string { return `document.getElementById("msg").value === ` + jsonString(text) }

	// Codex cannot list its models now: the choice says so and stays.
	m.refuse("codex.models", protocol.NewError(protocol.CodeUnavailable, "Codex did not list its models in time; try again"))
	p.open("#/codex/" + hostCodexA)
	p.openModelChoice("model-chip")
	p.until("why", `((s) => s.textContent === "读不到模型列表：模型列表没能及时读到，再试一次；不选模型照样能发" && s.classList.contains("form-error"))(document.querySelector("#model-dialog .model-load-state"))`, uiWait)
	p.click("close", "#model-dialog .btn", "关闭模型选择")
	p.until("closed, the choice stays", noModelDialog+` && `+chipIs("model-chip", "默认", false), uiWait)

	// The Codex app does not take the model: nothing was sent, and the message and the choice stay.
	m.refuse("codex.models", nil)
	m.refuse("codex.conversation.send", protocol.NewError(protocol.CodeUnavailable, "the Codex app did not take the model or effort (synthetic reason); nothing was sent"))
	p.openModelChoice("model-chip")
	p.until("listed now", modelOptionsJS+` === "gpt-6-astra,gpt-6-mini|low,medium,high|high"`, uiWait)
	p.pickModel("gpt-6-mini", false)
	p.click("done", "#model-dialog .dialog-actions .btn", "完成")
	p.until("chosen", noModelDialog+` && `+chipIs("model-chip", "GPT-6 Mini", true), uiWait)
	p.sendText("synthetic message the app refuses")
	p.wantAction("codex.conversation.send", "id", hostCodexA)
	p.until("said why", toastHas("选的模型没被接受，没有发出去（the Codex app did not take the model or effort (synthetic reason); nothing was sent）：换一个，或不选模型再试"), uiWait)
	p.until("the message and the choice stay", msgIs("synthetic message the app refuses")+` && `+chipIs("model-chip", "GPT-6 Mini", true), uiWait)
	m.refuse("codex.conversation.send", nil)

	// Not granted: the choice says what to run on the computer and goes for this connection; sends name nothing.
	p.grants(nil, []capability.Action{capability.CodexModels})
	beforeRefusal := p.asked("codex.models")
	p.open("#/codex/" + hostCodexB)
	p.shows("synthetic codex beta question")
	p.until("what to run", toastHas("tether devices grant "+p.device+" codex.models")+` && document.getElementById("model-chip").hidden && `+noModelDialog, uiWait)
	p.sendText("synthetic message after the refusal")
	if a := p.wantAction("codex.conversation.send", "id", hostCodexB); a.args["model"] != nil || a.args["effort"] != nil {
		t.Fatalf("send %+v", a.args)
	}
	p.open("#/codex/" + hostCodexA)
	p.shows("synthetic codex question")
	p.until("no choice in the other Codex conversation either", `document.getElementById("model-chip").hidden`, uiWait)
	if n := p.asked("codex.models") - beforeRefusal; n != 1 {
		t.Fatalf("codex.models was sent %d times after access was refused, want once", n)
	}

	// A Kiro that offers tether no choice when the send comes: nothing was sent, and without the model it goes.
	m.refuse("kiro.conversation.send", protocol.NewError(protocol.CodeUnsupported, "this Kiro does not offer tether a choice of model; nothing was sent"))
	p.open("#/kiro/" + hostKiroA)
	p.shows("synthetic kiro question")
	p.openModelChoice("model-chip")
	p.pickModel("kiro-opus", false)
	p.until("chosen", noModelDialog+` && `+chipIs("model-chip", "Synthetic Kiro Opus", true), uiWait)
	p.sendText("synthetic kiro message the model refuses")
	p.wantAction("kiro.conversation.send", "id", hostKiroA)
	p.until("said", toastHas("这台电脑上的 Kiro 选不了模型，没有发出去：改回当前模型再发")+` && `+msgIs("synthetic kiro message the model refuses"), uiWait)
	p.openModelChoice("model-chip")
	p.pickModel("kiro-sonnet", false)
	p.until("当前模型", noModelDialog+` && `+chipIs("model-chip", "Synthetic Kiro Sonnet", false), uiWait)
	p.click("send without the model", ".composer .primary", "发送")
	if a := p.wantAction("kiro.conversation.send", "id", hostKiroA); a.args["model"] != nil || a.args["text"] != "synthetic kiro message the model refuses" {
		t.Fatalf("send %+v", a.args)
	}
	p.until("sent", toastHas("已发送")+` && `+msgIs(""), uiWait)

	// A node too old for kiro.models: the choice goes, and says why.
	m.refuse("kiro.models", protocol.NewError(protocol.CodeUnsupported, "synthetic: no kiro.models on this node"))
	p.open("#/kiro/" + hostKiroB)
	p.shows("synthetic kiro docs request")
	p.until("hidden, and why", toastHas("这台电脑还没打开 Kiro")+` && document.getElementById("model-chip").hidden && `+noModelDialog, uiWait)

	// Cursor: a model its window will not take from here is refused before anything is typed.
	m.refuse("conversation.send", protocol.NewError(protocol.CodeUnavailable, "send: refused: unknown model"))
	p.open("#/c/" + uiConv)
	p.shows(uiUser)
	p.openModelChoice("model-chip")
	p.pickModel("synthetic-gpt", false)
	p.click("done", "#model-dialog .dialog-actions .btn", "完成")
	p.until("chosen", noModelDialog+` && `+chipIs("model-chip", "Synthetic GPT", true), uiWait)
	p.sendText("synthetic cursor message the model refuses")
	p.wantAction("conversation.send", "id", uiConv)
	p.until("said why, and the line is back in the box", toastHas("选的模型没被接受，没有发出去（send: refused: unknown model）：换一个，或不选模型再试")+` && `+msgIs("synthetic cursor message the model refuses")+` && `+chipIs("model-chip", "Synthetic GPT", true)+` && !document.querySelector('#thread .bubble.user[data-echo]') && ![...document.querySelectorAll("#thread .bubble.user")].some((r) => r.textContent === "synthetic cursor message the model refuses")`, uiWait)

	// A Cursor patch too old to list models: the new conversation's choice goes, and says what to do.
	m.refuse("cursor.models", protocol.NewError(protocol.CodeUnsupported, "models: the Cursor bridge is older than this node; patch Cursor again and reload it"))
	p.click("back", "#view .head a", "返回")
	p.click("new tab", "#tabs a", "新对话")
	p.until("the new conversation's choice", chipIs("new-model-chip", "默认模型", false), uiWait)
	p.click("model choice", "#new-model-chip", "")
	p.until("hidden, and why", toastHas("电脑上的 tether 或 Cursor 补丁太旧，选不了模型")+` && document.getElementById("new-model-chip").hidden && `+noModelDialog, uiWait)
	p.noAction()
	p.clean("model choice refused")
}

func TestPWANewConversationNamesTheModelChosen(t *testing.T) {
	p := pairedHostsPage(t)
	p.grants([]capability.Action{capability.CodexConversationNew}, nil)
	m := newModelHosts(p, map[string]map[string]any{
		"cursor.models": {"": cursorModelsAnswer("")},
		"codex.models":  {"": codexModelsAnswer("", "")},
	})
	setHost := func(host string) {
		t.Helper()
		p.eval(`((s) => { s.value = ` + jsonString(host) + `; s.dispatchEvent(new Event("change", { bubbles: true })); return true; })(document.getElementById("new-host"))`)
	}
	asked := func(action string) hostAction {
		t.Helper()
		a := p.nextAction()
		if a.action != action {
			t.Fatalf("request %+v; want %s", a, action)
		}
		return a
	}
	p.click("new tab", "#tabs a", "新对话")
	p.until("new form", `!!document.getElementById("new-host")`, uiWait)

	// Cursor: the host's default unless a model is chosen.
	p.until("the choice", chipIs("new-model-chip", "默认模型", false), uiWait)
	p.fill("prompt", "#prompt", uiPrompt)
	p.click("new", ".new-chat-form button[type=submit]", "新开对话")
	if a := asked("conversation.new"); jsonOf(a.args) != `{"prompt":"synthetic new chat prompt"}` {
		t.Fatalf("new conversation asked as %s", jsonOf(a.args))
	}
	p.until("started", toastHas("已新开对话")+` && document.getElementById("prompt").value === ""`, uiWait)

	// what the window in front uses is not what a new conversation gets: nothing is said to be in use
	p.openModelChoice("new-model-chip")
	p.until("Cursor's models", modelOptionsJS+` === "-,default,synthetic-sonnet,synthetic-opus-max!,synthetic-gpt|" && !document.getElementById("model-dialog").textContent.includes("现在用")`, uiWait)
	p.pickModel("synthetic-gpt", false)
	p.until("its efforts", modelOptionsJS+` === "-,default,synthetic-sonnet,synthetic-opus-max!,synthetic-gpt|low,high|high"`, uiWait)
	p.pickModel("high", true)
	p.click("done", "#model-dialog .dialog-actions .btn", "完成")
	p.until("chosen", noModelDialog+` && `+chipIs("new-model-chip", "Synthetic GPT · 高", true)+` && `+chipFlat("new-model-chip"), uiWait)
	for _, width := range []int{320, 768} {
		p.viewport(width, 844)
		for _, issue := range p.layout(width) {
			t.Errorf("new conversation with a model chosen at %d: %s", width, issue)
		}
		p.screenshot(filepath.Join(screenshotDir(t), fmt.Sprintf("model-chip-new-%d.png", width)), width, 844)
	}
	p.viewport(390, 844)

	// only an agent window takes a model for a new chat: the page says so, and keeps the prompt and the choice
	m.refuse("conversation.new", protocol.NewError(protocol.CodeUnavailable, "new chat with a model needs a connected Cursor agent window; nothing was sent"))
	p.fill("prompt", "#prompt", uiPrompt)
	p.click("new with a model", ".new-chat-form button[type=submit]", "新开对话")
	if a := asked("conversation.new"); a.args["model"] != "synthetic-gpt" || a.args["effort"] != "high" {
		t.Fatalf("new conversation asked as %s", jsonOf(a.args))
	}
	p.until("said", toastHas("只有 Cursor 的 agent 窗口能给新对话指定模型")+` && document.getElementById("prompt").value === `+jsonString(uiPrompt)+` && `+chipIs("new-model-chip", "Synthetic GPT · 高", true), uiWait)
	m.refuse("conversation.new", nil)
	p.click("new with a model again", ".new-chat-form button[type=submit]", "新开对话")
	if a := asked("conversation.new"); jsonOf(a.args) != `{"effort":"high","model":"synthetic-gpt","prompt":"synthetic new chat prompt"}` {
		t.Fatalf("new conversation asked as %s", jsonOf(a.args))
	}
	p.until("started, and back to the default", chipIs("new-model-chip", "默认模型", false)+` && document.getElementById("prompt").value === ""`, uiWait)

	// Codex: a model and an effort for the first turn; the model Codex hides is left out.
	setHost("codex")
	p.until("Codex's form", `document.getElementById("ws").dataset.loading === "false" && document.getElementById("workspace-trigger").textContent.includes("Codex") && `+chipIs("new-model-chip", "默认模型", false), uiWait)
	p.click("folders", "#workspace-trigger", "")
	p.click("the folder", `.workspace-option[data-value="/synthetic/codex-app"]`, "")
	p.until("the folder chosen", `document.getElementById("ws").value === "/synthetic/codex-app"`, uiWait)
	p.openModelChoice("new-model-chip")
	p.until("Codex's models", modelOptionsJS+` === "-,gpt-6-astra,gpt-6-mini|"`, uiWait)
	p.pickModel("gpt-6-astra", false)
	p.until("its efforts", modelOptionsJS+` === "-,gpt-6-astra,gpt-6-mini|low,medium,high|medium"`, uiWait)
	p.pickModel("high", true)
	p.click("done", "#model-dialog .dialog-actions .btn", "完成")
	p.until("chosen", noModelDialog+` && `+chipIs("new-model-chip", "GPT-6 Astra · 高", true), uiWait)
	p.fill("prompt", "#prompt", uiPrompt)
	p.click("new Codex", ".new-chat-form button[type=submit]", "新开对话")
	if a := asked("codex.conversation.new"); jsonOf(a.args) != `{"effort":"high","model":"gpt-6-astra","prompt":"synthetic new chat prompt","workspace":"/synthetic/codex-app"}` {
		t.Fatalf("new Codex conversation asked as %s", jsonOf(a.args))
	}
	p.until("opened the new Codex thread", `location.hash === "#/codex/`+hostCodexA+`" && !!document.querySelector("#thread") && !document.querySelector(".launch-preview")`, uiWait)
	p.eval(`location.hash = "#/new"; true`)
	p.until("a fresh form has the default model", `!!document.querySelector("#view[data-page=new] #new-host") && document.getElementById("prompt")?.value === "" && `+still+` && `+chipIs("new-model-chip", "默认模型", false), uiWait)

	// Kiro lists models only for a conversation it has: a new one has no choice.
	setHost("kiro")
	p.until("Kiro's form", `document.getElementById("workspace-trigger").textContent.includes("Kiro") && !document.getElementById("new-model-chip")`, uiWait)
	p.noAction()
	p.clean("the model of a new conversation")
}

// A Cursor send shows the line on the right at once. The host writes that row
// after the turn has started, so 正在规划下一步 would otherwise be the
// first thing on screen. When the row arrives, even with different text, it
// takes the place of the line that was shown ahead of it.
func TestPWASendShowsTheLineOnTheRight(t *testing.T) {
	p := pairedHostsPage(t)
	newModelHosts(p, map[string]map[string]any{
		"cursor.models": {uiConv: cursorModelsAnswer(uiConv)},
	})
	const line = "synthetic line on the right"
	const stored = "synthetic line on the right, as the host stored it"
	echo := `(() => {
	  const row = document.querySelector('#thread .bubble.user[data-echo="1"]');
	  if (!row) return false;
	  const align = getComputedStyle(row).alignSelf.replace("flow-end", "flex-end");
	  return row.textContent === ` + jsonString(line) + ` && align === "flex-end" && document.getElementById("msg").value === "" && !document.getElementById("thread").textContent.includes(` + jsonString(stored) + `);
	})()`
	p.open("#/c/" + uiConv)
	p.settled()
	p.sendText(line)
	if a := p.wantAction("conversation.send", "id", uiConv); a.args["text"] != line {
		t.Fatalf("send %+v", a.args)
	}
	p.until("the line is on the right before the history has it", echo, uiWait)
	p.activity(uiConv, map[string]any{"kind": "working"})
	p.until("planning follows that line", echo+` && `+liveSays("正在规划下一步", "")+` && (() => {
	  const row = document.querySelector('#thread .bubble.user[data-echo="1"]');
	  const live = document.getElementById("live");
	  return row.getBoundingClientRect().bottom <= live.getBoundingClientRect().top + 1;
	})()`, uiWait)
	h := newUIHistory()
	h.bubbles[uiConv] = append(h.bubbles[uiConv], db.Bubble{ID: "u2", RowID: 4, Role: "user", Text: stored, CreatedAt: time.Now().UnixMilli()})
	p.n.SetHistory(h)
	hook(t, p.n, "stop", `{"conversation_id":"c-alpha","generation_id":"g-send","status":"completed","loop_count":0}`)
	p.until("the history's row replaces the line", `(() => {
	  const rows = [...document.querySelectorAll("#thread .bubble.user")].map((r) => r.textContent);
	  return !document.querySelector("#thread [data-echo]") && rows.filter((t) => t === `+jsonString(stored)+`).length === 1 && rows.includes(`+jsonString(uiUser)+`) && !rows.includes(`+jsonString(line)+`);
	})()`, uiWait)
}
