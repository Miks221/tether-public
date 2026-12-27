//go:build uicheck

package node

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/protocol"
)

func TestPWACodexExplicitQueueFallback(t *testing.T) {
	page := pairedHostsPage(t)
	queue := newHostQueues(page)
	page.open("#/codex/" + hostCodexA)
	page.settled()
	queue.turn(hostCodexA, true)
	page.until("active turn", `!document.getElementById("gen-bar").hidden`, uiWait)
	queue.mu.Lock()
	queue.refused[hostCodexA] = protocol.NewError(protocol.CodeUnavailable, "Codex live input requires a shared desktop; nothing was sent")
	queue.mu.Unlock()
	const message = "synthetic live input"
	page.sendText(message)
	first := page.wantAction("codex.conversation.send", "id", hostCodexA)
	page.until("explicit fallback, original draft", `document.querySelector(".live-send-fallback button")?.getClientRects().length && document.querySelector("#msg").value === `+jsonString(message)+` && !document.querySelector("#thread [data-echo]")`, uiWait)
	if first.args["immediate"] != true || queue.store.Len(hostCodexA) != 0 || page.asked("codex.conversation.send") != 1 {
		t.Fatal("automatic retry or enqueue")
	}
	page.click("choose queue", ".live-send-fallback button", "改为排队")
	second := page.wantAction("codex.conversation.send", "id", hostCodexA)
	if second.args["immediate"] == true || second.args["text"] != message {
		t.Fatal("wrong explicit queue request")
	}
	page.until("queued once", queueShows(message)+` && !document.querySelector(".live-send-fallback") && !document.querySelector("#msg").value`, uiWait)
	page.clean("explicit queue fallback")
}

