package node

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/hooks"
	"github.com/Miks221/tether-public/internal/protocol"
)

func TestWindowToolsGoToEveryWindow(t *testing.T) {
	n, logs := startBridgeNodeLogs(t)
	var bridges []*fakeBridge
	for i, reply := range []func(op string, args json.RawMessage) (any, string){
		func(op string, _ json.RawMessage) (any, string) {
			if op == "inspect" {
				return map[string]any{"counts": map[string]any{"prompt": map[string]int{"all": 1, "visible": 1}}}, ""
			}
			return map[string]bool{"reloading": true}, ""
		},
		func(string, json.RawMessage) (any, string) { return nil, "busy" },
		func(string, json.RawMessage) (any, string) { return nil, "unsupported" },
	} {
		fb, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{Workspace: "/C:/w/proj", WindowID: i + 1})
		if err != nil {
			t.Fatal(err)
		}
		fb.mu.Lock()
		fb.reply = reply
		fb.mu.Unlock()
		fb.send(BridgeState{})
		bridges = append(bridges, fb)
		waitFor(t, time.Second, func() bool { return n.br.count() == i+1 })
	}

	out, err := call(t, n, actionCursorReload, ``)
	if err != nil {
		t.Fatal(err)
	}
	res := out.([]WindowResult)
	if len(res) != 3 || res[0].Window != 1 || string(res[0].Result) != `{"reloading":true}` || res[0].Error != "" {
		t.Fatalf("reload: %+v", res)
	}
	if !strings.Contains(res[1].Error, "generating") || !strings.Contains(res[2].Error, "patch Cursor again") {
		t.Fatalf("reload refusals: %+v", res)
	}
	if strings.Count(logs.String(), `"msg":"cursor window reload requested"`) != 1 {
		t.Fatal("a reload is not logged once per window that took it")
	}
	if again, _ := call(t, n, actionCursorReload, ``); !strings.Contains(again.([]WindowResult)[0].Error, "generating or a request") {
		t.Fatalf("a second reload of a reloading window: %+v", again)
	}
	out, err = call(t, n, actionCursorInspect, `{}`)
	if err != nil {
		t.Fatal(err)
	}
	if res := out.([]WindowResult); len(res) != 3 || !strings.Contains(string(res[0].Result), `"visible":1`) {
		t.Fatalf("inspect: %+v", res)
	}
	for i, fb := range bridges {
		want := []string{"reload", "reload", "inspect"}
		if i == 0 {
			want = []string{"reload", "inspect"} // reloading: the second reload never reached it
		}
		ops := fb.opList()
		if len(ops) != len(want) {
			t.Fatalf("window %d ops %v, want %v", i+1, ops, want)
		}
		for j := range want {
			if !strings.HasPrefix(ops[j], want[j]) {
				t.Fatalf("window %d ops %v, want %v", i+1, ops, want)
			}
		}
	}
}

// A conversation of the window's folder that the hooks see generating
// keeps the window from reloading; the bridge is not asked.
func TestWindowReloadWaitsForATurn(t *testing.T) {
	n := startBridgeNode(t)
	fb, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{Workspace: "/C:/w/proj", WindowID: 1})
	if err != nil {
		t.Fatal(err)
	}
	fb.send(BridgeState{})
	waitFor(t, time.Second, func() bool { return n.br.Connected() })
	ws := n.br.list()[0].workspace
	n.observe(hooks.Result{Conversation: "c9", Turn: hooks.TurnBusy, Workspace: ws})
	out, err := call(t, n, actionCursorReload, ``)
	if err != nil {
		t.Fatal(err)
	}
	if res := out.([]WindowResult); len(res) != 1 || !strings.Contains(res[0].Error, "hooks report") || !strings.Contains(res[0].Error, "by hand") {
		t.Fatalf("reload mid-turn: %+v", res)
	}
	n.observe(hooks.Result{Conversation: "c9", Turn: hooks.TurnIdle, Workspace: ws})
	if out, err = call(t, n, actionCursorReload, ``); err != nil || out.([]WindowResult)[0].Error != "" {
		t.Fatalf("reload after the turn: %+v %v", out, err)
	}
	if ops := fb.opList(); len(ops) != 1 || !strings.HasPrefix(ops[0], "reload") {
		t.Fatalf("ops %v", ops)
	}
}

// An agent window holds every folder's agents: any conversation the hooks
// see generating keeps it from reloading.
func TestWindowReloadOfAnAgentWindowWaitsForAnyTurn(t *testing.T) {
	n := startBridgeNode(t)
	fb, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{WindowID: 1})
	if err != nil {
		t.Fatal(err)
	}
	fb.send(BridgeState{Glass: true})
	waitFor(t, time.Second, func() bool { return n.br.glass() != nil })
	n.observe(hooks.Result{Conversation: "c9", Turn: hooks.TurnBusy, Workspace: "/C:/w/other"})
	out, err := call(t, n, actionCursorReload, ``)
	if err != nil {
		t.Fatal(err)
	}
	if res := out.([]WindowResult); len(res) != 1 || !strings.Contains(res[0].Error, "hooks report") {
		t.Fatalf("reload mid-turn: %+v", res)
	}
	if ops := fb.opList(); len(ops) != 0 {
		t.Fatalf("ops %v", ops)
	}
}

// A probe's selector and fiber depth reach the bridge as given; malformed
// ones do not.
func TestWindowProbeArgs(t *testing.T) {
	n := startBridgeNode(t)
	fb, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{Workspace: "/C:/w/proj", WindowID: 1})
	if err != nil {
		t.Fatal(err)
	}
	fb.send(BridgeState{})
	waitFor(t, time.Second, func() bool { return n.br.Connected() })
	if _, err := call(t, n, actionCursorInspect, `{"selector":"div.x","fiber":2}`); err != nil {
		t.Fatal(err)
	}
	for _, args := range []string{`{"fiber":2}`, `{"selector":"div","fiber":61}`, `{"selector":"div","fiber":-1}`, `{"selector":"` + strings.Repeat("a", 301) + `"}`} {
		if _, err := call(t, n, actionCursorInspect, args); code(err) != protocol.CodeBadRequest {
			t.Fatalf("%s: %v, want bad_request", args, err)
		}
	}
	if ops := fb.opList(); len(ops) != 1 || ops[0] != `inspect {"fiber":2,"selector":"div.x"}` {
		t.Fatalf("ops %v", ops)
	}
}

// Devices can neither look into a window nor reload it; without a window
// there is nothing to do.
func TestWindowToolsAreLocalOnly(t *testing.T) {
	n := startBridgeNode(t)
	for _, a := range []string{actionCursorInspect, actionCursorReload} {
		if _, err := n.Do(context.Background(), Caller{Remote: true, Device: "dev_x"}, a, nil); code(err) != protocol.CodeUnauthorized {
			t.Fatalf("%s from a device: %v", a, err)
		}
		if _, err := call(t, n, a, `{}`); code(err) != protocol.CodeUnavailable {
			t.Fatalf("%s without a window: %v", a, err)
		}
	}
}
