package node

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	moltenspec "github.com/Miks221/tether-public/internal/cursor/adapters/v3_32_24/molten"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc/rpctest"
	"github.com/Miks221/tether-public/internal/protocol"
)

func TestMoltenShareSendRules(t *testing.T) {
	f, d := moltenReady(t)
	f.n.hq.settle = 20 * time.Millisecond
	stubShareRelay(f.n)
	sh := createShare(t, f.n, `{"host":"cursor","conversation":"mol1","history":"all","mode":"send"}`)
	_, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"pic","attachments":["a.png"]}`)
	if code(err) != protocol.CodeUnsupported {
		t.Fatalf("picture send: %v", err)
	}
	if len(d.CallsTo(rpc.SendMessage())) != 0 {
		t.Fatal("a picture was sent")
	}

	s := moltenspec.Spec()
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-run"))
	f.step()
	res, err := f.n.Do(context.Background(), guestCaller(sh.ID), "share.send", json.RawMessage(`{"text":"from the guest"}`))
	if err != nil {
		t.Fatal(err)
	}
	got := res.(map[string]any)
	if got["queued"] != true {
		t.Fatalf("%#v", got)
	}
	items := f.n.Queue.List("mol1")
	if len(items) != 1 || items[0].Host != hostCursorMolten || items[0].Share != sh.ID || items[0].Text != "from the guest" {
		t.Fatalf("%+v", items)
	}
	if len(d.CallsTo(rpc.SendMessage())) != 0 {
		t.Fatal("sent while the turn was running")
	}

	onSessions(d, daemonRow("mol1", s.Enums.SessionIdle, s.List.LastOutcome, s.Enums.OutcomeCompleted))
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return moltenLanded("turn-next", "turn-next") })
	f.step()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && len(d.CallsTo(rpc.SendMessage())) == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	calls := d.CallsTo(rpc.SendMessage())
	if len(calls) != 1 {
		t.Fatalf("sends %d", len(calls))
	}
	assertSendShape(t, decodeBody(t, calls[0].Body), "mol1", "from the guest")

	d.Stop()
	f.step()
	_, err = f.n.Do(context.Background(), guestCaller(sh.ID), "share.send", json.RawMessage(`{"text":"after it left"}`))
	if code(err) != protocol.CodeUnavailable {
		t.Fatalf("daemon gone: %v", err)
	}
	d.Restart()
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-run"))
	f.step()
	limited := false
	for i := 0; i < 12; i++ {
		_, err := f.n.Do(context.Background(), guestCaller(sh.ID), "share.send", json.RawMessage(`{"text":"more"}`))
		if code(err) == protocol.CodeRateLimited {
			limited = true
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if !limited {
		t.Fatal("share rate limit did not hold")
	}
}

func TestMoltenShareReadNoInteractions(t *testing.T) {
	f, d := moltenReady(t)
	h := &snapHold{}
	show(t, f, d, h, shellItem("turn-9:host:1", secretCmd, nil))
	_, owner := pageMap(t, f.n)
	if !strings.Contains(owner, secretCmd) || !strings.Contains(owner, `"interactions"`) {
		t.Fatal("owner read has no interaction")
	}
	stubShareRelay(f.n)
	sh := createShare(t, f.n, `{"host":"cursor","conversation":"mol1","history":"all","mode":"read"}`)
	page, err := f.n.Do(context.Background(), guestCaller(sh.ID), "share.read", json.RawMessage(`{"limit":40}`))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(page)
	text := string(raw)
	for _, leaked := range []string{secretCmd, `"interactions"`, "execApproval", "asks", "need network", "/tmp/work"} {
		if strings.Contains(text, leaked) {
			t.Fatalf("guest read has %s: %s", leaked, text)
		}
	}
	for _, ev := range f.n.Events.Recent("mol1", 20) {
		if strings.Contains(string(ev.Data), `"interrupt"`) && guestEventOK(ev, sh.ID) {
			t.Fatalf("guest would receive %s", ev.Data)
		}
	}
}
