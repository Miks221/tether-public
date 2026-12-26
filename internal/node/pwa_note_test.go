//go:build uicheck

package node

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Miks221/tether-public/internal/identity"
)

func TestPWASelfNameDraftPreserved(tester *testing.T) {
	page := pairedHostsPage(tester)
	release := make(chan struct{}, 1)
	tester.Cleanup(func() { close(release) })
	var calls atomic.Int32
	page.n.Handle("device.rename", func(ctx context.Context, caller Caller, raw json.RawMessage) (any, error) {
		switch calls.Add(1) {
		case 1:
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		case 2:
			return nil, fmt.Errorf("synthetic rename failure")
		}
		return page.n.deviceRename(ctx, caller, raw)
	})
	page.navigate(page.url + "?ui=tone#/tools/device")
	page.until("rename button ready", `!!document.getElementById('self-name-edit')&&`+still, uiWait)
	page.click("edit synthetic name", "#self-name-edit", "")
	page.fill("first draft", "#self-note", "first synthetic name")
	page.click("save first draft", ".self-note-form [type=submit]", "")
	page.until("first save pending", `document.querySelector('.self-note-form [type=submit]').disabled`, uiWait)
	page.fill("newer draft", "#self-note", "newer synthetic name")
	pressKey(page.cdpPage, "Escape", "Escape", 27)
	page.holds("cannot discard an in-flight save", `!document.querySelector('.self-note-form').hidden&&document.getElementById('self-note').value==='newer synthetic name'`)
	release <- struct{}{}
	page.until("newer draft survives first result", `document.getElementById('self-device-label').textContent.startsWith('first synthetic name')&&document.getElementById('self-note').value==='newer synthetic name'&&!document.querySelector('.self-note-form').hidden&&!document.querySelector('.self-note-form [type=submit]').disabled`, uiWait)
	page.click("save newer draft", ".self-note-form [type=submit]", "")
	page.until("failure retains editable draft", `document.querySelector('#self-device .form-error').textContent==='没保存'&&document.getElementById('self-note').value==='newer synthetic name'&&!document.querySelector('.self-note-form').hidden&&!document.querySelector('.self-note-form [type=submit]').disabled`, uiWait)
	page.click("retry newer draft", ".self-note-form [type=submit]", "")
	page.until("retry finishes editing", `document.querySelector('.self-note-form').hidden&&document.getElementById('self-device-label').textContent.startsWith('newer synthetic name')&&!document.querySelector('#self-device .form-error').textContent`, uiWait)
	if calls.Load() != 3 {
		tester.Fatalf("unexpected rename count %d", calls.Load())
	}
	page.clean("inline device name")
}

// checkLayout measures the page at each width and restores a phone width.
func checkLayout(t *testing.T, p *cdpPage, widths ...int) {
	t.Helper()
	for _, w := range widths {
		p.viewport(w, 844)
		for _, issue := range p.layout(w) {
			t.Errorf("%d px: %s", w, issue)
		}
	}
	p.viewport(390, 844)
}

