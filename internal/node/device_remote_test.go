package node

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/acctpool"
	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/protocol"
)

func TestDeviceUnpairSelf(t *testing.T) {
	n, _ := newTestNode(t)
	_, err := n.Do(context.Background(), Caller{}, "device.unpair", json.RawMessage(`{}`))
	var pe *protocol.Error
	if !errors.As(err, &pe) || pe.Code != protocol.CodeBadRequest {
		t.Fatalf("local unpair: %v", err)
	}
	n, _, srv := startRemote(t)
	defaultAccount(t, n)
	id := pairDevice(t, n, srv)
	cl := dialRemote(t, srv)
	res := cl.do(signed(n, id, "device.list", `{}`))
	if !res.OK || !json.Valid(res.Result) {
		t.Fatalf("list %+v", res)
	}
	var rows []remoteDevice
	if err := json.Unmarshal(res.Result, &rows); err != nil || len(rows) != 1 || !rows[0].Self || rows[0].ID != id.ID() || rows[0].Kind != "cli" {
		t.Fatalf("rows %+v %v", rows, err)
	}
	res = cl.do(signed(n, id, "device.unpair", `{}`))
	if !res.OK {
		t.Fatalf("unpair %+v", res)
	}
	if n.rem.roster.Get(id.ID()) != nil {
		t.Fatal("device still in the roster")
	}
}

func TestDevicePairKind(t *testing.T) {
	n, _, srv := startRemote(t)
	defaultAccount(t, n)
	phone, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	code := issueCode(t, n)
	if status, out := postPairKind(t, srv.URL, code, identity.EncodePublic(phone.Public()), "laptop"); status != http.StatusBadRequest {
		t.Fatalf("bad kind: %d %v", status, out)
	}
	status, out := postPairKind(t, srv.URL, code, identity.EncodePublic(phone.Public()), "browser")
	if status != http.StatusOK || out["device_id"] != phone.ID() {
		t.Fatalf("browser: %d %v", status, out)
	}
	if got := n.rem.roster.Get(phone.ID()); got == nil || got.Kind != capability.KindPhone {
		t.Fatalf("stored phone %+v", got)
	}
	cli, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	enrol(t, n, srv, cli)
	if got := n.rem.roster.Get(cli.ID()); got == nil || got.Kind != "" {
		t.Fatalf("stored cli %+v", got)
	}
	named, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	status, out = postPairKind(t, srv.URL, issueCode(t, n), identity.EncodePublic(named.Public()), "cli")
	if status != http.StatusOK {
		t.Fatalf("cli: %d %v", status, out)
	}
	cl := dialRemote(t, srv)
	res := cl.do(signed(n, phone, "device.list", `{}`))
	if !res.OK {
		t.Fatalf("list %+v", res)
	}
	var rows []remoteDevice
	if err := json.Unmarshal(res.Result, &rows); err != nil {
		t.Fatal(err)
	}
	kind := map[string]string{}
	for _, row := range rows {
		kind[row.ID] = row.Kind
	}
	if kind[phone.ID()] != "phone" || kind[cli.ID()] != "cli" || kind[named.ID()] != "cli" {
		t.Fatalf("kinds %+v", rows)
	}
}

func TestDeviceRevokeNotSelf(t *testing.T) {
	n, _, srv := startRemote(t)
	defaultAccount(t, n)
	id := pairDevice(t, n, srv)
	other, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.rem.roster.AddStored("other", other.Public(), capability.DefaultSet(), capability.KeyExportable, time.Now()); err != nil {
		t.Fatal(err)
	}
	cl := dialRemote(t, srv)
	refused(t, cl.do(signed(n, id, "device.revoke", `{"id":"`+other.ID()+`"}`)))
	if _, err := n.rem.roster.SetGrants(id.ID(), []capability.Action{capability.DeviceRevoke}, nil); err != nil {
		t.Fatal(err)
	}
	res := cl.do(signed(n, id, "device.revoke", `{"id":"`+id.ID()+`"}`))
	if res.OK || res.Error == nil || res.Error.Code != protocol.CodeBadRequest {
		t.Fatalf("self revoke %+v", res)
	}
	res = cl.do(signed(n, id, "device.revoke", `{"id":"`+other.ID()+`"}`))
	if !res.OK {
		t.Fatalf("revoke %+v", res)
	}
	if n.rem.roster.Get(other.ID()) != nil {
		t.Fatal("other device still in the roster")
	}
	if n.rem.roster.Get(id.ID()) == nil {
		t.Fatal("the caller was revoked with the other device")
	}
}

