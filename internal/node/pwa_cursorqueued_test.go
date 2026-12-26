//go:build uicheck

package node

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// TestPWACursorOwnQueue: Cursor's own desktop queue is drawn above tether's
// rows, counted with them, labelled 电脑上, and deleted through queue.cancel.
// The turn is still running, so deleting Cursor's item does not let tether
// dispatch its own.
func TestPWACursorOwnQueue(t *testing.T) {
	p := pairedHostsPage(t)
	const desk = "synthetic cursor queued on the computer"
	const tether = "synthetic tether queued line"
	if _, _, err := p.n.Queue.EnqueueFor("", uiConv, tether, "local", "", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	fb := glassBridge(t, p.n, func(op string, _ json.RawMessage) (any, string) {
		if op == "queue_remove" {
			return map[string]bool{"ok": true}, ""
		}
		return map[string]bool{"done": true}, ""
	})
	fb.send(BridgeState{Active: uiConv, Generating: true, InputReady: true, Focused: true, Glass: true, GlassReady: true, Queued: []CursorQueued{
		{Conversation: uiConv, ID: "qi-desk", Text: desk, Model: "gpt-5"},
	}})
	waitQueued(t, p.n, uiConv, 1)
	waitFor(t, time.Second, func() bool { return p.n.Generating(uiConv) })
	p.open("#/c/" + uiConv)
	p.settled()
	p.until("the page read the queue", `window.__tetherActions.includes("queue.list")`, uiWait)
	p.until("Cursor-own rows and the count", `(() => {
	  const fold = document.querySelector("#queue .queue-fold")?.textContent.trim();
	  const row = document.querySelector("#queue .queue-cursor li");
	  const tether = document.querySelector("#queue ol:not(.queue-cursor) li");
	  return fold === "2 条排队" && row?.querySelector(".queue-local")?.textContent === "电脑上"
	    && (row.querySelector(".text")?.textContent || "") === `+jsonString(desk)+`
	    && !row.querySelector(".queue-send, .queue-grip")
	    && !row.querySelector('button[aria-label="编辑"]')
	    && tether && tether.querySelector(".queue-send") && tether.querySelector('button[aria-label="编辑"]') && tether.querySelector(".queue-grip") === null
	    && (tether.querySelector(".text")?.textContent || "") === `+jsonString(tether)+`;
	})()`, uiWait)
	cached := `(() => {
	  const n = Object.values(JSON.parse(localStorage.getItem("tether.cache.v1") || "{}"))[0] || {};
	  const q = n.threads?.[` + jsonString(uiConv) + `]?.queue;
	  return q ? q.count + "|" + (q.cursor || []).map((i) => i.preview + "@" + i.model).join(",") + "|" + (q.items || []).map((i) => i.preview).join(",") : "";
	})()`
	p.until("the cache keeps both", cached+` === `+jsonString("2|"+desk+"@gpt-5|"+tether), uiWait)
	got := make(chan string, 1)
	p.n.Handle("queue.cancel", func(ctx context.Context, c Caller, raw json.RawMessage) (any, error) {
		res, err := p.n.queueCancel(ctx, c, raw)
		got <- string(raw)
		return res, err
	})
	p.click("delete Cursor-own", "#queue .queue-cursor li button", "取消")
	p.until("queue.cancel went out", `window.__tetherActions.includes("queue.cancel")`, uiWait)
	select {
	case raw := <-got:
		if !strings.Contains(raw, "qi-desk") {
			t.Fatalf("queue.cancel %s; want item_id qi-desk", raw)
		}
	case <-time.After(uiWait):
		t.Fatalf("the node did not see queue.cancel; ops %v", fb.opList())
	}
	p.until("Cursor-own gone", `document.querySelector("#queue .queue-fold")?.textContent.trim() === "1 条排队" && !document.querySelector("#queue .queue-cursor") && document.querySelectorAll("#queue li").length === 1
	  && ![...document.querySelector("#queue").childNodes].some((n) => n.nodeType === Node.TEXT_NODE) && !document.querySelector("#queue").textContent.includes("null")`, uiWait)
	ops := strings.Join(fb.opList(), "\n")
	if !strings.Contains(ops, "queue_remove") || !strings.Contains(ops, `"item_id":"qi-desk"`) {
		t.Fatalf("bridge ops %v", fb.opList())
	}
	if strings.Contains(ops, "submit") {
		t.Fatalf("tether dispatched while the turn still runs: %v", fb.opList())
	}
	if p.n.cursorHasQueued(uiConv) {
		t.Fatal("the node still lists the deleted item")
	}
	if p.n.Queue.Len(uiConv) != 1 {
		t.Fatalf("tether queue %d", p.n.Queue.Len(uiConv))
	}
}

// Exercise the real client and send handler together. Only the desktop is
// simulated: its native row is the sole copy and disappears on desktop drain.
func TestPWACursorNativeQueueRoundTrip(t *testing.T) {
	p := pairedHostsPage(t)
	p.n.Handle("conversation.send", p.n.conversationSend)
	const text = "synthetic web to desktop"
	accepted := make(chan bool, 1)
	fb := glassBridge(t, p.n, func(op string, raw json.RawMessage) (any, string) {
		switch op {
		case "follow":
			return map[string]any{"mode": "queue", "native_queue": true}, ""
		case "submit":
			var a struct {
				Conversation, Text string
				Enqueue, Now       bool
			}
			if json.Unmarshal(raw, &a) != nil || a.Text != text || a.Conversation != uiConv || !a.Enqueue || a.Now {
				return nil, "invalid submit"
			}
			select {
			case accepted <- true:
			default:
				return nil, "duplicate"
			}
			return map[string]any{"item_id": "from-web", "position": 1}, ""
		}
		return map[string]bool{"done": true}, ""
	})
	state := BridgeState{Active: uiConv, Generating: true, InputReady: true, Focused: true, Glass: true, GlassReady: true, Queued: []CursorQueued{}}
	fb.send(state)
	waitFor(t, time.Second, func() bool { return p.n.Generating(uiConv) })
	p.open("#/c/" + uiConv)
	p.settled()
	p.sendText(text)
	select {
	case <-accepted:
	case <-time.After(uiWait):
		t.Fatalf("no native submit: %v; local queue %d", fb.opList(), p.n.Queue.Len(uiConv))
	}
	state.Queued = []CursorQueued{{Conversation: uiConv, ID: "from-web", Text: text}}
	fb.send(state)
	p.until("one native copy", `document.querySelectorAll('#queue li').length===1 && document.querySelector('#queue .queue-cursor li .text')?.textContent===`+jsonString(text)+` && !document.querySelector('#queue .queue-face') && document.querySelector('#msg').value===''`, uiWait)
	state.Queued = []CursorQueued{}
	fb.send(state)
	p.until("desktop drained", `document.querySelector('#queue').hidden`, uiWait)
	if p.n.Queue.Len(uiConv) != 0 || strings.Count(strings.Join(fb.opList(), "\n"), "submit") != 1 || p.asked("conversation.send") != 1 {
		t.Fatalf("duplicate: %v", fb.opList())
	}
}
