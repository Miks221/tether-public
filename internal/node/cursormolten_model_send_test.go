package node

import (
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
	moltenspec "github.com/Miks221/tether-public/internal/cursor/adapters/v3_32_24/molten"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc/rpctest"
	"github.com/Miks221/tether-public/internal/protocol"
)

func moltenSendParams(t *testing.T, body map[string]any) (id string, params map[string]string, maxMode bool, present bool) {
	t.Helper()
	b := moltenspec.Spec()
	raw, ok := body[b.Models.Requested]
	if !ok || raw == nil {
		return "", nil, false, false
	}
	rm, _ := raw.(map[string]any)
	id, _ = rm[b.Models.ID].(string)
	maxMode, _ = rm[b.Models.MaxMode].(bool)
	params = map[string]string{}
	arr, _ := rm[b.Models.Params].([]any)
	for _, p := range arr {
		row, _ := p.(map[string]any)
		pid, _ := row[b.Models.ParamID].(string)
		val, _ := row[b.Models.Value].(string)
		params[pid] = val
	}
	return id, params, maxMode, true
}

func TestMoltenSendCarriesRequestedModel(t *testing.T) {
	f, d := moltenReady(t)
	onGrokModels(d)
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return moltenLanded("turn-1", "turn-1") })
	_, err := call(t, f.n, "conversation.send", moltenNewArgs(t, map[string]any{
		"id": "mol1", "text": "hello", "model": "grok-4.7", "effort": "high", "fast": true,
	}))
	if err != nil {
		t.Fatal(err)
	}
	calls := d.CallsTo(rpc.SendMessage())
	if len(calls) != 1 {
		t.Fatalf("sends %d", len(calls))
	}
	id, params, maxMode, ok := moltenSendParams(t, decodeBody(t, calls[0].Body))
	if !ok || id != "grok-4.7" || maxMode || params["reasoning_effort"] != "high" || params["fast"] != "true" {
		t.Fatalf("requested id=%s max=%v params=%v", id, maxMode, params)
	}
}

func TestMoltenSendQueuedChoiceAndStopNow(t *testing.T) {
	f, d := moltenReady(t)
	f.n.hq.settle = 20 * time.Millisecond
	onGrokModels(d)
	s := moltenspec.Spec()
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-run"))
	f.step()
	res, err := call(t, f.n, "conversation.send", moltenNewArgs(t, map[string]any{
		"id": "mol1", "text": "while it runs", "model": "grok-4.7", "effort": "high", "fast": true,
	}))
	if err != nil {
		t.Fatal(err)
	}
	got := res.(map[string]any)
	if got["queued"] != true {
		t.Fatalf("%v", got)
	}
	if len(d.CallsTo(rpc.SendMessage())) != 0 {
		t.Fatal("sent while the turn was running")
	}
	items := f.n.Queue.List("mol1")
	if len(items) != 1 || items[0].Model != "grok-4.7" || items[0].Effort != "high" || items[0].Fast == nil || !*items[0].Fast {
		t.Fatalf("queued choice %+v", items)
	}
	d.On(rpc.InterruptTurn(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Body: map[string]any{"interrupted": true}}
	})
	res, err = call(t, f.n, "conversation.send", moltenNewArgs(t, map[string]any{
		"id": "mol1", "item_id": items[0].ID, "now": true,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if got = res.(map[string]any); got["how"] != "stop" {
		t.Fatalf("%v", got)
	}
	if len(d.CallsTo(rpc.SendMessage())) != 0 {
		t.Fatal("sent into a running turn")
	}
	onSessions(d, daemonRow("mol1", s.Enums.SessionIdle, s.List.LastOutcome, s.Enums.OutcomeInterrupted))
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
	id, params, maxMode, ok := moltenSendParams(t, decodeBody(t, calls[0].Body))
	if !ok || id != "grok-4.7" || maxMode || params["reasoning_effort"] != "high" || params["fast"] != "true" {
		t.Fatalf("requested id=%s max=%v params=%v", id, maxMode, params)
	}
	if decodeBody(t, calls[0].Body)[s.Send.Text] != "while it runs" {
		t.Fatalf("text %#v", decodeBody(t, calls[0].Body))
	}
}

func TestMoltenSendStickyThenDefault(t *testing.T) {
	f, d := moltenReady(t)
	onGrokModels(d)
	var turn int
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply {
		turn++
		name := "turn-" + string(rune('0'+turn))
		return moltenLanded(name, name)
	})
	if _, err := call(t, f.n, "conversation.send", moltenNewArgs(t, map[string]any{
		"id": "mol1", "text": "first", "model": "grok-4.7", "effort": "low",
	})); err != nil {
		t.Fatal(err)
	}
	if _, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"second"}`); err != nil {
		t.Fatal(err)
	}
	calls := d.CallsTo(rpc.SendMessage())
	if len(calls) != 2 {
		t.Fatalf("sends %d", len(calls))
	}
	id, params, _, ok := moltenSendParams(t, decodeBody(t, calls[1].Body))
	if !ok || id != "grok-4.7" || params["reasoning_effort"] != "low" {
		t.Fatalf("sticky id=%s params=%v present=%v", id, params, ok)
	}
	if _, err := call(t, f.n, "conversation.send", moltenNewArgs(t, map[string]any{
		"id": "mol1", "text": "third", "model": "default",
	})); err != nil {
		t.Fatal(err)
	}
	calls = d.CallsTo(rpc.SendMessage())
	if len(calls) != 3 {
		t.Fatalf("sends %d", len(calls))
	}
	if _, _, _, ok := moltenSendParams(t, decodeBody(t, calls[2].Body)); ok {
		t.Fatal("default carried a requestedModel")
	}
	if _, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"fourth"}`); err != nil {
		t.Fatal(err)
	}
	calls = d.CallsTo(rpc.SendMessage())
	if _, _, _, ok := moltenSendParams(t, decodeBody(t, calls[3].Body)); ok {
		t.Fatal("the cleared choice came back")
	}
}