func TestDeviceListShort(t *testing.T) {
	n, _, srv := startRemote(t)
	id := pairDevice(t, n, srv)
	cl := dialRemote(t, srv)
	rows := deviceRows(t, cl.do(signed(n, id, "device.list", `{}`)))
	want := identity.ShortIDs([]string{id.ID()})
	if len(rows) != 1 || rows[0].Short != want[id.ID()] || len(rows[0].Short) != 4 {
		t.Fatalf("short %+v want %v", rows, want)
	}
	local, err := n.devicesList(context.Background(), Caller{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	listed, ok := local.([]deviceInfo)
	if !ok || len(listed) != 1 || listed[0].Short != rows[0].Short {
		t.Fatalf("devices.list %+v", local)
	}

	body := id.ID()[4:]
	alt := byte('A')
	if body[19] == 'A' {
		alt = 'B'
	}
	other := "dev_" + strings.Repeat("C", 19) + string(alt) + body[20:]
	n.acct.mu.Lock()
	n.acct.have = true
	n.acct.on = true
	n.acct.trusted = map[string]bool{"comp": true}
	n.acct.doc.Devices = []acctpool.Device{{ID: other, By: "comp"}}
	n.acct.mu.Unlock()
	rows = deviceRows(t, cl.do(signed(n, id, "device.list", `{}`)))
	want = identity.ShortIDs([]string{id.ID(), other})
	if rows[0].Short != want[id.ID()] || len(rows[0].Short) != 5 {
		t.Fatalf("account roster should lengthen the short: got %q want %q", rows[0].Short, want[id.ID()])
	}

	n.acct.mu.Lock()
	n.acct.doc.Devices[0].Revoked = true
	n.acct.mu.Unlock()
	rows = deviceRows(t, cl.do(signed(n, id, "device.list", `{}`)))
	if rows[0].Short != identity.ShortIDs([]string{id.ID()})[id.ID()] || len(rows[0].Short) != 4 {
		t.Fatalf("a revoked account device still lengthens the short: %q", rows[0].Short)
	}
}

func deviceRows(t *testing.T, res protocol.Response) []remoteDevice {
	t.Helper()
	if !res.OK {
		t.Fatalf("list %+v", res)
	}
	var rows []remoteDevice
	if err := json.Unmarshal(res.Result, &rows); err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestDeviceRenameSelf(t *testing.T) {
	n, logs, srv := startRemote(t)
	id := pairDevice(t, n, srv)
	other, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.rem.roster.AddStored("other", other.Public(), capability.DefaultSet(), capability.KeyExportable, time.Now()); err != nil {
		t.Fatal(err)
	}
	cl := dialRemote(t, srv)
	rename := func(name string) protocol.Response {
		t.Helper()
		raw, err := json.Marshal(map[string]string{"name": name, "id": other.ID()})
		if err != nil {
			t.Fatal(err)
		}
		return cl.do(signed(n, id, "device.rename", string(raw)))
	}
	if _, err := n.Do(context.Background(), Caller{}, "device.rename", json.RawMessage(`{"name":"local"}`)); err == nil {
		t.Fatal("the local socket renamed a device")
	}
	if _, err := n.Do(context.Background(), Caller{Share: "guest"}, "device.rename", json.RawMessage(`{"name":"guest"}`)); err == nil {
		t.Fatal("a guest renamed a device")
	}
	res := rename("ZebraNote9")
	if !res.OK {
		t.Fatalf("rename %+v", res)
	}
	var got struct {
		ID, Name, Short string
	}
	if err := json.Unmarshal(res.Result, &got); err != nil || got.ID != id.ID() || got.Name != "ZebraNote9" || got.Short == "" {
		t.Fatalf("reply %s %v", res.Result, err)
	}
	if n.rem.roster.Get(other.ID()).Name != "other" || n.rem.roster.Get(id.ID()).Name != "ZebraNote9" {
		t.Fatal("rename changed the wrong device")
	}
	if strings.Contains(logs.String(), "ZebraNote9") || strings.Count(logs.String(), `"msg":"device renamed"`) != 1 {
		t.Fatalf("log:\n%s", logs.String())
	}
	if res = rename("ZebraNote9"); !res.OK || strings.Count(logs.String(), `"msg":"device renamed"`) != 1 {
		t.Fatalf("unchanged name was written again: %+v\n%s", res, logs.String())
	}
	for _, name := range []string{"", "   ", "bad\u0001name", strings.Repeat("名", 65)} {
		raw, err := json.Marshal(map[string]string{"name": name})
		if err != nil {
			t.Fatal(err)
		}
		res = cl.do(signed(n, id, "device.rename", string(raw)))
		if res.OK || res.Error == nil || res.Error.Code != protocol.CodeBadRequest {
			t.Fatalf("name %q: %+v", name, res)
		}
	}
	if n.rem.roster.Get(id.ID()).Name != "ZebraNote9" {
		t.Fatal("a refused rename changed the name")
	}
	if _, err := n.rem.roster.SetGrants(id.ID(), nil, []capability.Action{capability.DeviceRename}); err != nil {
		t.Fatal(err)
	}
	refused(t, rename("ZebraNote2"))
	if n.rem.roster.Get(id.ID()).Name != "ZebraNote9" || strings.Contains(logs.String(), "ZebraNote2") {
		t.Fatal("a device without device.rename renamed itself")
	}
}
