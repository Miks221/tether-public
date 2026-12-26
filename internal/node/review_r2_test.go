package node

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc/rpctest"
	"github.com/Miks221/tether-public/internal/protocol"
)

func TestMoltenFollowCountDropsTheOldest(t *testing.T) {
	f, d := moltenReady(t)
	d.On(rpc.AttachSession(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Hold: true}
	})
	c := &f.n.mx.ctl
	ctxs := make([]context.Context, maxMoltenFollows)
	c.mu.Lock()
	c.follows = map[string]*moltenFollow{}
	for i := 0; i < maxMoltenFollows; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		ctxs[i] = ctx
		c.follows[fmt.Sprintf("old%d", i)] = &moltenFollow{cancel: cancel, seq: int64(i)}
	}
	c.followSeq = int64(maxMoltenFollows)
	c.mu.Unlock()
	f.n.primeMoltenFollow("mol1")
	select {
	case <-ctxs[0].Done():
	case <-time.After(2 * time.Second):
		t.Fatal("the oldest follow stayed open")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.follows["old0"]; ok {
		t.Fatal("the oldest follow is still registered")
	}
	if c.follows["mol1"] == nil {
		t.Fatal("the new follow was not registered")
	}
	if len(c.follows) != maxMoltenFollows {
		t.Fatalf("follows %d", len(c.follows))
	}
	select {
	case <-ctxs[1].Done():
		t.Fatal("a newer follow was closed")
	default:
	}
}

