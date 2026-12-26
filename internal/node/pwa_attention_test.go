//go:build uicheck

package node

import (
	"encoding/json"
	"testing"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/identity"
)

// TestPWAAttentionShowsEveryComputersConfirm: a pending request on the
// computer that is not on screen is still in the attention list, named
// with that computer, and opening it shows that computer's request without
// changing the computer on screen. An address from an older push that
// would have switched does not switch either. The row fits a phone.
func TestPWAAttentionShowsEveryComputersConfirm(t *testing.T) {
	rel, nodes := startRelayRig(t, "desk-a", "desk-b")
	a, b := nodes[0], nodes[1]
	p := openRelayPage(t)
	page := "http://" + rel.addr + "/"
	pairByLink(t, p, page, a, true)
	pairByLink(t, p, page, b, false)
	p.click("open the switch", "#node-switch", "")
	p.until("menu", `!document.getElementById("node-menu").hidden && document.querySelectorAll("#node-menu button.node").length === 2`, uiWait)
	p.click("show desk-a", `#node-menu button.node[data-node="`+a.id.ID()+`"]`, "")
	p.until("showing desk-a", `document.querySelector("#node-switch .name").textContent === "desk-a"`, uiWait)

	raw, _ := json.Marshal(map[string]any{
		"id": "synthetic:desk-b:1", "source": "synthetic", "title": "Synthetic on desk-b",
		"summary": "synthetic one-line summary", "body": "synthetic body", "draft": "synthetic draft", "expires_in": 600,
	})
	if _, err := call(t, b.n, actionConfirmSubmit, string(raw)); err != nil {
		t.Fatal(err)
	}
	href := `#/confirm/` + b.id.ID() + `/synthetic%3Adesk-b%3A1`
	p.until("b's request while a is on screen",
		`document.querySelector("#node-switch .name").textContent === "desk-a" && `+
			`document.querySelector("#attention .card")?.textContent.includes("desk-b") && `+
			`document.querySelector("#attention .card")?.textContent.includes("Synthetic on desk-b") && `+
			`!!document.querySelector(`+jsonString(`#attention a[href="`+href+`"]`)+`)`,
		relayWaitFor)
	if issues := p.layout(390); len(issues) > 0 {
		t.Fatalf("390: %s", issues)
	}
	p.viewport(320, 568)
	p.until("still listed", `document.querySelector("#attention .card")?.textContent.includes("Synthetic on desk-b")`, uiWait)
	if issues := p.layout(320); len(issues) > 0 {
		t.Fatalf("320: %s", issues)
	}
	p.viewport(390, 844)
	stays := `document.querySelector("#node-switch .name").textContent === "desk-a" && JSON.parse(localStorage.getItem("tether.v2")).current === ` + jsonString(a.id.ID())
	opened := `location.hash === ` + jsonString(href) + ` && ` + stays + ` && ` +
		`document.querySelector("#view h1")?.textContent === "Synthetic on desk-b" && ` +
		`document.querySelector("#view .confirm-meta")?.textContent.startsWith("desk-b · synthetic")`
	p.click("open on its computer", `#attention a[href="`+href+`"]`, "查看")
	p.until("desk-b's request, desk-a still on screen", opened, uiWait)

	p.eval(`(location.hash = "#/", true)`)
	p.until("list", `location.hash === "#/" || location.hash === ""`, uiWait)
	p.eval(`(location.hash = ` + jsonString(`#/at/`+b.id.ID()+`/confirm/synthetic%3Adesk-b%3A1`) + `, true)`)
	p.until("an older push address opens the same way", opened, uiWait)
}

// TestPWAAccountConnectsAKnownComputer: a phone that already knows another
// account computer connects to it on page start, without the person
// switching, so that computer's pending request shows up. The device is
// put on that computer's roster the way the account pool would accept it.
func TestPWAAccountConnectsAKnownComputer(t *testing.T) {
	rel, nodes := startRelayRig(t, "desk-a", "desk-b")
	a, b := nodes[0], nodes[1]
	p := openRelayPage(t)
	page := "http://" + rel.addr + "/"
	pairByLink(t, p, page, a, true)
	var stored v2Storage
	p.evalInto(`JSON.parse(localStorage.getItem("tether.v2"))`, &stored)
	if stored.Current != a.id.ID() || stored.Device.PK == "" {
		t.Fatalf("page storage: %+v", stored)
	}
	pub, err := identity.DecodePublic(stored.Device.PK)
	if err != nil {
		t.Fatal(err)
	}
	dev, err := b.n.rem.roster.Add(stored.Device.Name, pub, capability.DefaultSet(), a.n.now())
	if err != nil {
		t.Fatal(err)
	}
	if dev.ID != stored.Device.ID {
		t.Fatalf("roster id %s, page device %s", dev.ID, stored.Device.ID)
	}
	bPub := identity.EncodePublic(b.id.Public())
	p.eval(`(() => {
		const s = JSON.parse(localStorage.getItem("tether.v2"));
		s.nodes.push({ id: ` + jsonString(b.id.ID()) + `, pub: ` + jsonString(bPub) + `, name: "desk-b", url: location.origin, via: "relay", pool: true });
		localStorage.setItem("tether.v2", JSON.stringify(s));
		return true;
	})()`)
	raw, _ := json.Marshal(map[string]any{
		"id": "synthetic:pool-b:1", "source": "synthetic", "title": "Synthetic from the pool",
		"summary": "synthetic one-line summary", "body": "synthetic body", "draft": "synthetic draft", "expires_in": 600,
	})
	if _, err := call(t, b.n, actionConfirmSubmit, string(raw)); err != nil {
		t.Fatal(err)
	}
	p.navigate(page)
	p.until("b's request without switching",
		`document.querySelector("#node-switch .name").textContent === "desk-a" && `+
			`document.querySelector("#attention .card")?.textContent.includes("desk-b") && `+
			`document.querySelector("#attention .card")?.textContent.includes("Synthetic from the pool") && `+
			`JSON.parse(localStorage.getItem("tether.v2")).current === `+jsonString(a.id.ID()),
		relayWaitFor)
}
