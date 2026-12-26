//go:build uicheck

package node

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/protocol"
)

// A Molten conversation's chip asks cursor.models with that conversation,
// so the node can fill current from the sticky choice or the daemon's session.
// An unnamed read has no current. The chip takes the named catalog without
// a second Auto row and without opening the picker.
func TestPWAMoltenModelChip(t *testing.T) {
	p := pairedHostsPage(t)
	var named atomic.Int32
	p.n.Handle("conversation.read", func(context.Context, Caller, json.RawMessage) (any, error) {
		return map[string]any{"source": "molten", "bubbles": []any{}, "next_after_rowid": 0}, nil
	})
	p.n.Handle("cursor.models", func(_ context.Context, _ Caller, raw json.RawMessage) (any, error) {
		var a struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, err
		}
		conv := ""
		var current map[string]any
		if a.ID == uiConv {
			named.Add(1)
			conv = uiConv
			current = map[string]any{"model_id": "grok-4.7", "display": "Grok 4.7", "effort": "high", "fast": true}
		}
		return map[string]any{
			"conversation": conv,
			"source":       "molten",
			"current":      current,
			"models": []map[string]any{
				{"id": "auto-smart", "display": "Auto"},
				{"id": "grok-4.7", "display": "Grok 4.7", "efforts": []string{"low", "high"}, "default_effort": "high", "effort_param": "reasoning_effort", "fast": true},
			},
		}, nil
	})
	p.eval(`(location.hash = "#/c/` + uiConv + `", true)`)
	p.until("molten chip without opening the picker", chipIs("model-chip", "Grok 4.7 · 高 · 更快", false), uiWait)
	if named.Load() == 0 {
		t.Fatal("molten chip never named the conversation")
	}
	before := p.asked("cursor.models")
	if before < 1 {
		t.Fatal("the open conversation never read cursor.models")
	}
	p.openModelChoice("model-chip")
	p.until("molten catalog without a synthetic Auto", modelOptionsJS+` === "auto-smart,grok-4.7|low,high|high"`, uiWait)
	if got := p.asked("cursor.models"); got != before {
		t.Fatalf("opening the picker read models again: %d to %d", before, got)
	}
}

// A conversation the computer does not have stops being read. A well-formed
// id is asked a few times first; an id the node calls invalid stops at once.
// One failure of a well-formed id can still be a conversation just created.
func TestPWAMissingConversation(t *testing.T) {
	p := pairedHostsPage(t)
	const missing = "00000000-0000-4000-8000-000000000000"
	const invalid = "bad id"
	const grace = "00000000-0000-4000-8000-0000000000aa"
	var mu sync.Mutex
	reads := map[string]int{}
	var graceReads atomic.Int32
	p.n.Handle("conversation.read", func(_ context.Context, _ Caller, raw json.RawMessage) (any, error) {
		var a struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, err
		}
		mu.Lock()
		reads[a.ID]++
		mu.Unlock()
		switch a.ID {
		case missing:
			return nil, protocol.NewError(protocol.CodeBadRequest, "no such conversation")
		case invalid:
			return nil, protocol.NewError(protocol.CodeBadRequest, "invalid conversation id")
		case grace:
			if graceReads.Add(1) == 1 {
				return nil, protocol.NewError(protocol.CodeBadRequest, "no such conversation")
			}
			return map[string]any{
				"bubbles":          []any{map[string]any{"role": "user", "text": "still on disk", "rowid": 1, "created_at": time.Now().UnixMilli()}},
				"next_after_rowid": 1,
			}, nil
		default:
			return map[string]any{"bubbles": []any{}, "next_after_rowid": 0}, nil
		}
	})
	count := func(id string) int {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		return reads[id]
	}
	gone := `document.getElementById("thread")?.textContent.includes("这个对话已经不在电脑上了") && document.querySelector(".composer")?.hidden === true`
	p.eval(`(location.hash = ` + jsonString("#/c/"+missing) + `, true)`)
	p.until("a missing conversation is terminal", gone, 15*time.Second)
	p.clean("missing conversation")
	stopped := count(missing)
	if stopped < 2 || stopped > 6 {
		t.Fatalf("missing conversation was read %d times; want the short grace then a stop", stopped)
	}
	time.Sleep(4 * time.Second)
	if got := count(missing); got != stopped {
		t.Fatalf("conversation.read kept going after the conversation was gone: %d to %d", stopped, got)
	}
	p.n.EmitData(protocol.EventConversationsChanged, missing, map[string]any{})
	time.Sleep(4 * time.Second)
	if got := count(missing); got != stopped {
		t.Fatalf("a list event read the missing conversation again: %d to %d", stopped, got)
	}

	p.eval(`(location.hash = ` + jsonString("#/c/"+invalid) + `, true)`)
	p.until("an invalid id is terminal at once", gone, uiWait)
	once := count(invalid)
	if once != 1 {
		t.Fatalf("invalid id was read %d times; want 1", once)
	}
	time.Sleep(4 * time.Second)
	if got := count(invalid); got != 1 {
		t.Fatalf("invalid id was read again: %d", got)
	}

	p.eval(`(location.hash = ` + jsonString("#/c/"+grace) + `, true)`)
	p.until("a just-created conversation still opens", `document.getElementById("thread")?.textContent.includes("still on disk") && document.querySelector(".composer") && !document.querySelector(".composer").hidden`, 8*time.Second)
	if graceReads.Load() < 2 {
		t.Fatal("the grace never read the conversation again")
	}
}