func TestMoltenFollowCoalescesAndKeepsTheEnd(t *testing.T) {
	f, d := moltenReady(t)
	var frames []any
	var full string
	for i := 0; i < 8; i++ {
		part := fmt.Sprintf("p%d", i)
		full += part
		frames = append(frames, map[string]any{"interactionUpdate": map[string]any{"textDelta": map[string]any{"text": part}}})
	}
	d.On(rpc.AttachSession(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Frames: frames}
	})
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return moltenLanded("turn-1", "turn-1") })
	sub := f.n.Hub.Subscribe(32)
	defer sub.Close()
	sub.Watch("mol1", true)
	if _, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"hello molten"}`); err != nil {
		t.Fatal(err)
	}
	var replies []string
	deadline := time.After(underLoad)
	for {
		select {
		case ev := <-sub.Events():
			var m map[string]any
			if json.Unmarshal(ev.Data, &m) != nil || m["type"] != "cursor_molten" {
				continue
			}
			text, _ := m["reply"].(string)
			replies = append(replies, text)
			if text == full {
				if len(replies) >= 8 {
					t.Fatalf("every delta was published: %q", replies)
				}
				return
			}
		case <-deadline:
			t.Fatalf("replies %q", replies)
		}
	}
}

func TestCodexShortenedCardIsRejectOnly(t *testing.T) {
	n := newCodexNode(t, codexTestHome(t))
	long := strings.Repeat("a", 600)
	card := codexAskFrom("item/commandExecution/requestApproval", json.RawMessage(`{"command":"`+long+`","itemId":"cut-1"}`))
	if card.Shortened || card.Detail != long {
		t.Fatalf("a 600-byte command was cut: shortened %v len %d", card.Shortened, len(card.Detail))
	}
	card.Shortened = true
	const conv = "11111111-2222-4333-8444-555555555551"
	p := newCodexPending(conv, "item/commandExecution/requestApproval", nil, card)
	if !n.codex.addAsk(p) {
		t.Fatal("card was not stored")
	}
	_, err := n.codexRespond(context.Background(), Caller{}, json.RawMessage(`{"id":"`+conv+`","tool_call_id":"cut-1","option_id":"accept"}`))
	if code(err) != protocol.CodeBadRequest {
		t.Fatalf("accept on a shortened card: %v", err)
	}
	res, err := n.codexRespond(context.Background(), Caller{}, json.RawMessage(`{"id":"`+conv+`","tool_call_id":"cut-1","option_id":"decline"}`))
	if err != nil {
		t.Fatal(err)
	}
	if res.(map[string]any)["answered"] != true {
		t.Fatalf("%#v", res)
	}
}

func TestCodexAskEscapesControlsBeforeClip(t *testing.T) {
	cmd := "go\nbuild " + "\u202e" + "secret" + "\u200b" + "tail"
	raw, err := json.Marshal(map[string]string{"command": cmd, "itemId": "esc-1"})
	if err != nil {
		t.Fatal(err)
	}
	card := codexAskFrom("item/commandExecution/requestApproval", raw)
	if strings.Contains(card.Detail, "\n") || strings.Contains(card.Detail, "\u202e") || strings.Contains(card.Detail, "\u200b") {
		t.Fatalf("controls stayed in %q", card.Detail)
	}
	if !strings.Contains(card.Detail, `\u{000A}`) || !strings.Contains(card.Detail, `\u{202E}`) || !strings.Contains(card.Detail, `\u{200B}`) {
		t.Fatalf("detail %q", card.Detail)
	}
	if !strings.Contains(card.Detail, "secret") || !strings.Contains(card.Detail, "tail") {
		t.Fatalf("text was dropped: %q", card.Detail)
	}
}

func TestCodexAskIDCollisionRefusesTheCard(t *testing.T) {
	h := &codexHost{}
	const base = "same-ask"
	for i := 0; i < 99; i++ {
		p := newCodexPending("conv", "item/commandExecution/requestApproval", nil, codexAskCard{ToolCallID: base})
		if !h.addAsk(p) {
			t.Fatalf("card %d was refused", i)
		}
	}
	extra := newCodexPending("conv", "item/commandExecution/requestApproval", nil, codexAskCard{ToolCallID: base, Detail: "new"})
	if h.addAsk(extra) {
		t.Fatal("a colliding card replaced one that was already open")
	}
	if h.askN["conv"] != 99 {
		t.Fatalf("ask count %d", h.askN["conv"])
	}
	if h.asks[base] == nil || h.asks[base].card.Detail == "new" {
		t.Fatal("the first card was overwritten")
	}
}

func TestQueueNudgeUsesTheConversationHost(t *testing.T) {
	n, _ := newTestNode(t)
	inbox := newPushInbox(t)
	phone := pairConfirmDevice(t, n, capability.DefaultSet())
	pushTo(t, n, inbox, inbox.sub(phone.Device, "/p"))
	if _, _, err := n.Queue.EnqueueFor(hostCodex, "codex-1", "waiting", "local", "", "", n.now()); err != nil {
		t.Fatal(err)
	}
	n.mu.Lock()
	n.holds["codex-1"] = hold{stop: true, why: "failed", since: n.now().Add(-3 * time.Minute)}
	n.mu.Unlock()
	n.nudgeQueue("codex-1")
	got := inbox.waitPushes(t, 1)
	if got[0].msg.Host != hostCodex || got[0].msg.Conv != "codex-1" || got[0].msg.Type != "error" {
		t.Fatalf("%+v", got[0].msg)
	}
	if _, err := n.rem.roster.SetGrants(phone.Device, nil, []capability.Action{capability.CodexConversationRead}); err != nil {
		t.Fatal(err)
	}
	n.hq.mu.Lock()
	n.hq.faceTold["codex-1"] = false
	n.hq.mu.Unlock()
	n.nudgeQueue("codex-1")
	time.Sleep(300 * time.Millisecond)
	if more := inbox.all(); len(more) != 1 {
		t.Fatalf("a cursor-only device was nudged for Codex:\n%s", inbox.summary())
	}
}

func TestEmptyQueueDropsItsFace(t *testing.T) {
	n, _ := newTestNode(t)
	n.hq.faceKey["gone"] = "h:failed"
	n.hq.faceTold["gone"] = true
	n.hq.wait["gone"] = queueWait{kind: "ask", at: n.now()}
	n.mu.Lock()
	n.holds["kept"] = hold{stop: true, why: "failed", since: n.now()}
	n.mu.Unlock()
	n.hq.faceKey["kept"] = "h:failed"
	n.hq.faceTold["kept"] = true
	n.hq.wait["kept"] = queueWait{kind: "ask", at: n.now()}
	n.hostSweep()
	if _, ok := n.hq.faceKey["gone"]; ok {
		t.Fatal("an empty queue kept its face")
	}
	if _, ok := n.hq.faceTold["gone"]; ok {
		t.Fatal("an empty queue kept its nudge mark")
	}
	if _, ok := n.hq.wait["gone"]; ok {
		t.Fatal("an empty queue kept its wait")
	}
	if n.hq.faceKey["kept"] != "h:failed" || !n.hq.faceTold["kept"] || n.hq.wait["kept"].kind != "ask" {
		t.Fatal("a held queue lost its face")
	}
}
