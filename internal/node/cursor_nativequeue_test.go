package node

import (
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	moltenspec "github.com/Miks221/tether-public/internal/cursor/adapters/v3_32_24/molten"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc/rpctest"
	"github.com/Miks221/tether-public/internal/cursor/moltendb/moltentest"
	"github.com/Miks221/tether-public/internal/protocol"
)

func TestCursorNativeQueueMolten(t *testing.T) {
	f, d := moltenReady(t)
	s := moltenspec.Spec()
	l := moltentest.Layout()
	for _, id := range []string{"from-desktop", "from-phone"} {
		moltentest.PutBlock(t, f.root, "mol1", l, moltentest.HeldKey(l, id), moltentest.HeldBlob(l, id, "other"))
	}
	busy := func(ids ...string) {
		onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "active", s.List.QueuedTurns, ids))
	}
	busy("from-desktop")
	f.step()
	sub := f.n.Hub.Subscribe(16)
	defer sub.Close()
	sub.Watch("mol1", true)
	checkChange := func(ids ...string) {
		t.Helper()
		ev, ok := takeQueueChanged(sub)
		var v queueView
		if !ok || json.Unmarshal(ev.Data, &v) != nil || v.CursorItems == nil || len(*v.CursorItems) != len(ids) {
			t.Fatalf("wanted native change %v, got %s", ids, ev.Data)
		}
		for i, id := range ids {
			if (*v.CursorItems)[i].ID != id {
				t.Fatalf("wrong native order: %s", ev.Data)
			}
		}
		if _, ok := takeQueueChanged(sub); ok {
			t.Fatal("duplicate queue update")
		}
	}
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply {
		busy("from-desktop", "from-phone")
		return moltenLanded("from-phone", "active")
	})
	res, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"from-phone","with_cursor":true}`)
	if err != nil {
		t.Fatal(err)
	}
	got := res.(map[string]any)
	if got["queued"] != true || got["cursor_queue"] != true || got["position"] != 2 || got["item_id"] != "from-phone" || f.n.Queue.Len("mol1") != 0 {
		t.Fatalf("reply %v", got)
	}
	checkChange("from-desktop", "from-phone")
	rows := queueCursor(t, f.n, "mol1").CursorItems
	if rows == nil || len(*rows) != 2 || (*rows)[1].Preview != "from-phone" {
		t.Fatalf("native rows: %+v", rows)
	}
	d.On(rpc.CancelQueuedTurn(), func(rpctest.Call) rpctest.Reply { busy("from-desktop"); return rpctest.Reply{Body: map[string]any{}} })
	if reply, err := call(t, f.n, "queue.cancel", `{"id":"mol1","item_id":"from-phone","with_cursor":true}`); err != nil {
		t.Fatal(err)
	} else if rows := reply.(queueView).CursorItems; rows == nil || len(*rows) != 1 || (*rows)[0].ID != "from-desktop" {
		t.Fatal("cancel reply must retain the other desktop item")
	}
	checkChange("from-desktop")
	if rows := queueCursor(t, f.n, "mol1").CursorItems; rows == nil || len(*rows) != 1 || (*rows)[0].ID != "from-desktop" {
		t.Fatalf("cancel: %v", rows)
	}
	onSessions(d, daemonRow("mol1", s.Enums.SessionIdle))
	f.step()
	checkChange()
	if rows := queueCursor(t, f.n, "mol1").CursorItems; rows == nil || len(*rows) != 0 || len(d.CallsTo(rpc.SendMessage())) != 1 || f.n.Queue.Len("mol1") != 0 {
		t.Fatal("desktop drain left a duplicate")
	}
}

func TestCursorNativeQueueMoltenBecameBusy(t *testing.T) {
	f, d := moltenReady(t)
	s := moltenspec.Spec()
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply {
		onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "other", s.List.QueuedTurns, []string{"next"}))
		return moltenLanded("next", "other")
	})
	res, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"late","with_cursor":true}`)
	if err != nil || res.(map[string]any)["cursor_queue"] != true || f.n.Queue.Len("mol1") != 0 || len(d.CallsTo(rpc.SendMessage())) != 1 {
		t.Fatalf("busy race: %v %v", res, err)
	}
}

