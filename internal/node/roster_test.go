package node

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/acctpool"
	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/webpush"
)

// memCloud is the mailbox's pool endpoint in memory, shared by the nodes
// of one test.
type memCloud struct {
	mu   sync.Mutex
	rev  int64
	data string
}

func (m *memCloud) Get(context.Context) (int64, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.rev, m.data, nil
}

func (m *memCloud) Put(_ context.Context, base int64, data string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if base != m.rev {
		return 0, acctpool.ErrConflict
	}
	m.rev++
	m.data = data
	return m.rev, nil
}

type testPool struct {
	cloud *memCloud
	key   acctpool.Key
}

// join starts a node holding the pool key, trusting nobody.
func (p *testPool) join(t *testing.T, mods ...func(*config.Node)) *Node {
	t.Helper()
	n, _ := startBridgeNodeLogs(t, mods...)
	dir := n.cfg.Paths.Config
	if err := acctpool.SaveKey(filepath.Join(dir, "account-pool.key"), p.key); err != nil {
		t.Fatal(err)
	}
	n.acct.store = func() *acctpool.Store {
		return &acctpool.Store{KeyPath: filepath.Join(dir, "account-pool.key"), LocalPath: filepath.Join(dir, "account-pool.json"), Cloud: p.cloud}
	}
	t.Cleanup(n.acct.bg.Wait)
	return n
}

// poolNodes starts count nodes in one pool with the roster on, each
// trusting the others directly.
func poolNodes(t *testing.T, count int, mods ...func(*config.Node)) ([]*Node, *testPool) {
	t.Helper()
	key, err := acctpool.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	p := &testPool{cloud: &memCloud{}, key: key}
	var nodes []*Node
	for i := 0; i < count; i++ {
		nodes = append(nodes, p.join(t, mods...))
	}
	rosterOn(t, nodes[0], true)
	for _, n := range nodes {
		for _, o := range nodes {
			if o != n {
				trustDirectly(t, n, o)
			}
		}
	}
	return nodes, p
}

func rosterOn(t *testing.T, n *Node, on bool) {
	t.Helper()
	if _, _, err := n.acct.store().Update(context.Background(), func(d *acctpool.Doc) (bool, error) {
		tr, _ := d.TrustedBy(n.rem.id.ID(), n.acct.loadTrust().IDs())
		return d.SetRoster(n.rem.id, tr, on, time.Now()), nil
	}); err != nil {
		t.Fatal(err)
	}
}

func trustDirectly(t *testing.T, n, o *Node) {
	t.Helper()
	tf := n.acct.loadTrust()
	tf.Add(o.rem.id.ID(), identity.EncodePublic(o.rem.id.Public()), "owner", time.Now())
	if err := acctpool.SaveTrust(n.acct.trustPath(), tf); err != nil {
		t.Fatal(err)
	}
}