// TestPWAPairNote: the pairing page takes a note, lists it as 备注（短号）,
// and the tools page shows and renames this device.
func TestPWAPairNote(t *testing.T) {
	exe := findBrowser(t)
	n, logs := startBridgeNodeLogs(t)
	n.SetHistory(newUIHistory())
	srv := httptest.NewServer(n.rem)
	t.Cleanup(srv.Close)
	p := launchBrowser(t, exe).openPage(t)
	p.viewport(390, 844)
	p.navigate(srv.URL + "/")
	p.until("pairing page", `document.querySelector("#view h1")?.textContent === "配对这台设备" && document.querySelector('label[for="name"]')?.textContent === "备注" && document.getElementById("name")?.value === "手机"`, uiWait)
	p.fill("note", "#name", "书房")
	checkLayout(t, p, 390, 320)

	res, err := call(t, n, "pair.issue", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	p.fill("code", "#code", res.(map[string]any)["code"].(string))
	p.click("pair", "#view button[type=submit]", "配对")
	p.until("list", `location.hash === "#/" && document.getElementById("view")?.dataset.page === "list"`, uiWait)

	var id string
	for _, d := range n.rem.roster.List() {
		if d.Name == "书房" {
			id = d.ID
		}
	}
	short := identity.ShortIDs([]string{id})[id]
	if id == "" || len(short) != 4 {
		t.Fatalf("paired note: id %q short %q", id, short)
	}
	label := "书房（" + short + "）"
	p.click("settings", "#tabs a", "设置")
	p.click("devices", ".settings-tabs button", "设备")
	p.click("expand", "button", "展开")
	p.until("device list", `document.body.textContent.includes(`+jsonString(label)+`) && document.body.textContent.includes("本机") && document.body.textContent.includes(" · 手机")`, uiWait)
	checkLayout(t, p, 390, 320)

	p.click("this device tab", ".settings-tabs button", "本机")
	p.until("this device", `document.querySelector("#view h1")?.textContent === "设置" && document.getElementById("self-device-label")?.textContent === `+jsonString(label)+` && document.getElementById("self-device-id")?.textContent === `+jsonString(id)+` && !!document.querySelector('#self-device button[aria-label="复制编号"]') && document.querySelector('#self-device [type=submit]').hidden && !document.querySelector('.setting-item .hint')`, uiWait)
	checkLayout(t, p, 390, 320)
	p.until("maintenance keeps the restart action without the file search", `["cursor","codex","kiro","dsh","antigravity"].every(host=>document.getElementById("tools-"+host+"-restart")) && !document.querySelector("#tools-find, #find") && !document.getElementById("tools-group-maintenance").textContent.includes("找文件")`, uiWait)
	p.click("advance recent window", "#recent-hours", "8小时")
	p.until("updated recent window", `document.querySelector("#recent-hours > span")?.textContent === "24小时"`, uiWait)
	p.until("rename starts as an icon beside the name", `document.querySelector('.self-note-form').hidden&&document.querySelector('#self-name-edit .icon-pencil')&&!document.querySelector('#self-device label')`, uiWait)
	p.eval(`(() => {const label=document.getElementById('self-device-label');label.textContent='很长的设备名称'.repeat(10);label.title=label.textContent;return true;})()`)
	for _, mode := range []string{"classic", "tone"} {
		if mode == "tone" {
			p.click("readonly name in Tone", "#ui-switch", "")
		}
		for _, width := range []int{320, 390, 694, 1172} {
			p.desktop = width >= 960
			p.viewport(width, 822)
			p.eval(toneLayoutReady)
			p.until("long name stays inline", `(() => {
          const label=document.getElementById('self-device-label'),edit=document.getElementById('self-name-edit');
          const name=label.getBoundingClientRect(),icon=edit.getBoundingClientRect(),heading=document.querySelector('.self-name h2').getBoundingClientRect();
          const card=document.getElementById('self-device');
          return label.scrollWidth>label.clientWidth&&getComputedStyle(label).textOverflow==='ellipsis'&&label.title===label.textContent&&
            heading.right<name.left&&name.right<=icon.left&&name.top<icon.bottom&&icon.top<name.bottom&&
            icon.width>=44&&icon.height>=44&&card.scrollWidth<=card.clientWidth+1&&card.offsetHeight<=120;
        })()`, uiWait)
			if width == 694 || width == 390 {
				p.screenshot(filepath.Join(screenshotDir(t), fmt.Sprintf("device-name-%s-%d.png", mode, width)), width, 822)
			}
		}
	}
	p.click("restore classic name", "#ui-switch", "")
	p.eval(`document.getElementById('self-device-label').textContent=` + jsonString(label) + `;true`)
	p.click("edit name", "#self-name-edit", "")
	p.until("editor selects the current name", `document.activeElement.id==='self-note'&&document.activeElement.selectionStart===0&&document.activeElement.selectionEnd===document.activeElement.value.length`, uiWait)
	p.fill("cancelled draft", "#self-note", "不会保存")
	pressKey(p, "Escape", "Escape", 27)
	p.until("Escape restores readonly name", `document.querySelector('.self-note-form').hidden&&document.activeElement.id==='self-name-edit'&&document.getElementById('self-note').value==='书房'`, uiWait)
	if got := n.rem.roster.Get(id); got == nil || got.Name != "书房" {
		t.Fatal("cancelled draft renamed the device")
	}
	p.click("edit name again", "#self-name-edit", "")
	p.fill("draft", "#self-note", "阳台")
	p.eval(`document.getElementById("self-note").blur(); document.getElementById("view").scrollTop = 0; true`)
	for _, mode := range []string{"classic", "tone"} {
		if mode == "tone" {
			p.click("switch without losing the draft", "#ui-switch", "")
		}
		p.until("device theme "+mode, `document.documentElement.dataset.ui === `+jsonString(mode)+` && document.querySelector("#self-note").value==="阳台"`, uiWait)
		for _, width := range []int{320, 390, 855, 1172} {
			p.desktop = width >= 960
			p.viewport(width, 822)
			p.eval(toneLayoutReady)
			if !p.holds(`(() => {
			  const bar = document.querySelector(".settings-tabs"), tabs = [...bar.children];
			  const track = bar.getBoundingClientRect(), card = document.querySelector("#self-device").getBoundingClientRect();
			  const gap=2, inset=matchMedia('(max-width:690px), (pointer:coarse)').matches?8:3, slot=(track.width-6-gap*(tabs.length-1))/tabs.length;
			  return tabs.length === 6 && track.height === 28+2*inset && getComputedStyle(bar).borderRadius === "9px" &&
			    Math.abs(track.left - card.left) < 1 && Math.abs(track.right - card.right) < 1 &&
			    tabs.every((tab, index) => {
			      const box = tab.getBoundingClientRect(), style = getComputedStyle(tab);
			      return Math.abs(box.left - track.left - 3 - index * (slot + gap)) < 1 && Math.abs(box.width - slot) < 1 &&
			        box.width >= 44 && box.height === 28 && box.top === track.top + inset && style.borderRadius === "6px" &&
			        (inset===3 || [box.top-7,box.bottom+7].every(y => tab.contains(document.elementFromPoint(box.left+box.width/2,y)))) &&
			        (index === 0 ? style.boxShadow !== "none" && style.backgroundColor !== getComputedStyle(bar).backgroundColor : style.boxShadow === "none");
			    });
			})()`) {
				t.Fatalf("%s %d: settings tabs should fill a single segmented row with 44px touch targets", mode, width)
			}
			if !p.holds(`(() => {
			  const card=document.querySelector("#self-device"), rect=s=>card.querySelector(s).getBoundingClientRect();
			  const copy=rect('[aria-label="复制编号"]'), save=rect("[type=submit]"), input=rect("input"), heading=rect("h2");
			  const touch = matchMedia("(max-width:570px), (pointer:coarse)").matches;
			  const field = getComputedStyle(card.querySelector("input"));
			  return card.offsetHeight <= 120 && card.scrollWidth <= card.clientWidth+1 &&
			    input.width >= 32 && input.width <= 160 && input.height === (touch ? 32 : 24) &&
			    field.fontSize === (touch ? "16px" : "13px") && field.borderRadius === "6px" &&
			    rect('.self-note-form').height >= 44 && card.querySelector('input').getAttribute('aria-label')==='设备名称' &&
			    save.width>0 && input.right < save.left && input.top < save.bottom && save.top < input.bottom &&
			    heading.right < input.left && heading.top < input.bottom && input.top < heading.bottom && save.right <= copy.left;
			})()`) {
				t.Fatalf("%s %d: device information should fit the responsive row: %s", mode, width, p.text(`document.getElementById("self-device").outerHTML`))
			}
			t.Logf("%s %d: device card %s CSS px", mode, width, p.text(`String(document.querySelector("#self-device").offsetHeight)`))
			if !p.holds(`(() => {
			  const icons = [...document.querySelectorAll("#self-device .setting-control")].filter(control=>control.checkVisibility());
			  const choices = [...document.querySelectorAll(".setting-item .setting-control")];
			  return icons.length === 2 && choices.length === 3 && [...icons, ...choices].every(control => {
			    const face = control.firstElementChild, style = getComputedStyle(face);
			    const box = face.getBoundingClientRect(), outer = control.getBoundingClientRect();
			    return outer.width >= 44 && outer.height >= 44 && getComputedStyle(control).borderWidth === "0px" &&
			      style.borderRadius === "6px" && box.height === 24 &&
			      (face.matches("svg") ? box.width === 24 : style.fontSize === "12px" && face.scrollWidth <= face.clientWidth + 1);
			  });
			})()`) {
				t.Fatalf("%s %d: compact setting controls need full touch targets", mode, width)
			}
			restingBorder := p.text(`getComputedStyle(document.getElementById("self-note")).borderColor`)
			p.click("focus device note", "#self-note", "")
			p.until("single focus border "+mode, `(() => {
			  const field = document.activeElement, style = getComputedStyle(field);
			  return field.id === "self-note" && style.outlineStyle === "none" && style.boxShadow === "none" &&
			    style.borderWidth === "1px" && style.borderColor !== `+jsonString(restingBorder)+`;
			})()`, uiWait)
			if width != 320 {
				p.screenshot(filepath.Join(screenshotDir(t), fmt.Sprintf("device-%s-%d.png", mode, width)), width, 822)
			}
			if width == 855 {
				p.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": "dark"}}})
				p.screenshot(filepath.Join(screenshotDir(t), "device-"+mode+"-focus-dark.png"), width, 822)
				p.until("dark field keeps one border", `document.activeElement.id === "self-note" &&
				  getComputedStyle(document.activeElement).outlineStyle === "none" && getComputedStyle(document.activeElement).boxShadow === "none"`, uiWait)
				p.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": "light"}}})
			}
			pressKey(p, "Tab", "Tab", 9)
			p.until("keyboard highlights the check "+mode, `document.activeElement.matches('#self-device [type=submit]:focus-visible') &&
			  getComputedStyle(document.activeElement).outlineStyle === "none" &&
			  getComputedStyle(document.activeElement.querySelector("svg")).outlineWidth === "1px"`, uiWait)
		}
		p.eval(`document.querySelector("#settings-tab-device").focus(); true`)
		pressKey(p, "ArrowLeft", "ArrowLeft", 37)
		p.until("wrap to maintenance", `document.activeElement.matches('#settings-tab-maintenance[aria-selected=true]') && location.hash === "#/tools/maintenance"`, uiWait)
		pressKey(p, "ArrowRight", "ArrowRight", 39)
		p.until("back to device", `document.activeElement.matches('#settings-tab-device[aria-selected=true]') && document.querySelector("#self-note").value === "阳台"`, uiWait)
	}
	p.click("restore classic", "#ui-switch", "")
	p.desktop = false
	p.viewport(390, 844)
	p.click("copy", `#self-device button[aria-label="复制编号"]`, "")
	p.until("copied", `document.getElementById("toast")?.textContent === "已复制编号"`, uiWait)

	next := "阳台（" + short + "）"
	p.click("save", "#self-device button[type=submit]", "")
	p.until("editor closes after save", `document.querySelector('.self-note-form').hidden&&!document.querySelector('.self-name-display').hidden`, uiWait)
	p.until("renamed", `document.getElementById("self-device-label")?.textContent === `+jsonString(next), uiWait)
	p.until("renamed tooltip shows the complete name", `document.getElementById('self-device-label').title===`+jsonString(next), uiWait)
	p.click("reopen saved name", "#self-name-edit", "")
	p.until("saved name is selected", `document.activeElement.id==='self-note'&&document.activeElement.value==='阳台'`, uiWait)
	pressKey(p, "Enter", "Enter", 13)
	p.until("unchanged Enter closes the editor", `document.querySelector('.self-note-form').hidden&&document.activeElement.id==='self-name-edit'`, uiWait)
	if got := n.rem.roster.Get(id); got == nil || got.Name != "阳台" {
		t.Fatalf("roster name: %+v", got)
	}
	logged := logs.String()
	if strings.Contains(logged, "书房") || strings.Contains(logged, "阳台") || !strings.Contains(logged, `"msg":"device renamed"`) {
		t.Fatalf("rename log:\n%s", logged)
	}
	p.clean("note")
}

// TestPWARelayPairNote carries the relay page's note onto the confirmation
// page and pairs under that name.
func TestPWARelayPairNote(t *testing.T) {
	rel, nodes := startRelayRig(t, "desk-a")
	a := nodes[0]
	p := openRelayPage(t)
	p.navigate("http://" + rel.addr + "/")
	p.until("relay pair", `document.querySelector("#view h1")?.textContent === "配对这台设备" && document.querySelector('label[for="pair-note"]')?.textContent === "备注" && document.getElementById("pair-note")?.value === "手机"`, uiWait)
	p.fill("note", "#pair-note", "客厅")
	checkLayout(t, p, 390, 320)
	p.fill("link", "#pair-link", issueRelayLink(t, a.n))
	p.click("next", "#view button[type=submit]", "继续")
	p.until("confirm note", `document.querySelector('label[for="name"]')?.textContent === "备注" && document.getElementById("name")?.value === "客厅"`, uiWait)
	checkLayout(t, p, 390, 320)
	p.until("key storage", `!!document.getElementById("key-note")?.dataset.storage`, uiWait)
	p.click("confirm", "#view button", "确认配对")
	p.until("paired", `document.getElementById("view")?.dataset.page === "list" && document.getElementById("status")?.dataset.state === "online"`, uiWait)
	var names []string
	for _, d := range a.n.rem.roster.List() {
		names = append(names, d.Name)
	}
	if len(names) != 1 || names[0] != "客厅" {
		t.Fatalf("roster names %q", names)
	}
	p.clean("relay note")
}