func TestCursorNativeQueueMoltenRace(t *testing.T) {
	f, d := moltenReady(t)
	s := moltenspec.Spec()
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "active"))
	f.step()
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return moltenLanded("next", "next") })
	res, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"late","with_cursor":true}`)
	if err != nil || res.(map[string]any)["sent"] != true || f.n.Queue.Len("mol1") != 0 {
		t.Fatalf("race: %v %v", res, err)
	}
}

// Only the desktop knows a turn started between the previous poll and submit.
func TestCursorNativeQueueGlassBecameBusy(t *testing.T) {
	n := startBridgeNode(t)
	var ordinary, queued atomic.Int32
	glassBridge(t, n, func(op string, args json.RawMessage) (any, string) {
		switch op {
		case "follow":
			return map[string]any{"mode": "queue", "native_queue": true}, ""
		case "submit":
			var req struct{ Enqueue, Now bool }
			if json.Unmarshal(args, &req) != nil || req.Now {
				return nil, "invalid submit"
			}
			if !req.Enqueue {
				ordinary.Add(1)
				return nil, "busy"
			}
			queued.Add(1)
			return map[string]any{"item_id": "native-1", "position": 1}, ""
		}
		return nil, "unsupported"
	})
	res, err := call(t, n, "conversation.send", `{"id":"c-front","text":"next","with_cursor":true}`)
	if err != nil || res.(map[string]any)["cursor_queue"] != true || n.Queue.Len("c-front") != 0 || ordinary.Load() != 1 || queued.Load() != 1 {
		t.Fatalf("reply %v err %v, ordinary %d native %d", res, err, ordinary.Load(), queued.Load())
	}
}

func TestCursorNativeQueueGlass(t *testing.T) {
	for _, tc := range []string{"native", "old", "unconfirmed", "backlog", "busy"} {
		t.Run(tc, func(t *testing.T) {
			n, _ := startBridgeNodeLogs(t)
			fb := glassBridge(t, n, func(op string, args json.RawMessage) (any, string) {
				switch op {
				case "follow":
					return map[string]any{"mode": "queue", "native_queue": tc != "old"}, ""
				case "submit":
					var req struct{ Enqueue, Now bool }
					if json.Unmarshal(args, &req) != nil || !req.Enqueue || req.Now {
						return nil, "invalid submit"
					}
					if tc == "unconfirmed" {
						return nil, "failed: unconfirmed"
					}
					if tc == "busy" {
						return nil, "busy"
					}
					return map[string]any{"item_id": "native-2", "position": 2}, ""
				}
				return nil, "unsupported"
			})
			fb.send(BridgeState{Active: "c1", InputReady: true, Focused: true, Glass: true, GlassReady: true, Queued: []CursorQueued{{Conversation: "c1", ID: "native-1", Text: "existing"}}})
			waitQueued(t, n, "c1", 1)
			if tc == "backlog" {
				if _, _, err := n.Queue.Enqueue("c1", "first", "local", time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			res, err := call(t, n, "conversation.send", `{"id":"c1","text":"next","with_cursor":true}`)
			if tc == "unconfirmed" {
				if code(err) != protocol.CodeUnavailable || n.Queue.Len("c1") != 0 || !n.held("c1") {
					t.Fatalf("uncertain: %v %v", res, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got := res.(map[string]any)
			if tc == "native" {
				if got["cursor_queue"] != true || got["item_id"] != "native-2" || n.Queue.Len("c1") != 0 {
					t.Fatalf("native: %v", got)
				}
				return
			}
			if got["queued"] != true || got["cursor_queue"] != nil || n.Queue.Len("c1") == 0 {
				t.Fatalf("local fallback %v", got)
			}
		})
	}
}
