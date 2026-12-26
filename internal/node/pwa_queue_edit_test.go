//go:build uicheck

package node

import (
	"strings"
	"testing"
	"time"
)

// TestPWAQueueEdit: a tether queue row has an edit control; tapping it
// fetches that item's full text, opens an inline editor, saving sends
// queue.edit, and the row shows the new text. Esc restores. A change to
// another item does not wipe the in-progress edit. Cursor-own rows have no
// edit (see TestPWACursorOwnQueue). Offline, the control waits and a tap
// does not send.
func TestPWAQueueEdit(t *testing.T) {
	p := connPage(t)
	const orig = "synthetic tether queued for edit"
	const next = "synthetic tether queue edited"
	const other = "synthetic tether queued other item"
	const typed = "synthetic in-progress queue edit"
	hook(t, p.n, "afterAgentThought", `{"conversation_id":"`+uiConv+`","generation_id":"g-edit","text":"t"}`)
	waitFor(t, time.Second, func() bool { return p.n.Generating(uiConv) })
	r := send(t, p.n, `{"id":"`+uiConv+`","text":"`+orig+`"}`)
	if !r.Queued || r.ItemID == "" {
		t.Fatalf("queued %+v", r)
	}
	p.open("#/c/" + uiConv)
	p.settled()
	p.until("the page read the queue", `window.__tetherActions.includes("queue.list")`, uiWait)
	p.until("the queued row", `document.querySelector("#queue li .text")?.textContent === `+jsonString(orig)+` && document.querySelector('#queue button[aria-label="编辑"]')`, uiWait)
	var height string
	p.evalInto(`getComputedStyle(document.querySelector('#queue button[aria-label="编辑"]')).height`, &height)
	if height != "44px" {
		t.Fatalf("edit control height %q", height)
	}

	listed := p.asked("queue.list")
	p.click("edit", `#queue button[aria-label="编辑"]`, "")
	p.until("the editor", `document.querySelector("#queue textarea.queue-edit")?.value === `+jsonString(orig), uiWait)
	if p.asked("queue.list") < listed+1 {
		t.Fatal("opening the editor did not fetch full_item")
	}
	p.until("cache has no full text", `(() => {
	  const c = JSON.parse(localStorage.getItem("tether.cache.v1") || "{}");
	  for (const n of Object.values(c)) {
	    const t = n && n.threads && n.threads[`+jsonString(uiConv)+`];
	    const items = (t && t.queue && t.queue.items) || [];
	    if (items.some((it) => it && Object.prototype.hasOwnProperty.call(it, "text"))) return false;
	    if (items.length) return true;
	  }
	  return false;
	})()`, uiWait)

	p.fill("the new text", "#queue textarea.queue-edit", next)
	p.eval(`(document.querySelector("#queue textarea.queue-edit").dispatchEvent(new KeyboardEvent("keydown", {key:"Escape", bubbles:true})), true)`)
	p.until("esc restored the preview", `!document.querySelector("#queue textarea.queue-edit") && document.querySelector("#queue li .text")?.textContent === `+jsonString(orig), uiWait)

	p.click("edit again", `#queue button[aria-label="编辑"]`, "")
	p.until("editor again", `document.querySelector("#queue textarea.queue-edit")`, uiWait)
	p.fill("the saved text", "#queue textarea.queue-edit", next)
	p.click("save", `#queue button[aria-label="保存"]`, "")
	p.until("the row shows the new text", `document.querySelector("#queue li .text")?.textContent === `+jsonString(next)+` && !document.querySelector("#queue textarea.queue-edit")`, uiWait)
	if got := p.n.Queue.List(uiConv); len(got) != 1 || got[0].Text != next || got[0].ID != r.ItemID {
		t.Fatalf("store %+v", got)
	}
	var drafts string
	p.evalInto(`localStorage.getItem("tether.drafts.v1") || ""`, &drafts)
	if strings.Contains(drafts, next) || strings.Contains(drafts, orig) {
		t.Fatalf("queue edit wrote drafts %s", drafts)
	}

	p.click("edit once more", `#queue button[aria-label="编辑"]`, "")
	p.until("editor once more", `document.querySelector("#queue textarea.queue-edit")`, uiWait)
	if _, err := call(t, p.n, "queue.cancel", `{"id":"`+uiConv+`","item_id":"`+r.ItemID+`"}`); err != nil {
		t.Fatal(err)
	}
	p.until("the editor closed", `!document.querySelector("#queue textarea.queue-edit") && `+toastHas("这条排队已经不在了"), uiWait)

	r2 := send(t, p.n, `{"id":"`+uiConv+`","text":"`+orig+`"}`)
	r3 := send(t, p.n, `{"id":"`+uiConv+`","text":"`+other+`"}`)
	if !r2.Queued || !r3.Queued {
		t.Fatalf("queued again %+v %+v", r2, r3)
	}
	p.until("two rows", `document.querySelectorAll("#queue ol:not(.queue-cursor) li").length === 2 && document.querySelector('#queue button[aria-label="编辑"]')`, uiWait)
	p.click("edit the first", `#queue ol:not(.queue-cursor) li:first-child button[aria-label="编辑"]`, "")
	p.until("editor on the first", `document.querySelector("#queue textarea.queue-edit")`, uiWait)
	p.fill("in-progress text", "#queue textarea.queue-edit", typed)
	if _, err := call(t, p.n, "queue.cancel", `{"id":"`+uiConv+`","item_id":"`+r3.ItemID+`"}`); err != nil {
		t.Fatal(err)
	}
	p.until("kept the in-progress edit", `document.querySelector("#queue textarea.queue-edit")?.value === `+jsonString(typed)+` && document.querySelectorAll("#queue ol:not(.queue-cursor) li").length === 1`, uiWait)
	p.eval(`(document.querySelector("#queue textarea.queue-edit").dispatchEvent(new KeyboardEvent("keydown", {key:"Escape", bubbles:true})), true)`)
	p.until("closed the second editor", `!document.querySelector("#queue textarea.queue-edit")`, uiWait)

	p.until("a row again", `document.querySelector('#queue button[aria-label="编辑"]')`, uiWait)
	p.net("block", true)
	p.closeSocket()
	p.until("not online", `document.documentElement.dataset.conn !== "online"`, uiWait)
	p.until("edit waits", `document.querySelector('#queue button[aria-label="编辑"]')?.hasAttribute("data-conn-wait")`, uiWait)
	asked := p.asked("queue.edit")
	p.click("edit while away", `#queue button[aria-label="编辑"]`, "")
	p.until("calm line", toastHas("还没连上，连上后再发"), uiWait)
	if p.asked("queue.edit") != asked {
		t.Fatal("queue.edit went out while away")
	}
}
