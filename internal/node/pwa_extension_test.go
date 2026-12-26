//go:build uicheck

package node

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/protocol"
)

func TestPWADesktopRestartControls(t *testing.T) {
	page := pairedHostsPage(t)
	page.eval(`location.hash="#/tools/runtime"; true`)
	page.until("computer", `document.querySelector("#tools-group-runtime")?.checkVisibility()`, uiWait)
	page.click("select Codex", ".status-host-tabs button", "Codex")
	pressKey(page.cdpPage, "Escape", "Escape", 27)
	page.until("no mouse outline on Escape", `getComputedStyle(document.querySelector('.status-host-tabs [aria-selected=true]')).outlineStyle==="none"`, uiWait)
	pressKey(page.cdpPage, "Tab", "Tab", 9)
	page.until("keyboard focus is visible", `document.activeElement.matches(".status-host-tabs .status-tab:focus-visible") && getComputedStyle(document.activeElement).outlineStyle==="solid"`, uiWait)
	page.click("select Cursor", ".status-host-tabs button", "Cursor")
	page.until("patch collapsed", `document.querySelector(".patch-alert:not([open]) summary")?.checkVisibility() && !document.querySelector("[data-patch-apply]").checkVisibility()`, uiWait)
	page.click("expand patch", ".patch-alert summary", "")
	page.until("patch details", `document.querySelector("[data-patch-apply]").checkVisibility() && document.getElementById("patch-state").checkVisibility()`, uiWait)
	page.grants([]capability.Action{capability.CodexRestart, capability.KiroRestart, capability.DSHRestart, capability.AntigravityRestart}, nil)
	requests := make(chan string, 8)
	for _, host := range []string{"cursor", "codex", "kiro", "dsh", "antigravity"} {
		page.n.Handle(host+".restart", func(_ context.Context, _ Caller, args json.RawMessage) (any, error) {
			var request map[string]bool
			if json.Unmarshal(args, &request) != nil || (host != "cursor" && !request["confirm"]) {
				t.Errorf("missing confirmation: %s", host)
			}
			requests <- host
			return map[string]any{"restarted": true, "pid": 4242}, nil
		})
	}
	page.eval(`location.hash="#/tools/maintenance"; true`)
	page.until("maintenance", `document.querySelector("#tools-group-maintenance")?.checkVisibility()`, uiWait)
	page.click("restart request", "#tools-codex-restart", "")
	page.click("cancel", "dialog.confirm-dialog button", "取消")
	page.until("cancelled", `!document.querySelector("dialog[open]")`, uiWait)
	if len(requests) != 0 {
		t.Fatal("cancelled request reached node")
	}
	for _, host := range []string{"cursor", "codex", "kiro", "dsh", "antigravity"} {
		page.click("restart "+host, "#tools-"+host+"-restart", "")
		page.until("interruption warning", `document.getElementById("confirm-message")?.textContent.includes("会中断")`, uiWait)
		page.click("confirm", "dialog.confirm-dialog button", "确认重启")
		page.until("receipt", `document.querySelector("#tools-`+host+`-restart").dataset.state === "success"`, uiWait)
		select {
		case got := <-requests:
			if got != host {
				t.Fatalf("asked for %s, got %s", host, got)
			}
		default:
			t.Fatalf("missing restart: %s", host)
		}
	}
	page.clean("desktop restart controls")
}

type extensionNode struct {
	mu       sync.Mutex
	on       bool
	features map[string]string
	old      bool
	asked    []extensionAsk
}

type extensionAsk struct {
	Name    string `json:"name"`
	On      bool   `json:"on"`
	Restart bool   `json:"restart"`
}

func installExtensionNode(p *hostsPage) *extensionNode {
	x := &extensionNode{on: true, features: map[string]string{
		"molten-login":      "off",
		"token-deliver":     "applied",
		"molten-shortcode":  "off",
		"molten-model-chip": "needs-molten-shortcode",
	}}
	p.n.Handle("cursor.status", func(ctx context.Context, c Caller, raw json.RawMessage) (any, error) {
		res, err := p.n.cursorStatus(ctx, c, raw)
		if err != nil {
			return nil, err
		}
		b, err := json.Marshal(res)
		if err != nil {
			return nil, err
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			return nil, err
		}
		x.mu.Lock()
		defer x.mu.Unlock()
		if x.old {
			delete(m, "patch_extension")
			m["patch_features"] = map[string]string{"molten-login": x.features["molten-login"], "token-deliver": x.features["token-deliver"]}
		} else {
			m["patch_extension"] = x.on
			m["patch_features"] = maps.Clone(x.features)
		}
		m["resign"] = "ready"
		return m, nil
	})
	p.n.Handle("cursor.patch.feature", func(_ context.Context, _ Caller, raw json.RawMessage) (any, error) {
		var a extensionAsk
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, protocol.NewError(protocol.CodeBadRequest, "bad args")
		}
		x.mu.Lock()
		defer x.mu.Unlock()
		x.asked = append(x.asked, a)
		if a.Name == "extension" {
			x.on = a.On
			status := "off"
			if a.On {
				status = "on"
			}
			return map[string]any{"name": a.Name, "status": status, "restarted": false}, nil
		}
		if _, ok := x.features[a.Name]; !ok {
			return nil, protocol.NewError(protocol.CodeBadRequest, "unknown name")
		}
		status := "off"
		if a.On {
			status = "pending-restart"
		}
		x.features[a.Name] = status
		if a.Name == "molten-shortcode" {
			if a.On && x.features["molten-model-chip"] == "needs-molten-shortcode" {
				x.features["molten-model-chip"] = "off"
			}
		}
		return map[string]any{"name": a.Name, "status": status, "restarted": false}, nil
	})
	return x
}

