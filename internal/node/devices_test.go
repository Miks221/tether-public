package node

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/protocol"
)

// localRPC calls an action through the loopback entry with the token, the
// way `tether devices` does.
func localRPC(t *testing.T, n *Node, action, args string) (json.RawMessage, *protocol.Error) {
	t.Helper()
	body := `{"action":"` + action + `","args":` + args + `}`
	req, err := http.NewRequest(http.MethodPost, "http://"+n.LocalAddr().String()+"/local/rpc", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+n.Token())
	hc := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: nil}}
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result"`
		Error  *protocol.Error `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("%s: HTTP %d: %v", action, resp.StatusCode, err)
	}
	if !out.OK && out.Error == nil {
		out.Error = &protocol.Error{Code: protocol.CodeInternal}
	}
	return out.Result, out.Error
}

func listDevices(t *testing.T, n *Node) []deviceInfo {
	t.Helper()
	raw, perr := localRPC(t, n, actionDevicesList, `{}`)
	if perr != nil {
		t.Fatalf("devices.list: %v", perr)
	}
	var list []deviceInfo
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatal(err)
	}
	return list
}

func TestDeviceActionsAreLocalOnly(t *testing.T) {
	n, _ := newTestNode(t)
	for _, a := range []string{actionDevicesList, actionDevicesRevoke} {
		if r, ok := n.routes[a]; !ok || !r.localOnly {
			t.Fatalf("%s must exist and stay local-only", a)
		}
		if capability.Known(capability.Action(a)) {
			t.Fatalf("%s must never be a grantable action", a)
		}
	}
}

// Spec: revocation — deleting the entry from devices.json by hand takes
// effect on the next request of an open connection and is never undone.
func TestHandDeletedDeviceIsRefusedOnItsOpenConnection(t *testing.T) {
	n, logs, srv := startRemote(t)
	id := pairDevice(t, n, srv)
	cl := dialRemote(t, srv)
	if res := cl.do(signed(n, id, "cursor.status", `{}`)); !res.OK {
		t.Fatalf("paired device: %+v", res)
	}
	if err := os.WriteFile(n.cfg.DevicesPath(), []byte("[]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	refused(t, cl.do(signed(n, id, "cursor.status", `{}`)))
	if !strings.Contains(logs.String(), `"reason":"unknown-device"`) {
		t.Fatalf("log: %s", logs.String())
	}
	// pairing another device afterwards does not write the deleted one back
	other := pairDevice(t, n, srv)
	raw, _ := os.ReadFile(n.cfg.DevicesPath())
	if strings.Contains(string(raw), id.ID()) || !strings.Contains(string(raw), other.ID()) {
		t.Fatalf("devices.json after pairing:\n%s", raw)
	}
	refused(t, cl.do(signed(n, id, "cursor.status", `{}`)))
	if fresh := dialRemote(t, srv); !fresh.do(signed(n, other, "cursor.status", `{}`)).OK {
		t.Fatal("the newly paired device must work")
	}
}

func TestRevokeThroughTheLocalEntry(t *testing.T) {
	n, _, srv := startRemote(t)
	id := pairDevice(t, n, srv)
	keep := pairDevice(t, n, srv)
	cl := dialRemote(t, srv)
	if res := cl.do(signed(n, id, "cursor.status", `{}`)); !res.OK {
		t.Fatalf("paired device: %+v", res)
	}
	list := listDevices(t, n)
	if len(list) != 2 || list[0].Name != "test phone" || list[0].PairedAt == 0 || !list[0].Inherit || len(list[0].Grants) != 0 {
		t.Fatalf("devices.list: %+v", list)
	}
	// a device cannot list or revoke, not even through a granted connection
	refused(t, cl.do(signed(n, id, actionDevicesList, `{}`)))
	refused(t, cl.do(signed(n, id, actionDevicesRevoke, `{"id":"`+keep.ID()+`"}`)))
	if _, err := n.Do(context.Background(), Caller{Remote: true, Device: id.ID()}, actionDevicesRevoke, json.RawMessage(`{"id":"`+keep.ID()+`"}`)); code(err) != protocol.CodeUnauthorized {
		t.Fatalf("remote caller reached devices.revoke: %v", err)
	}
	if len(listDevices(t, n)) != 2 {
		t.Fatal("a remote request changed the roster")
	}
	raw, perr := localRPC(t, n, actionDevicesRevoke, `{"id":"`+id.ID()+`"}`)
	if perr != nil || string(raw) != `{"account":false,"online":false,"others":0,"revoked":true}` {
		t.Fatalf("revoke: %s %v", raw, perr)
	}
	cl2 := dialRemote(t, srv)
	refused(t, cl2.do(signed(n, id, "cursor.status", `{}`)))
	if list := listDevices(t, n); len(list) != 1 || list[0].ID != keep.ID() {
		t.Fatalf("after revoke: %+v", list)
	}
	if _, perr := localRPC(t, n, actionDevicesRevoke, `{"id":"`+id.ID()+`"}`); perr == nil || perr.Code != protocol.CodeBadRequest {
		t.Fatalf("second revoke: %v", perr)
	}
	if _, perr := localRPC(t, n, actionDevicesRevoke, `{"id":"phone"}`); perr == nil || perr.Code != protocol.CodeBadRequest {
		t.Fatalf("malformed id: %v", perr)
	}
	if res := dialRemote(t, srv).do(signed(n, keep, "cursor.status", `{}`)); !res.OK {
		t.Fatalf("the other device must keep working: %+v", res)
	}
}

// A subscribed connection of a revoked device gets no further events.
func TestRevokedDeviceLosesItsEventStream(t *testing.T) {
	n, _, srv := startRemote(t)
	id := pairDevice(t, n, srv)
	cl := dialRemote(t, srv)
	if res := cl.do(signed(n, id, "conversation.subscribe", `{"id":"c1","on":true}`)); !res.OK {
		t.Fatalf("subscribe: %+v", res)
	}
	hook(t, n, "afterAgentThought", `{"conversation_id":"c1","text":"before revoke"}`)
	for {
		ev, ok := cl.event(time.Second)
		if !ok {
			t.Fatal("no event before the revoke")
		}
		if strings.Contains(string(ev.Data), "before revoke") {
			break
		}
	}
	if _, perr := localRPC(t, n, actionDevicesRevoke, `{"id":"`+id.ID()+`"}`); perr != nil {
		t.Fatal(perr)
	}
	canary := "EVENT-AFTER-REVOKE-7"
	hook(t, n, "afterAgentThought", `{"conversation_id":"c1","text":"`+canary+`"}`)
	frames, closed := drainUntilClosed(cl, 3*time.Second)
	if !closed {
		t.Fatal("the connection of a revoked device stays open")
	}
	for _, f := range frames {
		if raw, _ := json.Marshal(f); strings.Contains(string(raw), canary) {
			t.Fatal("an event reached the revoked device")
		}
	}
}

// Spec: a devices.json that cannot be parsed fails closed while the node
// keeps serving; once fixed, the devices work again without a restart.
func TestMalformedRosterRefusesEveryRequest(t *testing.T) {
	n, logs, srv := startRemote(t)
	id := pairDevice(t, n, srv)
	cl := dialRemote(t, srv)
	if res := cl.do(signed(n, id, "cursor.status", `{}`)); !res.OK {
		t.Fatalf("paired device: %+v", res)
	}
	good, err := os.ReadFile(n.cfg.DevicesPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(n.cfg.DevicesPath(), []byte(`[{"id":`), 0o600); err != nil {
		t.Fatal(err)
	}
	refused(t, cl.do(signed(n, id, "cursor.status", `{}`)))
	if !strings.Contains(logs.String(), `"reason":"roster-unreadable"`) {
		t.Fatalf("log: %s", logs.String())
	}
	// still serving: the local entry answers, devices.list names the problem,
	// and pairing does not write over the broken file
	if h := n.Health(); !h.OK {
		t.Fatal("node not healthy")
	}
	if _, perr := localRPC(t, n, actionDevicesList, `{}`); perr == nil || perr.Code != protocol.CodeUnavailable || !strings.Contains(perr.Message, "refused") {
		t.Fatalf("devices.list on a broken roster: %v", perr)
	}
	newcomer, _ := identity.Generate()
	if status, _ := postPair(t, srv.URL, issueCode(t, n), identity.EncodePublic(newcomer.Public())); status != http.StatusInternalServerError {
		t.Fatalf("pairing on a broken roster: %d", status)
	}
	if raw, _ := os.ReadFile(n.cfg.DevicesPath()); string(raw) != `[{"id":` {
		t.Fatalf("the broken file was rewritten: %s", raw)
	}
	if err := os.WriteFile(n.cfg.DevicesPath(), good, 0o600); err != nil {
		t.Fatal(err)
	}
	if res := cl.do(signed(n, id, "cursor.status", `{}`)); !res.OK {
		t.Fatalf("after the fix: %+v", res)
	}
}

// drainUntilClosed reads frames until the node closes the connection.
func drainUntilClosed(cl *client, limit time.Duration) ([]map[string]json.RawMessage, bool) {
	var frames []map[string]json.RawMessage
	deadline := time.After(limit)
	for {
		select {
		case f, ok := <-cl.in:
			if !ok {
				return frames, true
			}
			frames = append(frames, f)
		case <-deadline:
			return frames, false
		}
	}
}
