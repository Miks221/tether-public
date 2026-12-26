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
	for _, uncertain := range []bool{false, true} {
		name := "native-queue"
		if uncertain {
			name = "unconfirmed"
		}
		t.Run(name, func(t *testing.T) {
			page := pairedHostsPage(t)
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
				page.until("native queue has a visible receipt outside the conversation", `!document.querySelector('#thread [data-echo]') && document.querySelector('.send-receipts:not([hidden]) .text')?.textContent === `+jsonString(message)+` && document.querySelector('.queue-receipt-label')?.textContent === "在 Codex 排队"`, uiWait)
			}
			page.until("receipt cached", `JSON.stringify(JSON.parse(localStorage.getItem('tether.cache.v1'))).includes(`+jsonString(message)+`)`, uiWait)
			page.navigate(page.url + "?ui=tone#/codex/" + hostCodexA)
			page.settled()
			if uncertain {
				page.until("unconfirmed receipt survives reload", `document.querySelector('#thread [data-send-state="uncertain"]')?.textContent === `+jsonString(message), uiWait)
			} else {
				page.until("native receipt survives reload", `document.querySelector('.send-receipts:not([hidden]) .text')?.textContent === `+jsonString(message), uiWait)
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
