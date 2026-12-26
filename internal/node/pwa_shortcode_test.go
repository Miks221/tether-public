//go:build uicheck

package node

import "testing"

// A leading shortcode is shown on the model chip as it is typed, marked,
// and dropped from the send. Undo sends the line as typed. The next line
// keeps the chip on that choice, the same way a pick from the dialog does.
func TestPWAShortcodeComposer(t *testing.T) {
	p := pairedHostsPage(t)
	newModelHosts(p, map[string]map[string]any{
		"cursor.models": {"": shortcodeModelsAnswer(uiConv), uiConv: shortcodeModelsAnswer(uiConv)},
	})
	p.open("#/c/" + uiConv)
	p.until("the model in use", chipIs("model-chip", "Synthetic Sonnet", false), uiWait)

	p.fill("shortcode", "#msg", "g47xhf 看下日志")
	p.until("the chip shows the code", chipIs("model-chip", "Grok 4.7 · 极高 · 更快", true)+` && !document.querySelector(".shortcode-mark").hidden && document.querySelector(".shortcode-code").textContent === "g47xhf"`, uiWait)
	p.click("undo", ".shortcode-undo", "")
	p.until("undo puts the model back", chipIs("model-chip", "Synthetic Sonnet", false)+` && !!document.querySelector(".shortcode-mark[hidden]")`, uiWait)
	p.click("send", ".composer .primary", "发送")
	if a := p.wantAction("conversation.send", "id", uiConv); a.args["text"] != "g47xhf 看下日志" || a.args["model"] != nil || a.args["effort"] != nil || a.args["fast"] != nil {
		t.Fatalf("undone send %+v", a.args)
	}
	p.until("the box is clear", `document.getElementById("msg").value === ""`, uiWait)

	p.fill("opus code", "#msg", "o55h hi")
	p.until("opus on the chip", chipIs("model-chip", "Claude Opus 5.5 · 高", true)+` && document.querySelector(".shortcode-code").textContent === "o55h"`, uiWait)
	p.click("send", ".composer .primary", "发送")
	if a := p.wantAction("conversation.send", "id", uiConv); a.args["text"] != "hi" || a.args["model"] != "claude-opus-5-5" || a.args["effort"] != "high" || a.args["fast"] != nil {
		t.Fatalf("opus send %+v", a.args)
	}
	p.until("the choice stays on the chip", toastHas("本轮起改用 Claude Opus 5.5 · 高，之后沿用")+` && `+chipIs("model-chip", "Claude Opus 5.5 · 高", false), uiWait)
	p.sendText("继续")
	if a := p.wantAction("conversation.send", "id", uiConv); a.args["text"] != "继续" || a.args["model"] != nil || a.args["effort"] != nil {
		t.Fatalf("the next send named %+v", a.args)
	}
	p.until("still opus", chipIs("model-chip", "Claude Opus 5.5 · 高", false)+` && !!document.querySelector(".shortcode-mark[hidden]")`, uiWait)

	p.fill("approve first", "#msg", "approve g47xhf 发给他")
	p.until("approve keeps the code marked", chipIs("model-chip", "Grok 4.7 · 极高 · 更快", true)+` && document.querySelector(".shortcode-code").textContent === "g47xhf"`, uiWait)
	p.click("send", ".composer .primary", "发送")
	if a := p.wantAction("conversation.send", "id", uiConv); a.args["text"] != "approve 发给他" || a.args["model"] != "grok-4.7" || a.args["effort"] != "xhigh" || a.args["fast"] != true {
		t.Fatalf("approve first %+v", a.args)
	}
	p.until("approve sent", `document.getElementById("msg").value === ""`, uiWait)

	p.fill("code first", "#msg", "g47xhf approve")
	p.until("the code is marked", chipIs("model-chip", "Grok 4.7 · 极高 · 更快", true)+` && !document.querySelector(".shortcode-mark").hidden && document.querySelector(".shortcode-code").textContent === "g47xhf"`, uiWait)
	p.click("send", ".composer .primary", "发送")
	if a := p.wantAction("conversation.send", "id", uiConv); a.args["text"] != "approve" || a.args["model"] != "grok-4.7" || a.args["effort"] != "xhigh" || a.args["fast"] != true {
		t.Fatalf("code first %+v", a.args)
	}
	p.clean("shortcode")
}

func shortcodeModelsAnswer(conv string) map[string]any {
	return map[string]any{
		"conversation": conv,
		"current":      map[string]any{"model_id": "synthetic-sonnet", "display": "Synthetic Sonnet", "max_mode": false, "auto": false},
		"multi_model":  false,
		"models": []map[string]any{
			{"id": "synthetic-sonnet", "display": "Synthetic Sonnet"},
			{"id": "grok-4.7", "display": "Grok 4.7", "efforts": []string{"low", "high", "xhigh"}, "default_effort": "high", "effort_param": "reasoning_effort", "fast": true},
			{"id": "claude-opus-5-5", "display": "Claude Opus 5.5", "efforts": []string{"low", "medium", "high"}, "default_effort": "high"},
		},
	}
}
