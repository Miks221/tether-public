package node

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/codex"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/webpush"
)

const (
	codexAskA = "01a16779-0000-7000-8000-000000000011"
	codexAskB = "01a16779-0000-7000-8000-000000000012"
	codexAskC = "01a16779-0000-7000-8000-000000000013"
	codexAskD = "01a16779-0000-7000-8000-000000000014"
)

type codexDecided struct {
	id     string
	result any
	err    error
}

type blockingTurn struct {
	fakeFirstTurn
	cancel context.CancelFunc
}

func (b *blockingTurn) Interrupt(ctx context.Context) error {
	b.cancel()
	return b.fakeFirstTurn.Interrupt(ctx)
}

// codexTurnRig replaces the first turn with one that asks and waits.
type codexTurnRig struct {
	t     *testing.T
	n     *Node
	mu    sync.Mutex
	next  string
	turns map[string]*blockingTurn
	got   chan codexDecided
}

func newCodexTurnRig(t *testing.T, n *Node) *codexTurnRig {
	t.Helper()
	r := &codexTurnRig{t: t, n: n, turns: map[string]*blockingTurn{}, got: make(chan codexDecided, 8)}
	restoreStart, restoreOpen := startFirstTurn, codex.OpenThread
	codex.OpenThread = func(string) error { return nil }
	startFirstTurn = func(_ context.Context, _ codex.Paths, _, _ string, opt codex.TurnOptions, created func(string)) (firstTurn, error) {
		r.mu.Lock()
		id := r.next
		r.mu.Unlock()
		if !codex.ValidID(id) {
			t.Fatalf("test did not name a thread id")
		}
		created(id)
		ctx, cancel := context.WithCancel(context.Background())
		ft := &blockingTurn{fakeFirstTurn: fakeFirstTurn{id: id, done: make(chan struct{})}, cancel: cancel}
		r.mu.Lock()
		r.turns[id] = ft
		r.mu.Unlock()
		params := []byte(`{"command":"touch approved.txt","itemId":"` + id + `","cwd":"/tmp/ws"}`)
		go func() {
			res, err := opt.Decide(ctx, id, "item/commandExecution/requestApproval", params)
			r.got <- codexDecided{id, res, err}
		}()
		return ft, nil
	}
	t.Cleanup(func() {
		startFirstTurn, codex.OpenThread = restoreStart, restoreOpen
		r.mu.Lock()
		defer r.mu.Unlock()
		for _, ft := range r.turns {
			ft.cancel()
			select {
			case <-ft.done:
			default:
				close(ft.done)
			}
		}
	})
	return r
}

func (r *codexTurnRig) start(id string) {
	r.t.Helper()
	r.mu.Lock()
	r.next = id
	r.mu.Unlock()
	ws := r.t.TempDir()
	res, err := doCodex(r.t, r.n, "codex.conversation.new", map[string]any{"workspace": ws, "prompt": "touch a file"})
	if err != nil {
		r.t.Fatal(err)
	}
	if !strings.Contains(string(res), id) {
		r.t.Fatalf("new: %s", res)
	}
}

func waitCodexAsking(t *testing.T, n *Node, id string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if n.codex.asking(id) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("conversation %s is not waiting on an approval", id)
}

