package node

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/protocol"
)

func TestDevicesGrantIsLocalOnly(t *testing.T) {
	n, _ := newTestNode(t)
	if r, ok := n.routes[actionDevicesGrant]; !ok || !r.localOnly {
		t.Fatal("devices.grant must exist and stay local-only")
	}
	if capability.Known(capability.Action(actionDevicesGrant)) {
		t.Fatal("devices.grant must never be a grantable action")
	}
}

// cursor.patch is off for a device without it; only the node's own
// computer can grant it, and the next request of the device sees the grant.
func TestCursorPatchNeedsAGrantFromTheLocalEntry(t *testing.T) {
	n, logs, srv := startRemote(t, func(c *config.Node) { sampleInstall(t, c) })
	defaultAccount(t, n)
	id := pairDevice(t, n, srv)
	cl := dialRemote(t, srv)
	refused(t, cl.do(signed(n, id, "cursor.patch", `{"op":"verify"}`)))
	grant := `{"id":"` + id.ID() + `","add":["cursor.patch"]}`
	refused(t, cl.do(signed(n, id, actionDevicesGrant, grant)))
	if _, err := n.Do(context.Background(), Caller{Remote: true, Device: id.ID()}, actionDevicesGrant, json.RawMessage(grant)); code(err) != protocol.CodeUnauthorized {
		t.Fatalf("remote caller reached devices.grant: %v", err)
	}
	raw, perr := localRPC(t, n, actionDevicesGrant, grant)
	if perr != nil || !strings.Contains(string(raw), `"cursor.patch"`) {
		t.Fatalf("grant: %s %v", raw, perr)
	}
	res := cl.do(signed(n, id, "cursor.patch", `{"op":"verify"}`))
	if !res.OK {
		t.Fatalf("cursor.patch after the grant: %+v", res)
	}
	var pr PatchResult
	if err := json.Unmarshal(res.Result, &pr); err != nil || pr.Patched || pr.Verified || pr.NeedsReload || pr.Version != "3.23.12" {
		t.Fatalf("verify of an unpatched install: %s %v", res.Result, err)
	}
	if _, perr := localRPC(t, n, actionDevicesGrant, `{"id":"`+id.ID()+`","remove":["cursor.patch"]}`); perr != nil {
		t.Fatal(perr)
	}
	refused(t, cl.do(signed(n, id, "cursor.patch", `{"op":"verify"}`)))
	for _, bad := range []string{
		`{"id":"` + id.ID() + `","add":["shell.exec"]}`,
		`{"id":"` + id.ID() + `"}`,
		`{"id":"phone","add":["cursor.patch"]}`,
		`{"id":"dev_AAAAAAAAAAAAAAAAAAAAAAAA","add":["cursor.patch"]}`,
	} {
		if _, perr := localRPC(t, n, actionDevicesGrant, bad); perr == nil || perr.Code != protocol.CodeBadRequest {
			t.Fatalf("%s: %v", bad, perr)
		}
	}
	if !strings.Contains(logs.String(), `"msg":"device grants changed"`) {
		t.Fatal("a grant change is not logged")
	}
}

// Apply patches the managed install with a new bridge key every time, says
// Cursor must reload, and triggers an adapter check; no key reaches the log.
func TestCursorPatchApplyRotatesTheBridgeKey(t *testing.T) {
	n, logs, _ := startRemote(t, func(c *config.Node) { sampleInstall(t, c) })
	waitFor(t, 5*time.Second, func() bool { return adapterChecks(logs) >= 1 })
	var keys []string
	for i := 0; i < 2; i++ {
		out, err := call(t, n, "cursor.patch", `{"op":"apply"}`)
		if err != nil {
			t.Fatal(err)
		}
		pr := out.(PatchResult)
		if pr.Op != "apply" || !pr.Patched || !pr.Verified || !pr.NeedsReload || !pr.OK() {
			t.Fatalf("apply %d: %+v", i, pr)
		}
		key, err := os.ReadFile(n.cfg.BridgeKeyPath())
		if err != nil {
			t.Fatal(err)
		}
		k := strings.TrimSpace(string(key))
		if len(k) != 64 || k == bridgeKeyHex || (i > 0 && k == keys[0]) {
			t.Fatalf("apply %d did not write a new key", i)
		}
		keys = append(keys, k)
	}
	waitFor(t, 5*time.Second, func() bool { a := status(t, n).Adapter; return a.Patched && a.Verified })
	out, err := call(t, n, "cursor.patch", `{"op":"verify"}`)
	if err != nil {
		t.Fatal(err)
	}
	if pr := out.(PatchResult); !pr.Patched || !pr.Verified || pr.NeedsReload {
		t.Fatalf("verify after apply: %+v", pr)
	}
	if _, err := call(t, n, "cursor.patch", `{"op":"revert"}`); code(err) != protocol.CodeBadRequest {
		t.Fatalf("op revert: %v", err)
	}
	for _, k := range keys {
		if strings.Contains(logs.String(), k) {
			t.Fatal("a bridge key reached the log")
		}
	}
}

func TestCursorPatchWithoutAnInstall(t *testing.T) {
	n, _ := newTestNode(t)
	n.cfg.Cursor.Executable = t.TempDir() + "/nothing/Cursor"
	if _, err := call(t, n, "cursor.patch", `{"op":"verify"}`); code(err) != protocol.CodeUnavailable {
		t.Fatalf("no install: %v", err)
	}
}