func TestPWACodexSeparateDraftDuringRefusal(t *testing.T) {
	page := pairedHostsPage(t)
	queue := newHostQueues(page)
	page.open("#/codex/" + hostCodexA)
	page.settled()
	queue.turn(hostCodexA, true)
	release := make(chan struct{})
	page.n.Handle("codex.conversation.send", func(ctx context.Context, _ Caller, raw json.RawMessage) (any, error) {
		var request struct {
			Immediate bool `json:"immediate"`
		}
		if err := json.Unmarshal(raw, &request); err != nil {
			return nil, err
		}
		if !request.Immediate {
			return queue.send("codex", "codex.conversation.send", raw)
		}
		select {
		case <-release:
			return nil, codexNeedsSharedDesktop()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	page.sendText("先插话")
	page.until("in flight", `document.querySelector("#thread [data-echo]")`, uiWait)
	page.n.Handle("conversation.attach", func(_ context.Context, _ Caller, raw json.RawMessage) (any, error) {
		var args struct {
			Upload string `json:"upload_id"`
		}
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, err
		}
		if args.Upload == "" {
			return map[string]any{"upload_id": "next-picture"}, nil
		}
		return map[string]any{"attachment_id": args.Upload}, nil
	})
	page.eval(`(() => {
		const files = new DataTransfer();
		files.items.add(new File(["synthetic"], "next.png", {type:"image/png"}));
		const input = document.querySelector("#attach-input");
		input.files = files.files;
		input.dispatchEvent(new Event("change", {bubbles:true}));
		return true;
	})()`)
	page.until("next draft picture", `document.querySelector(".attach-item[data-state=done]")`, uiWait)
	close(release)
	page.until("separate previous message", `document.querySelector(".pending-preview")?.textContent === "先插话" && !document.querySelector("#msg").value`, uiWait)
	page.fill("next draft", "#msg", "新草稿")
	page.click("enqueue previous only", ".live-send-fallback button", "改为排队")
	if request := page.wantAction("codex.conversation.send", "id", hostCodexA); request.args["attachments"] != nil {
		t.Fatal("the next draft's picture was sent with the previous message")
	}
	page.until("draft survives", queueShows("先插话")+` && !document.querySelector(".live-send-fallback") && document.querySelector("#msg").value === "新草稿" && document.querySelector(".attach-item[data-state=done]")`, uiWait)
	page.clean("separate draft")
}

func TestPWACodexSendReceipts(t *testing.T) {
	for _, theme := range []string{"classic", "tone"} {
		t.Run(theme, func(t *testing.T) {
			page := pairedHostsPage(t)
			page.navigate(page.url + "?ui=" + theme + "#/codex/" + hostCodexA)
			page.settled()
			accepted := make(chan struct{})
			page.n.Handle("codex.conversation.send", func(ctx context.Context, _ Caller, raw json.RawMessage) (any, error) {
				var request struct {
					Immediate bool `json:"immediate"`
				}
				if err := json.Unmarshal(raw, &request); err != nil || !request.Immediate {
					t.Error("Codex composer did not request immediate delivery")
				}
				select {
				case <-accepted:
					return map[string]any{"sent": true}, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			})
			const message = "synthetic pending Codex message"
			page.sendText(message)
			page.until("sending bubble before acknowledgment", `document.querySelector('#thread [data-send-state="sending"]')?.textContent === `+jsonString(message)+` && document.querySelector('#msg').value === ""`, uiWait)
			page.until("one-way header sweep", `(() => {
				const bubble = document.querySelector('#thread [data-send-state="sending"]');
				const progress = getComputedStyle(bubble, "::after");
				return progress.animationName === "conn-sweep" && progress.animationDirection === "normal" &&
					progress.height === "2px" && progress.backgroundImage.includes("linear-gradient");
			})()`, uiWait)
			close(accepted)
			page.until("accepted bubble remains until history arrives", `document.querySelector('#thread [data-send-state="sent"]')?.textContent === `+jsonString(message), uiWait)
			appendUser := func(text string) {
				page.rig.mu.Lock()
				rows := page.rig.history[hostCodexA]
				next := rows[len(rows)-1].RowID + 1
				page.rig.history[hostCodexA] = append(rows, db.Bubble{ID: text, RowID: next, Role: "user", Text: text, CreatedAt: time.Now().UnixMilli()})
				page.rig.mu.Unlock()
				page.n.EmitData(protocol.EventConversationsChanged, "", map[string]any{"host": "codex", "ids": []string{hostCodexA}})
			}
			appendUser("synthetic separate desktop message")
			page.until("unrelated desktop message arrives", `document.querySelector('#thread').textContent.includes("synthetic separate desktop message")`, uiWait)
			page.holds("another message cannot acknowledge this send", `document.querySelector('#thread [data-send-state="sent"]')?.textContent === `+jsonString(message))
			appendUser(message)
			page.until("matching history replaces the receipt without duplicates", `!document.querySelector('#thread [data-echo]') && [...document.querySelectorAll('#thread .bubble.user')].filter(row => row.textContent === `+jsonString(message)+`).length === 1`, uiWait)
			page.clean("Codex send receipt " + theme)
		})
	}
}

func TestPWACodexQueuedAndUncertainReceipts(t *testing.T) {
	const nativePending = `(() => {
		const bubble = document.querySelector('#thread .bubble.user[data-send-state="queued"]');
		return bubble?.getClientRects().length > 0 && bubble.getAttribute("aria-busy") === "true" &&
			bubble.dataset.submission === "synthetic-submission" && document.querySelector(".send-receipts").hidden &&
			(document.querySelector("#toast").hidden || !document.querySelector("#toast").textContent.includes("Codex 桌面队列"));
	})()`
	for _, uncertain := range []bool{false, true} {
		name := "native-queue"
		if uncertain {
			name = "unconfirmed"
		}
		t.Run(name, func(t *testing.T) {
			page := pairedHostsPage(t)
			newHostQueues(page)
			page.open("#/codex/" + hostCodexA)
			page.settled()
			page.n.Handle("codex.conversation.send", func(context.Context, Caller, json.RawMessage) (any, error) {
				if uncertain {
					return nil, protocol.NewError(protocol.CodeUnavailable, "Codex did not confirm delivery; the message may have gone out")
				}
				return map[string]any{"queued": true, "codex_queue": true, "item_id": "synthetic-submission"}, nil
			})
			const message = "synthetic message with a delivery receipt"
			page.sendText(message)
			if uncertain {
				page.until("unconfirmed message stays visible without a retry draft", `document.querySelector('#thread [data-send-state="uncertain"]')?.textContent === `+jsonString(message)+` && document.querySelector('#msg').value === ""`, uiWait)
			} else {
				page.until("native queue keeps a visible loading bubble", nativePending, uiWait)
			}
			page.until("receipt cached", `JSON.stringify(JSON.parse(localStorage.getItem('tether.cache.v1'))).includes(`+jsonString(message)+`)`, uiWait)
			page.navigate(page.url + "?ui=tone#/codex/" + hostCodexA)
			page.settled()
			if uncertain {
				page.until("unconfirmed receipt survives reload", `document.querySelector('#thread [data-send-state="uncertain"]')?.textContent === `+jsonString(message), uiWait)
			} else {
				page.until("native bubble survives reload", nativePending, uiWait)
			}
			page.rig.mu.Lock()
			rows := page.rig.history[hostCodexA]
			page.rig.history[hostCodexA] = append(rows, db.Bubble{ID: "delivered-user", RowID: rows[len(rows)-1].RowID + 1, Role: "user", Text: message, CreatedAt: time.Now().UnixMilli()})
			page.rig.mu.Unlock()
			page.n.EmitData(protocol.EventConversationsChanged, "", map[string]any{"host": "codex", "ids": []string{hostCodexA}})
			page.until("delivery settles the receipt", `!document.querySelector('[data-echo]') && [...document.querySelectorAll('#thread .bubble.user')].filter(row => row.textContent === `+jsonString(message)+`).length === 1 && document.querySelector('.send-receipts').hidden`, uiWait)
			page.clean("Codex " + name)
		})
	}
}

func TestPWACodexDelayedNativeEcho(tester *testing.T) {
	for _, theme := range []string{"classic", "tone"} {
		tester.Run(theme, func(tester *testing.T) {
			page := pairedHostsPage(tester)
			newHostQueues(page)
			page.navigate(page.url + "?ui=" + theme + "#/codex/" + hostCodexA)
			page.settled()
			accepted := make(chan struct{})
			page.n.Handle("codex.conversation.send", func(ctx context.Context, _ Caller, _ json.RawMessage) (any, error) {
				select {
				case <-accepted:
					return map[string]any{"queued": true, "codex_queue": true, "item_id": "desktop-acceptance"}, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			})
			const message = "synthetic delayed native echo"
			page.sendText(message)
			page.until("initial bubble entered", `document.querySelector('#thread [data-send-state="sending"]:not(.motion-item)')?.textContent === `+jsonString(message), uiWait)
			page.eval(`(() => {
				const initial = document.querySelector('#thread [data-echo]');
				const initialHeight = initial.getBoundingClientRect().height;
				const message = initial.textContent;
				const thread = document.querySelector('#thread');
				const scroller = thread.closest('.conversation-scroll');
				const audit = window.echoAudit = {frames: 0, pending: 0, gaps: 0, settled: false};
				function sample() {
					const matches = [...thread.querySelectorAll('.bubble.user')].filter(row => row.textContent === message);
					const bubble = matches[0];
					const bounds = bubble?.getBoundingClientRect();
					const viewport = scroller.getBoundingClientRect();
					audit.frames++;
					if (matches.length !== 1 || bubble !== initial || bounds.height !== initialHeight || bounds.top >= viewport.bottom || bounds.bottom <= viewport.top ||
						!bubble.checkVisibility({opacityProperty:true,visibilityProperty:true}) || Number(getComputedStyle(bubble).opacity) < 0.9) audit.gaps++;
					if (bubble?.dataset.sendState === "queued" && bubble === initial && bubble.getAttribute("aria-busy") === "true" &&
						getComputedStyle(bubble, "::after").height === "2px") audit.pending++;
					if (bubble && !bubble.hasAttribute("data-echo")) audit.settled = true;
					else requestAnimationFrame(sample);
				}
				sample();
				return true;
			})()`)
			close(accepted)
			page.until("native receipt is cached", `JSON.stringify(JSON.parse(localStorage.getItem('tether.cache.v1'))).includes('desktop-acceptance')`, uiWait)
			page.eval(`new Promise(resolve => setTimeout(() => resolve(true), 3000))`)
			page.rig.mu.Lock()
			rows := page.rig.history[hostCodexA]
			page.rig.history[hostCodexA] = append(rows, db.Bubble{ID: "confirmed", RowID: rows[len(rows)-1].RowID + 1, Role: "user", Text: message})
			page.rig.mu.Unlock()
			page.emit(hostCodexA, map[string]any{"type": "codex", "generating": true})
			page.until("history confirms the message", "window.echoAudit.settled", uiWait)
			tester.Logf("send frame audit: %s", page.eval("window.echoAudit"))
			page.holds("bubble stays visible through every frame", `window.echoAudit.pending > 1 && window.echoAudit.gaps === 0 && !document.querySelector('#thread [data-send-state]')`)
			if page.asked("codex.conversation.send") != 1 {
				tester.Fatal("native acknowledgment caused a resend")
			}
			page.clean("delayed Codex echo")
		})
	}
}

func TestPWACodexHistoryBeforeReceipt(tester *testing.T) {
	for _, response := range []string{"sent", "uncertain", "error"} {
		tester.Run(response, func(tester *testing.T) {
			page := pairedHostsPage(tester)
			page.open("#/codex/" + hostCodexA)
			page.settled()
			release := make(chan struct{})
			page.n.Handle("codex.conversation.send", func(ctx context.Context, _ Caller, _ json.RawMessage) (any, error) {
				select {
				case <-release:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				switch response {
				case "uncertain":
					return nil, protocol.NewError(protocol.CodeUnavailable, "the message may have gone out")
				case "error":
					return nil, protocol.NewError(protocol.CodeUnavailable, "late error")
				default:
					return map[string]any{"sent": true}, nil
				}
			})
			const message = "synthetic history before acknowledgment"
			page.sendText(message)
			page.until("pending bubble", `document.querySelector('#thread [data-echo]')?.textContent === `+jsonString(message), uiWait)
			page.rig.mu.Lock()
			rows := page.rig.history[hostCodexA]
			page.rig.history[hostCodexA] = append(rows, db.Bubble{ID: "confirmed-first", RowID: rows[len(rows)-1].RowID + 1, Role: "user", Text: message})
			page.rig.mu.Unlock()
			page.emit(hostCodexA, map[string]any{"type": "codex", "generating": true})
			confirmed := `[...document.querySelectorAll('#thread .bubble.user')].filter(row => row.textContent === ` + jsonString(message) + `).length === 1 &&
				!document.querySelector('#thread [data-echo], #thread [data-send-state]') && !document.querySelector('#msg').value`
			page.until("history arrives first", confirmed, uiWait)
			close(release)
			page.until("send request finished", `document.querySelector(".composer .send-button").dataset.state !== "loading"`, uiWait)
			page.holds("late acknowledgment preserves confirmation", confirmed)
			page.clean("Codex history before " + response)
		})
	}
}

func TestPWACodexSendTimeoutReceipt(t *testing.T) {
	page := pairedHostsPage(t)
	page.open("#/codex/" + hostCodexA)
	page.settled()
	page.n.Handle("codex.conversation.send", func(ctx context.Context, _ Caller, _ json.RawMessage) (any, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	page.eval(`(() => { const original = window.setTimeout; window.setTimeout = (callback, delay, ...args) => original(callback, delay === 60000 ? 250 : delay, ...args); })()`)
	const message = "synthetic timed-out send"
	page.sendText(message)
	page.until("timed-out ACK preserves the bubble without a retry draft", `document.querySelector('#thread [data-send-state="uncertain"]')?.textContent === `+jsonString(message)+` && document.querySelector('#msg').value === ""`, uiWait)
	if page.asked("codex.conversation.send") != 1 {
		t.Fatal("timed-out send retried")
	}
}