// While the list stays open, relative times are written again and a new
// order from the node is applied, without a conversations.changed event.
func TestPWAListOrderAndTimes(t *testing.T) {
	p := pairedHostsPage(t)
	now := time.Now().UnixMilli()
	var mu sync.Mutex
	rows := []map[string]any{
		{"id": "c-new", "title": "Synthetic newer", "workspace": "/synthetic/same", "updated_at": now, "status": "completed"},
		{"id": "c-old", "title": "Synthetic older", "workspace": "/synthetic/same", "updated_at": now - 3*60*1000, "status": "completed"},
	}
	p.lookList("conversations.list", func() []map[string]any {
		mu.Lock()
		defer mu.Unlock()
		out := make([]map[string]any, len(rows))
		copy(out, rows)
		return out
	})
	p.click("refresh list", ".refresh-list", "")
	orderOf := `[...document.querySelectorAll("#conv-list a.conv")].map((a) => a.getAttribute("href")).join(" ")`
	p.until("the refreshed order", orderOf+` === "#/c/c-new #/c/c-old"`, uiWait)
	p.eval(`((li) => { li.dataset.updated = String(Date.now() - 8*60*1000); return true; })(document.querySelector("#conv-list a.conv").closest("li"))`)
	p.until("a relative time written again", `document.querySelector("#conv-list a.conv .when").textContent === "8 分钟"`, 20*time.Second)
	mu.Lock()
	at := time.Now().UnixMilli()
	rows = []map[string]any{
		{"id": "c-old", "title": "Synthetic older", "workspace": "/synthetic/same", "updated_at": at - 8*60*1000, "status": "completed"},
		{"id": "c-new", "title": "Synthetic newer", "workspace": "/synthetic/same", "updated_at": at, "status": "completed"},
	}
	mu.Unlock()
	time.Sleep(2 * time.Second)
	if got := p.hrefs(); got != "#/c/c-new #/c/c-old" {
		t.Fatalf("order changed before the list was read again: %s", got)
	}
	p.until("the list applied a new order without a push", `(() => { const as = [...document.querySelectorAll("#conv-list a.conv")]; return as.map((a) => a.getAttribute("href")).join(" ") === "#/c/c-old #/c/c-new" && as.map((a) => a.querySelector(".when").textContent).join("|") === "8 分钟|刚刚"; })()`, 45*time.Second)
}