func waitCodexSlots(t *testing.T, n *Node, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	var got int
	for time.Now().Before(deadline) {
		n.codex.mu.Lock()
		got = n.codex.slots
		n.codex.mu.Unlock()
		if got == want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("slots = %d, want %d", got, want)
}

func TestCodexApprovalForwarding(t *testing.T) {
	home := codexTestHome(t)
	n := newCodexNode(t, home)
	r := newCodexTurnRig(t, n)
	for _, tc := range []struct {
		name, option, decision string
	}{
		{"accept", "accept", "accept"},
		{"session", "acceptForSession", "acceptForSession"},
		{"decline", "decline", "decline"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r.start(codexAskA)
			waitCodexAsking(t, n, codexAskA)
			waitCodexSlots(t, n, 0)
			if n.hostSummary()[hostCodex].Asking < 1 {
				t.Fatalf("host summary %+v", n.hostSummary()[hostCodex])
			}
			res, err := doCodex(t, n, "codex.interaction.respond", map[string]any{"id": codexAskA, "tool_call_id": codexAskA, "option_id": tc.option})
			if err != nil || !strings.Contains(string(res), `"answered":true`) {
				t.Fatalf("respond %s %v", res, err)
			}
			select {
			case d := <-r.got:
				if d.err != nil {
					t.Fatal(d.err)
				}
				raw, _ := json.Marshal(d.result)
				if !strings.Contains(string(raw), `"decision":"`+tc.decision+`"`) {
					t.Fatalf("result %s", raw)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("the turn did not get the decision")
			}
			waitCodexSlots(t, n, 1)
			r.mu.Lock()
			close(r.turns[codexAskA].done)
			delete(r.turns, codexAskA)
			r.mu.Unlock()
			waitCodexSlots(t, n, 0)
		})
	}
}

func TestCodexApprovalSettledOnTheDesktop(t *testing.T) {
	n := newCodexNode(t, codexTestHome(t))
	r := newCodexTurnRig(t, n)
	sub := n.Hub.Subscribe(16)
	sub.Watch(codexAskA, true)
	r.start(codexAskA)
	waitCodexSlots(t, n, 0)
	n.codexSettledElsewhere(codexAskA, codexAskA)
	select {
	case d := <-r.got:
		if d.err == nil {
			t.Fatal("a desktop answer still produced a result for the app-server")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the waiter did not stop")
	}
	sawClear := false
	deadline := time.Now().Add(2 * time.Second)
	for !sawClear && time.Now().Before(deadline) {
		ev := next(t, sub)
		if strings.Contains(string(ev.Data), `"ask_cleared":"`+codexAskA+`"`) {
			sawClear = true
		}
	}
	if !sawClear {
		t.Fatal("the phone card was not cleared")
	}
	res, err := doCodex(t, n, "codex.interaction.respond", map[string]any{"id": codexAskA, "tool_call_id": codexAskA, "option_id": "accept"})
	if err != nil || !strings.Contains(string(res), `"resolved":true`) || strings.Contains(string(res), `"answered":true`) {
		t.Fatalf("late answer %s %v", res, err)
	}
}

func TestCodexApprovalInterruptWhilePending(t *testing.T) {
	n := newCodexNode(t, codexTestHome(t))
	r := newCodexTurnRig(t, n)
	r.start(codexAskA)
	waitCodexSlots(t, n, 0)
	if _, err := doCodex(t, n, "codex.conversation.interrupt", map[string]any{"id": codexAskA}); err != nil {
		t.Fatal(err)
	}
	select {
	case d := <-r.got:
		if d.err == nil {
			t.Fatal("interrupt still answered the approval")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("interrupt did not release the waiter")
	}
	res, err := doCodex(t, n, "codex.interaction.respond", map[string]any{"id": codexAskA, "tool_call_id": codexAskA, "option_id": "decline"})
	if err != nil || !strings.Contains(string(res), `"resolved":true`) {
		t.Fatalf("answer after interrupt %s %v", res, err)
	}
	if n.codex.asking(codexAskA) {
		t.Fatal("the card is still open")
	}
}

func TestCodexParkedApprovalsDoNotStarve(t *testing.T) {
	n := newCodexNode(t, codexTestHome(t))
	r := newCodexTurnRig(t, n)
	for _, id := range []string{codexAskA, codexAskB, codexAskC} {
		r.start(id)
		waitCodexSlots(t, n, 0)
	}
	r.start(codexAskD)
	waitCodexSlots(t, n, 0)
	if _, err := doCodex(t, n, "codex.conversation.new", map[string]any{"workspace": "relative", "prompt": "x"}); err == nil {
		t.Fatal("a bad workspace was accepted")
	}
}

func TestCodexApprovalPushAndRead(t *testing.T) {
	n := newCodexNode(t, codexTestHome(t))
	inbox := newPushInbox(t)
	phone := pairConfirmDevice(t, n, capability.DefaultSet())
	pushTo(t, n, inbox, inbox.sub(phone.Device, "/p"))
	r := newCodexTurnRig(t, n)
	r.start(codexAskA)
	waitCodexSlots(t, n, 0)
	pushes := inbox.waitPushes(t, 1)
	if m := pushes[0].msg; m.Type != webpush.KindAsk || m.Host != hostCodex || m.Conv != codexAskA {
		t.Fatalf("ask push %+v", m)
	}
	p := newCodexPending(codexIdle, "item/commandExecution/requestApproval", nil, codexAskFrom("item/commandExecution/requestApproval", json.RawMessage(`{"command":"touch approved.txt","itemId":"item-idle"}`)))
	n.codex.addAsk(p)
	res, err := doCodex(t, n, "codex.conversation.read", map[string]any{"id": codexIdle})
	if err != nil || !strings.Contains(string(res), `"tool_call_id":"item-idle"`) || !strings.Contains(string(res), "仅这一次") || !strings.Contains(string(res), "本对话都允许") {
		t.Fatalf("read %s %v", res, err)
	}
}

func TestCodexApprovalCards(t *testing.T) {
	cmd := codexAskFrom("item/commandExecution/requestApproval", json.RawMessage(`{"command":"touch approved.txt","reason":"create a marker","itemId":"i1","availableDecisions":["accept","decline"]}`))
	if cmd.Title != "create a marker" || cmd.Detail != "touch approved.txt" || len(cmd.Options) != 2 || cmd.Options[0].Name != "仅这一次" || cmd.Options[1].Name != "拒绝" {
		t.Fatalf("command card %+v", cmd)
	}
	long := strings.Repeat("a", 600)
	cut := codexAskFrom("item/commandExecution/requestApproval", json.RawMessage(`{"command":"`+long+`","itemId":"i2"}`))
	if cut.Shortened || cut.Oversize || cut.Detail != long {
		t.Fatalf("long command shortened %v oversize %v len %d", cut.Shortened, cut.Oversize, len(cut.Detail))
	}
	bigger := strings.Repeat("b", maxAskForm+8)
	over := codexAskFrom("item/commandExecution/requestApproval", json.RawMessage(`{"command":"`+bigger+`","itemId":"i2b"}`))
	if !over.Oversize || over.Detail != "" || over.Title != "" || len(over.Options) != 1 || over.Options[0] != codexOptNo {
		t.Fatalf("oversize command %+v", over)
	}
	perm := json.RawMessage(`{"permissions":{"network":{"enabled":true}},"reason":"need net","itemId":"i3"}`)
	card := codexAskFrom("item/permissions/requestApproval", perm)
	if len(card.Options) != 3 || card.Options[1].ID != "acceptForSession" {
		t.Fatalf("permission card %+v", card)
	}
	res, err := codexApprovalResult("item/permissions/requestApproval", "acceptForSession", perm)
	raw, _ := json.Marshal(res)
	if err != nil || !strings.Contains(string(raw), `"scope":"session"`) || !strings.Contains(string(raw), `"enabled":true`) {
		t.Fatalf("permission result %s %v", raw, err)
	}
	denied, _ := codexApprovalResult("item/permissions/requestApproval", "decline", perm)
	if !approvalShapeEmpty(denied) {
		t.Fatalf("deny %#v", denied)
	}
	mcp := codexAskFrom("mcpServer/elicitation/request", json.RawMessage(`{"serverName":"demo","threadId":"t","message":"continue?"}`))
	if len(mcp.Options) != 2 || mcp.Options[0].Name != "允许" || mcp.Options[1].ID != "decline" || mcp.Detail != "continue?" {
		t.Fatalf("mcp card %+v", mcp)
	}
	got, err := codexApprovalResult("mcpServer/elicitation/request", "accept", nil)
	raw, _ = json.Marshal(got)
	if err != nil || !strings.Contains(string(raw), `"action":"accept"`) {
		t.Fatalf("mcp result %s %v", raw, err)
	}
	if _, err := codexApprovalResult("mcpServer/elicitation/request", "acceptForSession", nil); err == nil {
		t.Fatal("mcp accepted a session decision")
	}
	legacy, err := codexApprovalResult("execCommandApproval", "accept", nil)
	raw, _ = json.Marshal(legacy)
	if err != nil || string(raw) != `{"decision":"approved"}` {
		t.Fatalf("legacy %s %v", raw, err)
	}
}

func approvalShapeEmpty(v any) bool {
	m, _ := v.(map[string]any)
	p, _ := m["permissions"].(map[string]any)
	return len(p) == 0 && m["scope"] == "turn"
}

func TestCodexRespondRejectsABadOption(t *testing.T) {
	n := newCodexNode(t, codexTestHome(t))
	r := newCodexTurnRig(t, n)
	r.start(codexAskA)
	waitCodexSlots(t, n, 0)
	_, err := doCodex(t, n, "codex.interaction.respond", map[string]any{"id": codexAskA, "tool_call_id": codexAskA, "option_id": "acceptWithExecpolicyAmendment"})
	wantCode(t, err, protocol.CodeBadRequest, "option")
	if !n.codex.asking(codexAskA) {
		t.Fatal("a bad option cleared the card")
	}
}

// An approval too big to show keeps its refusal, and only the refusal
// answers it.
func TestCodexOversizeKeepsReject(t *testing.T) {
	n := newCodexNode(t, codexTestHome(t))
	bigger := strings.Repeat("b", maxAskForm+8)
	for _, method := range []string{"item/commandExecution/requestApproval", "mcpServer/elicitation/request"} {
		raw, _ := json.Marshal(map[string]any{"command": bigger, "message": bigger, "itemId": "over-1"})
		card := codexAskFrom(method, raw)
		if !card.Oversize || len(card.Options) != 1 || card.Options[0] != codexOptNo {
			t.Fatalf("%s: oversize card %+v", method, card)
		}
	}
	card := codexAskFrom("item/commandExecution/requestApproval", json.RawMessage(`{"command":"`+bigger+`","itemId":"over-1"}`))
	card.Options = append(card.Options, codexOptOnce)
	const conv = "11111111-2222-4333-8444-555555555552"
	p := newCodexPending(conv, "item/commandExecution/requestApproval", nil, card)
	if !n.codex.addAsk(p) {
		t.Fatal("card was not stored")
	}
	_, err := n.codexRespond(context.Background(), Caller{}, json.RawMessage(`{"id":"`+conv+`","tool_call_id":"over-1","option_id":"accept"}`))
	if code(err) != protocol.CodeBadRequest {
		t.Fatalf("accept on an oversize card: %v", err)
	}
	res, err := n.codexRespond(context.Background(), Caller{}, json.RawMessage(`{"id":"`+conv+`","tool_call_id":"over-1","option_id":"decline"}`))
	if err != nil || res.(map[string]any)["answered"] != true {
		t.Fatalf("decline on an oversize card: %#v %v", res, err)
	}
}