func TestMoltenModelSelectSticks(t *testing.T) {
	f, d := moltenReady(t)
	onGrokModels(d)
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return moltenLanded("turn-1", "turn-1") })
	if _, err := call(t, f.n, "cursor.model.select", `{"id":"mol1","model_id":"grok-4.7","effort":"high","fast":false}`); err != nil {
		t.Fatal(err)
	}
	if len(d.CallsTo(rpc.SendMessage())) != 0 {
		t.Fatal("select sent a message")
	}
	if _, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"uses the pick"}`); err != nil {
		t.Fatal(err)
	}
	id, params, _, ok := moltenSendParams(t, decodeBody(t, d.CallsTo(rpc.SendMessage())[0].Body))
	if !ok || id != "grok-4.7" || params["reasoning_effort"] != "high" || params["fast"] != "false" {
		t.Fatalf("id=%s params=%v present=%v", id, params, ok)
	}
}

func TestMoltenSendPicturesStillRefused(t *testing.T) {
	f, d := moltenReady(t)
	_, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"hi","attachments":["pic"]}`)
	if code(err) != protocol.CodeUnsupported || !strings.Contains(err.Error(), "pictures") || !strings.Contains(err.Error(), "nothing was sent") {
		t.Fatalf("%v", err)
	}
	if len(d.CallsTo(rpc.SendMessage())) != 0 {
		t.Fatal("a picture was sent")
	}
}

func TestMoltenSendRefusesMissingModelFields(t *testing.T) {
	f, d := moltenReady(t)
	b, _ := f.n.moltenBundle()
	blank := *b
	blank.Models = adapters.DaemonModels{}
	moltenBundleHook = func(*Node) *adapters.Bundle { return &blank }
	t.Cleanup(func() { moltenBundleHook = nil })
	_, err := call(t, f.n, "conversation.send", moltenNewArgs(t, map[string]any{
		"id": "mol1", "text": "hi", "model": "grok-4.7",
	}))
	if code(err) != protocol.CodeUnsupported || !strings.Contains(err.Error(), "nothing was sent") {
		t.Fatalf("%v", err)
	}
	if len(d.CallsTo(rpc.SendMessage())) != 0 || len(d.CallsTo(rpc.ListModels())) != 0 {
		t.Fatal("a model this Cursor cannot name was sent")
	}
}

func TestMoltenSendRefusesMaxOnly(t *testing.T) {
	f, d := moltenReady(t)
	onGrokModels(d)
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return moltenLanded("turn-1", "turn-1") })
	_, err := call(t, f.n, "conversation.send", moltenNewArgs(t, map[string]any{
		"id": "mol1", "text": "hi", "model": "max-only",
	}))
	if code(err) != protocol.CodeBadRequest || !strings.Contains(err.Error(), "Max Mode") || !strings.Contains(err.Error(), "nothing was sent") {
		t.Fatalf("%v", err)
	}
	_, err = call(t, f.n, "conversation.send", moltenNewArgs(t, map[string]any{
		"id": "mol1", "text": "hi", "model": "grok-4.7", "effort": "xhigh",
	}))
	if code(err) != protocol.CodeBadRequest || !strings.Contains(err.Error(), "Max Mode") || !strings.Contains(err.Error(), "nothing was sent") {
		t.Fatalf("effort: %v", err)
	}
	if len(d.CallsTo(rpc.SendMessage())) != 0 {
		t.Fatal("a Max-only choice was sent")
	}
}