func syncRoster(t *testing.T, n *Node) acctpool.Doc {
	t.Helper()
	d, _, err := n.acct.update(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func (p *testPool) doc(t *testing.T) acctpool.Doc {
	t.Helper()
	_, data, _ := p.cloud.Get(context.Background())
	if data == "" {
		return acctpool.Doc{}
	}
	d, err := acctpool.Open(p.key, data)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// state is what n, by its trust file, makes of device id in the cloud copy.
func (p *testPool) state(t *testing.T, n *Node, id string) (acctpool.Device, bool) {
	t.Helper()
	d := p.doc(t)
	tr, _ := d.TrustedBy(n.rem.id.ID(), n.acct.loadTrust().IDs())
	return d.DeviceState(id, tr)
}

func waitRoster(t *testing.T, what string, ok func() bool) {
	// polls up to 5 s
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func remoteServer(t *testing.T, n *Node) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(n.rem)
	t.Cleanup(srv.Close)
	return srv
}

// Spec account-roster: a device paired on one computer is accepted by the
// others under their account grants, marked as from the account.
func TestRosterDevicePairedOnOneComputerWorksOnTheOther(t *testing.T) {
	nodes, p := poolNodes(t, 2)
	a, b := nodes[0], nodes[1]
	srvA := remoteServer(t, a)
	srvB := remoteServer(t, b)
	phone := pairDevice(t, a, srvA)
	waitRoster(t, "the device in the pool", func() bool { _, ok := p.state(t, b, phone.ID()); return ok })
	if b.rem.roster.Get(phone.ID()) != nil {
		t.Fatal("b knew the device before syncing")
	}
	syncRoster(t, b)
	d := b.rem.roster.Get(phone.ID())
	if d == nil || d.Source != capability.SourceAccount || !d.Inherit || len(d.Grants) != 0 {
		t.Fatalf("b's entry: %+v", d)
	}
	cl := dialRemote(t, srvB)
	if res := cl.do(signed(b, phone, "cursor.status", `{}`)); !res.OK {
		t.Fatalf("roster device on b: %+v", res)
	}
	// b's account grants decide: narrowed, the device loses what they drop
	defaultAccount(t, b)
	if res := cl.do(signed(b, phone, string(capability.FSFind), `{}`)); res.OK || res.Error.Code != protocol.CodeUnauthorized {
		t.Fatalf("fs.find outside b's account grants: %+v", res)
	}
	// a device b holds already keeps its own grants
	own := pairDevice(t, b, srvB)
	if _, err := b.rem.roster.SetGrants(own.ID(), []capability.Action{capability.FSFind}, nil); err != nil {
		t.Fatal(err)
	}
	me := a.rem.id
	if _, _, err := a.acct.update(context.Background(), func(doc *acctpool.Doc, tr map[string]bool) bool {
		return doc.SayDevice(me, tr, acctpool.Device{ID: own.ID(), PublicKey: identity.EncodePublic(own.Public()), Name: "x"}, time.Now())
	}); err != nil {
		t.Fatal(err)
	}
	syncRoster(t, b)
	if d := b.rem.roster.Get(own.ID()); d.Source != "" || !d.Has(capability.FSFind) {
		t.Fatalf("own device changed: %+v", d)
	}
}

// Spec account-roster: the pool key alone adds nobody: a computer nobody
// trusts can neither add a device nor revoke one.
func TestRosterIgnoresUntrustedComputers(t *testing.T) {
	nodes, p := poolNodes(t, 2)
	a, b := nodes[0], nodes[1]
	x := p.join(t)
	// x follows no switch of the owner's computers: it signs its own
	rosterOn(t, x, true)
	syncRoster(t, x)
	intruder := pairDevice(t, x, remoteServer(t, x))
	waitRoster(t, "x's record", func() bool {
		d := p.doc(t)
		for _, v := range d.Devices {
			if v.ID == intruder.ID() {
				return true
			}
		}
		return false
	})
	syncRoster(t, a)
	if a.rem.roster.Get(intruder.ID()) != nil {
		t.Fatal("a took a device from a computer it does not trust")
	}
	phone := pairDevice(t, b, remoteServer(t, b))
	waitRoster(t, "b's device on a", func() bool { syncRoster(t, a); return a.rem.roster.Get(phone.ID()) != nil })
	// x revoking b's device changes nothing for a
	xs := x.rem.id
	if _, _, err := x.acct.update(context.Background(), func(d *acctpool.Doc, tr map[string]bool) bool {
		return d.SayRevoke(xs, tr, phone.ID(), time.Now())
	}); err != nil {
		t.Fatal(err)
	}
	syncRoster(t, a)
	if a.rem.roster.Get(phone.ID()) == nil {
		t.Fatal("an untrusted computer revoked a device on a")
	}
	// x is not listed to a phone
	res := dialRemote(t, remoteServer(t, a)).do(signed(a, phone, string(capability.AccountComputers), `{}`))
	if strings.Contains(string(res.Result), x.rem.id.ID()) {
		t.Fatalf("an untrusted computer is listed: %s", res.Result)
	}
	// nor does x saying off turn the roster off for a
	rosterOn(t, x, false)
	syncRoster(t, a)
	if !a.acct.view().on() {
		t.Fatal("an untrusted switch turned the roster off on a")
	}
}

// Two computers that trust nobody yet: one turns the roster on, each names
// the other in computers trust, and both then follow it.
func TestRosterComputersTrustFromScratch(t *testing.T) {
	key, err := acctpool.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	p := &testPool{cloud: &memCloud{}, key: key}
	a, b := p.join(t), p.join(t)
	rosterOn(t, a, true)
	syncRoster(t, a)
	syncRoster(t, b)
	if b.acct.view().on() {
		t.Fatal("b follows a switch of a computer it does not trust")
	}
	trust := func(n, o *Node) {
		t.Helper()
		args, _ := json.Marshal(map[string]string{"id": o.rem.id.ID()})
		if _, err := n.computersTrust(context.Background(), Caller{}, args); err != nil {
			t.Fatal(err)
		}
	}
	trust(b, a)
	if !b.acct.view().on() {
		t.Fatal("b does not follow a after trusting it")
	}
	trust(a, b)
	phone := pairDevice(t, b, remoteServer(t, b))
	waitRoster(t, "b's device on a", func() bool { syncRoster(t, a); return a.rem.roster.Get(phone.ID()) != nil })
}

// A device revoked here while its record was still on its way stays out of
// the roster.
func TestRosterRevokeCancelsAPendingPublish(t *testing.T) {
	nodes, p := poolNodes(t, 2)
	a := nodes[0]
	syncRoster(t, a)
	a.acct.sem <- struct{}{} // the pool is busy: the record waits
	phone := pairDevice(t, a, remoteServer(t, a))
	if _, perr := localRPC(t, a, actionDevicesRevoke, `{"id":"`+phone.ID()+`","here":true}`); perr != nil {
		<-a.acct.sem
		t.Fatal(perr)
	}
	<-a.acct.sem
	a.acct.bg.Wait()
	if v, ok := p.state(t, a, phone.ID()); ok {
		t.Fatalf("a publish queued before the revocation went out: %+v", v)
	}
}

// Spec account-roster: revoke is account-wide by default, follows Gen and
// not the clocks, and pairing again brings the device back.
func TestRosterRevokeEverywhere(t *testing.T) {
	nodes, _ := poolNodes(t, 2)
	a, b := nodes[0], nodes[1]
	phone := pairDevice(t, a, remoteServer(t, a))
	waitRoster(t, "publish", func() bool { syncRoster(t, b); return b.rem.roster.Get(phone.ID()) != nil })
	raw, perr := localRPC(t, b, actionDevicesRevoke, `{"id":"`+phone.ID()+`"}`)
	if perr != nil || !strings.Contains(string(raw), `"account":true`) || !strings.Contains(string(raw), `"others":1`) {
		t.Fatalf("revoke: %s %v", raw, perr)
	}
	if b.rem.roster.Get(phone.ID()) != nil {
		t.Fatal("b still holds it")
	}
	syncRoster(t, a)
	if a.rem.roster.Get(phone.ID()) != nil {
		t.Fatal("a still holds the revoked device")
	}
	syncRoster(t, b)
	if b.rem.roster.Get(phone.ID()) != nil {
		t.Fatal("came back")
	}
	// pairing it again on a brings it back everywhere
	enrol(t, a, remoteServer(t, a), phone)
	waitRoster(t, "re-pair", func() bool { syncRoster(t, b); return b.rem.roster.Get(phone.ID()) != nil })
	// a passkey pairing does not bring a revoked device back
	if _, perr := localRPC(t, b, actionDevicesRevoke, `{"id":"`+phone.ID()+`"}`); perr != nil {
		t.Fatal(perr)
	}
	syncRoster(t, a)
	if !a.acct.revokedInRoster(phone.ID()) {
		t.Fatal("not revoked in the roster")
	}
	// before the first sync it goes by the copy kept here, and when that
	// cannot be read it refuses
	a.acct.bg.Wait()
	a.acct.mu.Lock()
	a.acct.have = false
	a.acct.mu.Unlock()
	if !a.acct.revokedInRoster(phone.ID()) {
		t.Fatal("not revoked by the local copy before the first sync")
	}
	if a.acct.revokedInRoster("dev_NOTREVOKEDNOTREVOKEDNOTR") {
		t.Fatal("a device never revoked counted as revoked")
	}
	if err := os.WriteFile(a.acct.store().LocalPath, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !a.acct.revokedInRoster("dev_NOTREVOKEDNOTREVOKEDNOTR") {
		t.Fatal("an unreadable local copy did not refuse")
	}
}

// Spec account-roster: the receipt: each computer publishes the state it
// applied, so the owner sees which ones took a revocation in.
func TestRosterReceipt(t *testing.T) {
	nodes, _ := poolNodes(t, 2)
	a, b := nodes[0], nodes[1]
	phone := pairDevice(t, a, remoteServer(t, a))
	waitRoster(t, "publish", func() bool { syncRoster(t, b); return b.rem.roster.Get(phone.ID()) != nil })
	if _, perr := localRPC(t, a, actionDevicesRevoke, `{"id":"`+phone.ID()+`"}`); perr != nil {
		t.Fatal(perr)
	}
	current := func(of *Node) bool {
		raw, perr := localRPC(t, a, actionComputersList, `{}`)
		if perr != nil {
			t.Fatal(perr)
		}
		var out struct{ Computers []computerRow }
		_ = json.Unmarshal(raw, &out)
		for _, c := range out.Computers {
			if c.ID == of.rem.id.ID() {
				return c.Current
			}
		}
		return false
	}
	if current(b) {
		t.Fatal("b counted as current before it synced")
	}
	syncRoster(t, b)
	waitRoster(t, "b's receipt", func() bool { return current(b) })
}

// Spec account-roster: --here drops the device on this computer only, and
// the roster does not add it back here.
func TestRosterRevokeHere(t *testing.T) {
	nodes, _ := poolNodes(t, 2)
	a, b := nodes[0], nodes[1]
	phone := pairDevice(t, a, remoteServer(t, a))
	waitRoster(t, "publish", func() bool { syncRoster(t, b); return b.rem.roster.Get(phone.ID()) != nil })
	raw, perr := localRPC(t, b, actionDevicesRevoke, `{"id":"`+phone.ID()+`","here":true}`)
	if perr != nil || !strings.Contains(string(raw), `"account":false`) {
		t.Fatalf("revoke here: %s %v", raw, perr)
	}
	syncRoster(t, b)
	if b.rem.roster.Get(phone.ID()) != nil {
		t.Fatal("the roster added it back to b")
	}
	syncRoster(t, a)
	if a.rem.roster.Get(phone.ID()) == nil {
		t.Fatal("a lost it")
	}
	if mode := fileMode(t, filepath.Join(b.cfg.Paths.Config, rosterSkipFile)); mode != 0o600 {
		t.Fatalf("skip list mode %v", mode)
	}
	// a device this computer does not have is not left skipped
	const absent = "dev_ABSENTABSENTABSENTABSE"
	if _, perr := localRPC(t, b, actionDevicesRevoke, `{"id":"`+absent+`","here":true}`); perr == nil {
		t.Fatal("revoking a device not here succeeded")
	}
	if sk := b.acct.skipped(); sk[absent] || !sk[phone.ID()] {
		t.Fatalf("skip list %v", sk)
	}
}

// Spec account-roster: a passkey-paired device is not published; inherit
// publishes it; share takes only devices that inherit.
func TestRosterPublishOnInheritAndShare(t *testing.T) {
	nodes, p := poolNodes(t, 1)
	a := nodes[0]
	syncRoster(t, a)
	pub, _ := identity.Generate()
	d, err := a.rem.roster.AddStored("passkey phone", pub.Public(), capability.DefaultSet(), capability.KeyNonExportable, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	syncRoster(t, a)
	if _, ok := p.state(t, a, d.ID); ok {
		t.Fatal("published without inherit")
	}
	if _, perr := localRPC(t, a, actionDevicesShare, `{"ids":["`+d.ID+`"]}`); perr == nil || !strings.Contains(perr.Message, "inherit") {
		t.Fatalf("share of a device with its own grants: %v", perr)
	}
	if _, perr := localRPC(t, a, actionDevicesInherit, `{"id":"`+d.ID+`"}`); perr != nil {
		t.Fatal(perr)
	}
	waitRoster(t, "inherit publishes", func() bool { _, ok := p.state(t, a, d.ID); return ok })

	old := pairDeviceNoPublish(t, a)
	if _, perr := localRPC(t, a, actionDevicesShare, `{"ids":["`+old.ID()+`"]}`); perr != nil {
		t.Fatal(perr)
	}
	if v, ok := p.state(t, a, old.ID()); !ok || v.By != a.rem.id.ID() {
		t.Fatalf("share: %+v %v", v, ok)
	}
	if _, perr := localRPC(t, a, actionDevicesShare, `{"ids":["dev_AAAAAAAAAAAAAAAAAAAAAAAA"]}`); perr == nil || perr.Code != protocol.CodeBadRequest {
		t.Fatalf("share unknown: %v", perr)
	}
	for _, act := range []string{actionDevicesShare, actionComputersList, actionComputersTrust, actionComputersRemove} {
		if r, ok := a.routes[act]; !ok || !r.localOnly {
			t.Fatalf("%s must be local only", act)
		}
	}
}

// Spec account-roster: a computer that joins with a code trusts its issuer
// and is trusted back, and through the issuer the other computers.
func TestRosterJoinCodeBuildsTrust(t *testing.T) {
	nodes, p := poolNodes(t, 2)
	a, b := nodes[0], nodes[1]
	syncRoster(t, a)
	syncRoster(t, b)
	// a gives out a code; c joins with it
	tf := a.acct.loadTrust()
	nonce, err := tf.NewPending(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := acctpool.SaveTrust(a.acct.trustPath(), tf); err != nil {
		t.Fatal(err)
	}
	code := acctpool.JoinCode(p.key, a.rem.id.Public(), nonce)
	c := p.join(t)
	_, iss, err := acctpool.ParseJoinCode(code)
	if err != nil {
		t.Fatal(err)
	}
	ct := acctpool.TrustFile{Joined: &acctpool.Joined{Issuer: iss.ID, Nonce: b64std(iss.Nonce)}}
	ct.Add(iss.ID, identity.EncodePublic(iss.Key), "joined", time.Now())
	if err := acctpool.SaveTrust(c.acct.trustPath(), ct); err != nil {
		t.Fatal(err)
	}
	syncRoster(t, c) // c says it holds the code
	syncRoster(t, a) // a redeems it and vouches for c
	waitRoster(t, "a vouches for c", func() bool { return p.doc(t).Vouched(a.rem.id.ID(), c.rem.id.ID()) })
	if !a.acct.loadTrust().Has(c.rem.id.ID()) {
		t.Fatal("a does not trust c")
	}
	syncRoster(t, b)
	if !b.acct.view().trusted[c.rem.id.ID()] {
		t.Fatal("b does not trust c through a")
	}
	syncRoster(t, c)
	if !c.acct.view().trusted[b.rem.id.ID()] {
		t.Fatal("c does not trust b through a")
	}
	if c.acct.loadTrust().Joined != nil {
		t.Fatal("c still carries its join proof")
	}
	// a device paired on c works on b
	phone := pairDevice(t, c, remoteServer(t, c))
	waitRoster(t, "c's device on b", func() bool { syncRoster(t, b); return b.rem.roster.Get(phone.ID()) != nil })
	// a stranger copying c's proof gets nothing: the code is used up
	if len(a.acct.loadTrust().Pending) != 0 {
		t.Fatal("the code was not used up")
	}
}

// Spec account-roster: withdrawing a computer reaches every computer that
// trusts the one that withdrew it; the devices only it published go.
func TestRosterComputerWithdrawn(t *testing.T) {
	nodes, _ := poolNodes(t, 3, func(c *config.Node) {
		c.Relay = config.NodeRelay{URL: "wss://relay.example.com", Name: "desk"}
	})
	a, b, c := nodes[0], nodes[1], nodes[2]
	phone := pairDevice(t, c, remoteServer(t, c))
	waitRoster(t, "c's device on a and b", func() bool {
		syncRoster(t, a)
		syncRoster(t, b)
		return a.rem.roster.Get(phone.ID()) != nil && b.rem.roster.Get(phone.ID()) != nil
	})
	if _, perr := localRPC(t, a, actionComputersRemove, `{"id":"`+c.rem.id.ID()+`"}`); perr != nil {
		t.Fatal(perr)
	}
	if a.acct.loadTrust().Has(c.rem.id.ID()) {
		t.Fatal("a still trusts c directly")
	}
	syncRoster(t, b)
	if b.acct.view().trusted[c.rem.id.ID()] || b.acct.loadTrust().Has(c.rem.id.ID()) {
		t.Fatal("b still trusts c")
	}
	if b.rem.roster.Get(phone.ID()) != nil {
		t.Fatal("b kept a device only c published")
	}
	syncRoster(t, a)
	if a.rem.roster.Get(phone.ID()) != nil {
		t.Fatal("a kept a device only c published")
	}
	// c's own vouches do not bring it back
	syncRoster(t, c)
	syncRoster(t, b)
	if b.acct.view().trusted[c.rem.id.ID()] {
		t.Fatal("c came back on its own")
	}
	// the owner trusting it again on b does
	if _, perr := localRPC(t, b, actionComputersTrust, `{"id":"`+c.rem.id.ID()+`"}`); perr != nil {
		t.Fatal(perr)
	}
	syncRoster(t, a)
	if !a.acct.view().trusted[c.rem.id.ID()] {
		t.Fatal("a does not trust c again")
	}
	if _, perr := localRPC(t, a, actionComputersTrust, `{"id":"`+a.rem.id.ID()+`"}`); perr == nil {
		t.Fatal("trusted itself")
	}
}

// Spec account-roster: the page learns the computers only as a device of
// the roster.
func TestAccountComputers(t *testing.T) {
	nodes, _ := poolNodes(t, 2, func(c *config.Node) {
		c.Relay = config.NodeRelay{URL: "wss://relay.example.com", Name: "desk"}
	})
	a, b := nodes[0], nodes[1]
	syncRoster(t, a)
	syncRoster(t, b)
	srvA := remoteServer(t, a)
	phone := pairDevice(t, a, srvA)
	stranger := pairDeviceNoPublish(t, a)
	waitRoster(t, "publish", func() bool {
		syncRoster(t, a)
		return !a.acct.revokedInRoster(phone.ID()) && a.acct.view().doc.Devices != nil
	})
	res := dialRemote(t, srvA).do(signed(a, phone, string(capability.AccountComputers), `{}`))
	if !res.OK {
		t.Fatalf("account.computers: %+v", res)
	}
	var out struct {
		Pool, Shared bool
		Computers    []computerInfo
	}
	_ = json.Unmarshal(res.Result, &out)
	if !out.Pool || !out.Shared || len(out.Computers) != 2 {
		t.Fatalf("%+v", out)
	}
	for _, c := range out.Computers {
		if c.Relay != "relay.example.com" || c.Name != "desk" || (c.ID == a.rem.id.ID()) != c.Self {
			t.Fatalf("computer %+v", c)
		}
		if c.ID == b.rem.id.ID() && c.Key != identity.EncodePublic(b.rem.id.Public()) {
			t.Fatal("b's key")
		}
	}
	res = dialRemote(t, srvA).do(signed(a, stranger, string(capability.AccountComputers), `{}`))
	out = struct {
		Pool, Shared bool
		Computers    []computerInfo
	}{}
	_ = json.Unmarshal(res.Result, &out)
	if !res.OK || out.Shared || len(out.Computers) != 0 {
		t.Fatalf("a device outside the roster: %+v", out)
	}
	if !capability.DefaultSet()[capability.AccountComputers] {
		t.Fatal("account.computers must be in the default set")
	}
}

// pairDeviceNoPublish adds a device that inherits to n's roster without
// putting it in the account roster (as a pairing before the roster did).
func pairDeviceNoPublish(t *testing.T, n *Node) *identity.Identity {
	t.Helper()
	id, _ := identity.Generate()
	if _, err := n.rem.roster.AddInheriting("stranger", id.Public(), "", time.Now()); err != nil {
		t.Fatal(err)
	}
	return id
}

// Spec account-roster: a computer not in a pool answers an empty list.
func TestAccountComputersWithoutPool(t *testing.T) {
	n, _ := startBridgeNodeLogs(t)
	res, err := n.Do(context.Background(), Caller{Remote: true, Device: "dev_X"}, string(capability.AccountComputers), nil)
	if err != nil {
		t.Fatal(err)
	}
	m := res.(map[string]any)
	if m["pool"] != false || m["shared"] != false {
		t.Fatalf("%v", m)
	}
}

// Spec account-roster: with the roster off the pool stays format 1 and
// nothing is published or taken.
func TestRosterOffDoesNothing(t *testing.T) {
	key, _ := acctpool.NewKey()
	p := &testPool{cloud: &memCloud{}, key: key}
	a, b := p.join(t), p.join(t)
	trustDirectly(t, a, b)
	trustDirectly(t, b, a)
	phone := pairDevice(t, a, remoteServer(t, a))
	syncRoster(t, a)
	syncRoster(t, b)
	d := p.doc(t)
	if d.Format != 1 || len(d.Devices)+len(d.Computers)+len(d.Vouches) != 0 {
		t.Fatalf("roster off wrote: %+v", d)
	}
	if b.rem.roster.Get(phone.ID()) != nil {
		t.Fatal("b took a device with the roster off")
	}
	raw, perr := localRPC(t, a, actionComputersList, `{}`)
	if perr != nil || !strings.Contains(string(raw), `"roster":false`) {
		t.Fatalf("list: %s %v", raw, perr)
	}
	// turning it on, then off again, leaves adopted devices alone
	rosterOn(t, a, true)
	syncRoster(t, a)
	if _, perr := localRPC(t, a, actionDevicesShare, `{"ids":["`+phone.ID()+`"]}`); perr != nil {
		t.Fatal(perr)
	}
	syncRoster(t, b)
	if b.rem.roster.Get(phone.ID()) == nil {
		t.Fatal("not adopted with the roster on")
	}
	rosterOn(t, a, false)
	syncRoster(t, b)
	if b.rem.roster.Get(phone.ID()) == nil {
		t.Fatal("turning the roster off removed an adopted device")
	}
	if p.doc(t).Format != 1 {
		t.Fatal("format 2 after turning the roster off")
	}
}

// Spec account-roster: a handshake of an unknown device starts a sync and
// does not wait for it.
func TestRosterSyncForMiss(t *testing.T) {
	nodes, _ := poolNodes(t, 2)
	a, b := nodes[0], nodes[1]
	syncRoster(t, b)
	phone := pairDevice(t, a, remoteServer(t, a))
	waitRoster(t, "publish", func() bool { _, ok := a.acct.view().doc.DeviceState(phone.ID(), a.acct.view().trusted); return ok })
	start := time.Now()
	b.acct.syncForMiss(phone.ID())
	if time.Since(start) > 100*time.Millisecond {
		t.Fatal("syncForMiss waited")
	}
	waitRoster(t, "the device after a miss", func() bool { return b.rem.roster.Get(phone.ID()) != nil })
	// within the cool-down a second miss does not sync
	stranger, _ := identity.Generate()
	b.acct.mu.Lock()
	before := b.acct.missOf[stranger.ID()]
	b.acct.mu.Unlock()
	b.acct.syncForMiss(stranger.ID())
	b.acct.mu.Lock()
	after := b.acct.missOf[stranger.ID()]
	b.acct.mu.Unlock()
	if !before.Equal(after) {
		t.Fatal("cool-down")
	}
}

// Spec shared-push: computers adopt the first key pair a trusted computer
// offered and keep their own as a backup; subscriptions are shared, each
// only for devices the computer accepts.
func TestSharedPushKeys(t *testing.T) {
	nodes, p := poolNodes(t, 2, func(c *config.Node) {
		c.Push.Enabled = true
		if err := os.MkdirAll(c.Paths.Config, 0o700); err != nil {
			panic(err)
		}
		if _, _, err := webpush.Init(c.VAPIDPath()); err != nil {
			panic(err)
		}
	})
	a, b := nodes[0], nodes[1]
	ka, _ := webpush.LoadKeys(a.cfg.VAPIDPath())
	kb, _ := webpush.LoadKeys(b.cfg.VAPIDPath())
	if ka == kb {
		t.Fatal("same keys to begin with")
	}
	syncRoster(t, a)
	waitRoster(t, "a's keys offered", func() bool { return len(p.doc(t).Pushes) == 1 })
	syncRoster(t, b)
	if got, _ := webpush.LoadKeys(b.cfg.VAPIDPath()); got != ka {
		t.Fatal("b did not take the pool's keys")
	}
	baks, _ := filepath.Glob(b.cfg.VAPIDPath() + ".bak-*")
	if len(baks) != 1 {
		t.Fatalf("backups: %v", baks)
	}
	if bak, _ := webpush.LoadKeys(baks[0]); bak != kb {
		t.Fatal("backup is not b's old pair")
	}
	res, err := b.Do(context.Background(), Caller{Remote: true, Device: "dev_X"}, string(capability.PushConfig), nil)
	if err != nil || res.(map[string]any)["public_key"] != ka.Public || res.(map[string]any)["shared"] != true {
		t.Fatalf("push.config on b: %v %v", res, err)
	}
	// a subscription made on a reaches b, for a device b accepts
	phone := pairDevice(t, a, remoteServer(t, a))
	waitRoster(t, "phone on b", func() bool { syncRoster(t, b); return b.rem.roster.Get(phone.ID()) != nil })
	pk, au := testKeys(t)
	sub := webpush.Subscription{Device: phone.ID(), Endpoint: "https://web.push.apple.com/abc", P256dh: pk, Auth: au, Added: 1}
	a.acct.shareSub(sub)
	waitRoster(t, "shared subscription", func() bool {
		d := p.doc(t)
		tr, _ := d.TrustedBy(b.rem.id.ID(), b.acct.loadTrust().IDs())
		return len(d.LiveSubs(tr)) == 1
	})
	syncRoster(t, b)
	if targets := b.pushTargets(); len(targets) != 1 || targets[0].Endpoint != sub.Endpoint || len(targets[0].Mute) != 0 {
		t.Fatalf("b's targets: %+v", targets)
	}
	// the kinds the device turned off go along, signed in the record's ext,
	// and win over b's own older copy of the same subscription
	if err := b.cf.subs.Add(sub); err != nil {
		t.Fatal(err)
	}
	sub.Mute, sub.Added = []string{webpush.KindDone, webpush.KindAsk}, 5
	a.acct.shareSub(sub)
	waitRoster(t, "the mute shared", func() bool {
		syncRoster(t, b)
		got := b.pushTargets()
		return len(got) == 1 && strings.Join(got[0].Mute, ",") == "done,ask"
	})
	if mine := b.cf.subs.All(); len(mine) != 1 || len(mine[0].Mute) != 0 {
		t.Fatalf("b's own copy changed: %+v", mine)
	}
	if err := b.cf.subs.Remove(phone.ID(), sub.Endpoint); err != nil {
		t.Fatal(err)
	}
	// a foreign endpoint, or a device b does not accept, is never a target
	me := a.rem.id
	if _, _, err := a.acct.update(context.Background(), func(d *acctpool.Doc, tr map[string]bool) bool {
		x := d.SaySub(me, tr, acctpool.PushSub{Device: phone.ID(), Endpoint: "https://evil.example/x", P256dh: pk, Auth: au, Added: 2}, time.Now())
		y := d.SaySub(me, tr, acctpool.PushSub{Device: "dev_P", Endpoint: "https://web.push.apple.com/other", P256dh: pk, Auth: au, Added: 3}, time.Now())
		return x || y
	}); err != nil {
		t.Fatal(err)
	}
	syncRoster(t, b)
	if targets := b.pushTargets(); len(targets) != 1 {
		t.Fatalf("targets: %+v", targets)
	}
	// revoking the device here only stops b pushing to it
	if _, perr := localRPC(t, b, actionDevicesRevoke, `{"id":"`+phone.ID()+`","here":true}`); perr != nil {
		t.Fatal(perr)
	}
	if targets := b.pushTargets(); len(targets) != 0 {
		t.Fatalf("targets after revoke here: %+v", targets)
	}
	// revoking it everywhere drops its subscriptions from the pool
	if _, _, _, err := a.revokeEverywhere(context.Background(), phone.ID()); err != nil {
		t.Fatal(err)
	}
	d := p.doc(t)
	tr, _ := d.TrustedBy(a.rem.id.ID(), a.acct.loadTrust().IDs())
	for _, s := range d.LiveSubs(tr) {
		if s.Device == phone.ID() {
			t.Fatalf("subscription after revoke: %+v", s)
		}
	}
}

func b64std(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

func fileMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()
}