func (x *extensionNode) calls() []extensionAsk {
	x.mu.Lock()
	defer x.mu.Unlock()
	return append([]extensionAsk(nil), x.asked...)
}

func (x *extensionNode) set(f func(*extensionNode)) {
	x.mu.Lock()
	defer x.mu.Unlock()
	f(x)
}

// refreshTools asks cursor.status again with the status card's button.
func refreshTools(p *hostsPage) {
	p.t.Helper()
	p.click("computer tab", ".settings-tabs button", "电脑")
	p.click("refresh status", "#tools-status .head button", "刷新")
	p.click("plugins tab", ".settings-tabs button", "插件")
}

func extensionRowState(name string) string {
	return `document.getElementById("patch-feature-state-` + name + `")?.textContent`
}

func TestPWAExtensionToggle(t *testing.T) {
	p := pairedHostsPage(t)
	x := installExtensionNode(p)
	p.grants([]capability.Action{capability.CursorPatchFeature}, nil)
	p.click("tools tab", "#tabs a", "设置")
	p.until("tools", `document.querySelector("#view h1")?.textContent === "设置"`, uiWait)
	refreshTools(p)

	// the switch and the four points, in the name table's order, with their states
	p.until("switch and four points", `(() => {
  const row = document.getElementById("patch-extension-row");
  const labels = [...document.querySelectorAll("#patch-feature-list .motion-setting-label")].map((e) => e.textContent).join(",");
  return document.getElementById("patch-features-title")?.textContent === "扩展能力"
    && row && !row.hidden && document.getElementById("patch-extension").getAttribute("aria-checked") === "true"
    && labels === "登录通道,热切换账号,短码切模型,模型按钮同步"
    && `+extensionRowState("molten-login")+` === "关"
    && `+extensionRowState("token-deliver")+` === "已开"
    && `+extensionRowState("molten-model-chip")+` === "先开短码切模型"
    && document.getElementById("patch-feature-token-deliver").getAttribute("aria-checked") === "true"
    && document.getElementById("patch-feature-molten-model-chip").getAttribute("role") === "switch"
    && document.getElementById("patch-features-hint").textContent.includes("tether devices grant")
    && document.getElementById("patch-features-hint").textContent.includes("cursor.patch.feature");
})()`, uiWait)
	p.clean("extension group shown")

	// each width and scheme: nothing sticks out, every control is a 44 px target
	out := screenshotDir(t)
	for _, scheme := range []string{"light", "dark"} {
		p.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": scheme}}})
		for _, w := range []int{390, 320} {
			p.viewport(w, 844)
			p.eval(`document.getElementById("patch-features").scrollIntoView({block:"center"}), true`)
			var issues []string
			for _, s := range p.layout(w) {
				if strings.Contains(s, "patch") || strings.Contains(s, "扩展") {
					issues = append(issues, s)
				}
			}
			var small []string
			p.evalInto(`[...document.querySelectorAll("#patch-features button")].filter((b) => b.getClientRects().length && (b.offsetWidth < 44 || b.offsetHeight < 44)).map((b) => b.id)`, &small)
			issues = append(issues, small...)
			var wide bool
			p.evalInto(`(() => { const r = document.getElementById("patch-features").getBoundingClientRect(); return r.right > window.innerWidth + 1 || r.left < -1; })()`, &wide)
			if wide {
				issues = append(issues, "#patch-features is wider than the screen")
			}
			if len(issues) > 0 {
				t.Fatalf("%s %d: %s", scheme, w, strings.Join(issues, "; "))
			}
			shootGroup(p, filepath.Join(out, "extension-"+scheme+"-"+strconv.Itoa(w)+".png"))
		}
	}
	p.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": "light"}}})
	p.viewport(390, 844)

	// ticking 短码切模型 asks the two sentences, then sends name=molten-shortcode
	p.click("tick shortcode", "#patch-feature-molten-shortcode", "")
	p.until("confirm", `(() => { const m = document.getElementById("confirm-message"); return !!m && m.textContent.includes("改电脑上的 Cursor 应用包") && m.textContent.includes("重签") && m.textContent.includes("正在生成的回复会中断"); })()`, uiWait)
	p.click("write without restart", "dialog.confirm-dialog button", "取消")
	p.until("shortcode pending", extensionRowState("molten-shortcode")+` === "已开，重启 Cursor 后生效" && document.getElementById("patch-feature-molten-shortcode").getAttribute("aria-checked") === "true"`, uiWait)
	p.until("chip no longer waits", extensionRowState("molten-model-chip")+` === "关"`, uiWait)
	if got := x.calls(); len(got) != 1 || got[0] != (extensionAsk{Name: "molten-shortcode", On: true}) {
		t.Fatalf("asked %+v", got)
	}

	// switching off greys the points and keeps their ticks
	p.click("switch off", "#patch-extension", "")
	p.until("confirm switch", `!!document.getElementById("confirm-message")`, uiWait)
	p.click("write switch", "dialog.confirm-dialog button", "取消")
	p.until("greyed", `(() => {
  const list = document.getElementById("patch-feature-list");
  const rows = [...list.querySelectorAll(".motion-setting-row")];
  return document.getElementById("patch-extension").getAttribute("aria-checked") === "false"
    && list.dataset.off === "true"
    && rows.length === 4 && rows.every((r) => getComputedStyle(r).opacity === "0.5")
    && [...list.querySelectorAll(".patch-check")].every((b) => b.getAttribute("aria-disabled") === "true")
    && document.getElementById("patch-feature-token-deliver").getAttribute("aria-checked") === "true"
    && document.getElementById("patch-feature-molten-shortcode").getAttribute("aria-checked") === "true"
    && document.getElementById("patch-extension-state").textContent.includes("已暂停");
})()`, uiWait)
	if got := x.calls(); len(got) != 2 || got[1] != (extensionAsk{Name: "extension", On: false}) {
		t.Fatalf("asked %+v", got)
	}
	shootGroup(p, filepath.Join(out, "extension-light-390-off.png"))
	// a greyed point says to turn the switch on first and sends nothing
	p.click("tap greyed", "#patch-feature-molten-login", "")
	p.until("switch first", toastHas("先打开上面的「扩展能力」总开关")+` && !document.querySelector("dialog[open]")`, uiWait)
	if got := x.calls(); len(got) != 2 {
		t.Fatalf("a greyed tap sent %+v", got[2:])
	}

	// the state a dependency still waits on
	x.set(func(x *extensionNode) { x.on, x.features["molten-model-chip"] = true, "needs-molten-shortcode" })
	refreshTools(p)
	p.until("needs text", extensionRowState("molten-model-chip")+` === "先开短码切模型" && document.getElementById("patch-feature-list").dataset.off === "false"`, uiWait)

	// a node from before the switch: no switch row, its two points act as on
	x.set(func(x *extensionNode) { x.old = true })
	refreshTools(p)
	p.until("old node", `(() => {
  const rows = document.querySelectorAll("#patch-feature-list .motion-setting-row");
  return document.getElementById("patch-extension-row").hidden
    && document.getElementById("patch-extension-hint").hidden
    && rows.length === 2
    && [...document.querySelectorAll("#patch-feature-list .patch-check")].every((b) => b.getAttribute("aria-disabled") === "false");
})()`, uiWait)
	p.clean("old node")
}

// shootGroup saves the 扩展能力 group as PNG, as wide as the card it sits
// in. The tools page scrolls inside the view, so the group is brought to the
// middle of the screen and cut out of the viewport.
func shootGroup(p *hostsPage, path string) {
	p.t.Helper()
	p.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": 0, "y": 0}) // no hover state in the shot
	p.eval(`document.getElementById("patch-features").scrollIntoView({block:"center"}), new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(() => r(true))))`)
	var box struct{ X, Y, W, H float64 }
	p.evalInto(`(() => {
  const g = document.getElementById("patch-features").getBoundingClientRect();
  const card = document.getElementById("tools-builtin").getBoundingClientRect();
  const top = Math.max(0, g.top - 16);
  return { X: card.left, Y: top, W: card.width, H: Math.min(innerHeight, g.bottom + 16) - top };
})()`, &box)
	var shot struct {
		Data string `json:"data"`
	}
	p.callInto("Page.captureScreenshot", map[string]any{"format": "png", "clip": map[string]any{"x": box.X, "y": box.Y, "width": box.W, "height": box.H, "scale": 1}}, &shot)
	raw, err := base64.StdEncoding.DecodeString(shot.Data)
	if err != nil {
		p.t.Fatalf("screenshot: %v", err)
	}
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		p.t.Fatal(err)
	}
}
