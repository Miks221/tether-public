package acctpool

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/identity"
)

var r0 = time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

func newSigner(t *testing.T) *identity.Identity {
	t.Helper()
	id, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func pubOf(s Signer) string { return identity.EncodePublic(s.Public()) }

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

// switcher signs the switch of onDoc.
var switcher, _ = identity.Generate()

func onDoc() Doc {
	d := Doc{}
	d.SetRoster(switcher, nil, true, r0)
	return d
}

func set(ids ...string) map[string]bool {
	m := map[string]bool{}
	for _, id := range ids {
		m[id] = true
	}
	return m
}

func phone(t *testing.T) Device {
	p := newSigner(t)
	return Device{ID: p.ID(), PublicKey: pubOf(p), Name: "phone", KeyStorage: "non-exportable"}
}

// merge runs a doc through Merge, as every Update does.
func merge(d Doc) Doc { return Merge(d, Doc{}, r0) }

func TestRosterStatementsNeedTheirSignature(t *testing.T) {
	a := newSigner(t)
	d := onDoc()
	p := phone(t)
	d.SayDevice(a, set(a.ID()), p, r0)
	if got := merge(d); len(got.Devices) != 1 {
		t.Fatalf("a signed statement went: %+v", got.Devices)
	}
	forged := d
	forged.Devices = append([]Device{}, d.Devices...)
	forged.Devices[0].Name = "renamed"
	if got := merge(forged); len(got.Devices) != 0 {
		t.Fatal("a statement changed after signing was kept")
	}
	// a key that does not give the signer's id
	other := newSigner(t)
	forged.Devices = append([]Device{}, d.Devices...)
	forged.Devices[0].ByKey = pubOf(other)
	if got := merge(forged); len(got.Devices) != 0 {
		t.Fatal("a statement whose key does not give its signer was kept")
	}
}

func TestRosterOnlyTrustedSignersCount(t *testing.T) {
	a, b, x := newSigner(t), newSigner(t), newSigner(t)
	d := onDoc()
	p := phone(t)
	// x is a computer nobody trusts: someone with only the pool key
	d.SayDevice(x, set(x.ID()), p, r0)
	tA, _ := d.TrustedBy(a.ID(), []string{b.ID()})
	if _, ok := d.DeviceState(p.ID, tA); ok {
		t.Fatal("a device said by an untrusted computer counts")
	}
	d.SayDevice(b, set(b.ID()), p, r0)
	if v, ok := d.DeviceState(p.ID, tA); !ok || v.Revoked || v.By != b.ID() {
		t.Fatalf("state = %+v %v", v, ok)
	}
	// x revoking it changes nothing for a
	d.SayRevoke(x, set(x.ID()), p.ID, r0)
	if v, _ := d.DeviceState(p.ID, tA); v.Revoked {
		t.Fatal("an untrusted revocation counts")
	}
}

func TestRosterVouchesAreTransitiveAndWithdrawalsWin(t *testing.T) {
	a, b, c := newSigner(t), newSigner(t), newSigner(t)
	d := onDoc()
	// b trusts a and c directly; a trusts only b
	tB, _ := d.TrustedBy(b.ID(), []string{a.ID(), c.ID()})
	d.SayVouch(b, tB, a.ID(), pubOf(a), false, r0)
	d.SayVouch(b, tB, c.ID(), pubOf(c), false, r0)
	tA, _ := d.TrustedBy(a.ID(), []string{b.ID()})
	if !tA[c.ID()] {
		t.Fatal("a does not trust c, whom b (whom a trusts) vouched for")
	}
	// c's device now counts on a
	p := phone(t)
	d.SayDevice(c, set(c.ID()), p, r0)
	if _, ok := d.DeviceState(p.ID, tA); !ok {
		t.Fatal("c's device does not count on a")
	}
	// a withdraws c: b, which trusts a, drops c too, even from its own file
	d.SayWithdraw(a, tA, c.ID(), pubOf(c), r0)
	tB, removed := d.TrustedBy(b.ID(), []string{a.ID(), c.ID()})
	if tB[c.ID()] || !removed[c.ID()] {
		t.Fatalf("c still trusted by b after a withdrew it: %v %v", tB, removed)
	}
	if !tB[a.ID()] {
		t.Fatal("a went too")
	}
	// b vouching again without force does nothing
	if d.SayVouch(b, tB, c.ID(), pubOf(c), false, r0) {
		t.Fatal("a plain vouch undid a withdrawal")
	}
	// the owner trusting c again on b outranks it
	if !d.SayVouch(b, tB, c.ID(), pubOf(c), true, r0) {
		t.Fatal("a forced vouch was not written")
	}
	tA, _ = d.TrustedBy(a.ID(), []string{b.ID()})
	if !tA[c.ID()] {
		t.Fatal("c not trusted again")
	}
	// a computer never removes itself, and its own self-vouch is not a statement
	d.SayWithdraw(a, tA, b.ID(), pubOf(b), r0)
	tB, _ = d.TrustedBy(b.ID(), []string{a.ID()})
	if !tB[b.ID()] {
		t.Fatal("b removed itself")
	}
	if d.SayVouch(b, tB, b.ID(), pubOf(b), true, r0) {
		t.Fatal("a computer vouched for itself")
	}
}

func TestRosterRevocationOrderIgnoresClocks(t *testing.T) {
	a, b := newSigner(t), newSigner(t)
	tr := set(a.ID(), b.ID())
	d := onDoc()
	p := phone(t)
	// a publishes with a clock an hour fast, then b revokes
	d.SayDevice(a, tr, p, r0.Add(time.Hour))
	d.SayRevoke(b, tr, p.ID, r0)
	if v, _ := d.DeviceState(p.ID, tr); !v.Revoked {
		t.Fatal("a fast clock outranked a later revocation")
	}
	// a's old copy, written again by a computer offline, does not bring it back
	stale := onDoc()
	stale.SayDevice(a, tr, p, r0.Add(2*time.Hour))
	m := Merge(stale, d, r0)
	if v, _ := m.DeviceState(p.ID, tr); !v.Revoked {
		t.Fatal("an offline copy brought a revoked device back")
	}
	// the same Gen from two computers at once: the revocation wins
	x, y := onDoc(), onDoc()
	x.SayDevice(a, tr, p, r0)
	y.SayRevoke(b, tr, p.ID, r0)
	if v, _ := Merge(x, y, r0).DeviceState(p.ID, tr); !v.Revoked {
		t.Fatal("a tie went to the live statement")
	}
	// pairing it again on a computer brings it back
	d.SayDevice(a, tr, p, r0)
	if v, _ := d.DeviceState(p.ID, tr); v.Revoked {
		t.Fatal("pairing again did not bring it back")
	}
}

func TestRosterRevokeUnknownDeviceLeavesATombstone(t *testing.T) {
	a := newSigner(t)
	tr := set(a.ID())
	d := onDoc()
	if !d.SayRevoke(a, tr, "dev_UNKNOWNUNKNOWNUNKNOWN0", r0) || d.SayRevoke(a, tr, "dev_UNKNOWNUNKNOWNUNKNOWN0", r0) {
		t.Fatal("revoke of an unknown id")
	}
	if got := merge(d); len(got.Devices) != 1 || !got.Devices[0].Revoked {
		t.Fatalf("tombstone = %+v", got.Devices)
	}
}

func TestRosterSwitchKeepsFormatOne(t *testing.T) {
	k, _ := NewKey()
	d := Doc{Entries: []Entry{{ID: "e", UpdatedAt: r0}}}
	sealed, _ := Seal(k, d)
	got, err := Open(k, sealed)
	if err != nil || got.Format != 1 {
		t.Fatalf("roster off: format %d, %v", got.Format, err)
	}
	a := newSigner(t)
	d.SetRoster(a, set(a.ID()), true, r0)
	sealed, _ = Seal(k, d)
	if got, _ = Open(k, sealed); got.Format != 2 {
		t.Fatalf("roster on: format %d", got.Format)
	}
	// off keeps the records, and an older copy with it on does not win
	d.SayDevice(a, set(a.ID()), phone(t), r0)
	on := d
	on.Switches = append([]Switch{}, d.Switches...)
	d.SetRoster(a, set(a.ID()), false, r0.Add(time.Minute))
	m := Merge(on, d, r0)
	if m.RosterOn() || m.RosterOnFor(set(a.ID())) || len(m.Devices) != 1 || sealFormat(m) != 1 {
		t.Fatalf("off lost to an older on: %+v", m.Switches)
	}
}

func TestRosterSwitchOfUntrustedComputersIgnored(t *testing.T) {
	a, x := newSigner(t), newSigner(t)
	d := Doc{}
	// x holds only the pool key: it signs with a key of its own
	d.SetRoster(x, set(x.ID()), true, r0)
	if d.RosterOnFor(set(a.ID())) || !d.RosterOn() {
		t.Fatal("an untrusted switch turned the roster on for a")
	}
	// a says on and off; x pushing its own generation up does not turn it
	// on for a, nor make a's next say lose
	d.SetRoster(a, set(a.ID()), true, r0)
	d.SetRoster(a, set(a.ID()), false, r0)
	if d.RosterOnFor(set(a.ID())) {
		t.Fatal("a's off did not count for a")
	}
	for i := range d.Switches {
		if d.Switches[i].By == x.ID() {
			d.Switches[i].Gen = maxGen
			d.Switches[i].Sig = ""
			d.Switches[i].Sig = signWith(x, "switch", d.Switches[i])
		}
	}
	if d.RosterOnFor(set(a.ID())) {
		t.Fatal("x turned the roster on for a")
	}
	if !d.SetRoster(a, set(a.ID()), true, r0) || !d.RosterOnFor(set(a.ID())) {
		t.Fatal("an untrusted generation at the bound blocked a's switch")
	}
	d.SetRoster(a, set(a.ID()), false, r0)
	// a switch changed after signing goes
	forged := d
	forged.Switches = append([]Switch{}, d.Switches...)
	for i := range forged.Switches {
		if forged.Switches[i].By == a.ID() {
			forged.Switches[i].On = true
		}
	}
	if m := merge(forged); m.RosterOnFor(set(a.ID())) {
		t.Fatal("a forged switch counted")
	}
	// an unsigned one too
	forged.Switches = append(forged.Switches, Switch{On: true, Gen: 99, By: a.ID(), ByKey: pubOf(a)})
	if m := merge(forged); m.RosterOnFor(set(a.ID())) {
		t.Fatal("an unsigned switch counted")
	}
}

func TestRosterOffThenOnReplaysNothing(t *testing.T) {
	a := newSigner(t)
	tr := set(a.ID())
	d := Doc{}
	d.SetRoster(a, tr, true, r0)
	p := phone(t)
	d.SayDevice(a, tr, p, r0)
	old := d
	old.Devices = append([]Device{}, d.Devices...)
	d.SayRevoke(a, tr, p.ID, r0)
	d.SetRoster(a, tr, false, r0)
	d.SetRoster(a, tr, true, r0)
	// a copy from before the revocation, written back after off and on
	m := Merge(old, d, r0)
	if v, _ := m.DeviceState(p.ID, tr); !v.Revoked || !m.RosterOnFor(tr) {
		t.Fatalf("an old copy brought a revoked device back: %+v", v)
	}
}

func TestRosterRecordsStayWithTheSwitchesGone(t *testing.T) {
	a := newSigner(t)
	d := onDoc()
	d.SayDevice(a, set(a.ID()), phone(t), r0)
	d.Switches = nil
	if m := merge(d); len(m.Devices) != 1 {
		t.Fatal("records went with the switches")
	}
}

func TestTrustedByWithdrawalByAWithdrawnComputer(t *testing.T) {
	s, a, b, c := newSigner(t), newSigner(t), newSigner(t), newSigner(t)
	d := Doc{}
	tS, _ := d.TrustedBy(s.ID(), []string{a.ID(), b.ID()})
	d.SayVouch(b, tS, c.ID(), pubOf(c), false, r0)
	// a (going) withdraws c, and b (staying) withdraws a
	d.SayWithdraw(a, tS, c.ID(), pubOf(c), r0)
	tS, _ = d.TrustedBy(s.ID(), []string{a.ID(), b.ID()})
	d.SayWithdraw(b, set(s.ID(), a.ID(), b.ID()), a.ID(), pubOf(a), r0)
	tS, removed := d.TrustedBy(s.ID(), []string{a.ID(), b.ID()})
	if tS[a.ID()] || !removed[a.ID()] {
		t.Fatalf("a not removed: %v %v", tS, removed)
	}
	if removed[c.ID()] {
		t.Fatal("a withdrawal by a computer being withdrawn removed c")
	}
}

func TestTrustedByRingOfWithdrawals(t *testing.T) {
	s, a, b := newSigner(t), newSigner(t), newSigner(t)
	local := []string{a.ID(), b.ID()}
	d := Doc{}
	all := set(s.ID(), a.ID(), b.ID())
	d.SayWithdraw(a, all, b.ID(), pubOf(b), r0)
	d.SayWithdraw(b, all, a.ID(), pubOf(a), r0)
	tS, removed := d.TrustedBy(s.ID(), local)
	if tS[a.ID()] || tS[b.ID()] || len(removed) != 0 {
		t.Fatalf("ring: trusted %v removed %v (neither trusted, neither dropped)", tS, removed)
	}
	// the owner trusting a again settles it: a's withdrawal of b then counts
	d.SayVouch(s, tS, a.ID(), pubOf(a), true, r0)
	tS, removed = d.TrustedBy(s.ID(), local)
	if !tS[a.ID()] || tS[b.ID()] || !removed[b.ID()] || removed[a.ID()] {
		t.Fatalf("after vouch: trusted %v removed %v", tS, removed)
	}
}

func TestTrustedByWithdrawalByOneTrustedOnlyThroughACandidate(t *testing.T) {
	s, a, b, c, x, y := newSigner(t), newSigner(t), newSigner(t), newSigner(t), newSigner(t), newSigner(t)
	local := []string{a.ID(), b.ID(), c.ID(), x.ID()}
	all := set(s.ID(), a.ID(), b.ID(), c.ID(), x.ID(), y.ID())
	d := Doc{}
	// y is trusted only through b, whose vouch passes a's withdrawal
	d.SayWithdraw(a, all, y.ID(), pubOf(y), r0)
	d.SayVouch(b, all, y.ID(), pubOf(y), true, r0)
	d.SayWithdraw(y, all, x.ID(), pubOf(x), r0)
	d.SayWithdraw(c, all, b.ID(), pubOf(b), r0)
	tS, removed := d.TrustedBy(s.ID(), local)
	if !removed[b.ID()] || tS[b.ID()] {
		t.Fatalf("c's withdrawal of b did not settle: trusted %v removed %v", tS, removed)
	}
	if removed[x.ID()] || !tS[x.ID()] || tS[y.ID()] {
		t.Fatalf("y, trusted only through b, still withdrew x: trusted %v removed %v", tS, removed)
	}
}

func TestTrustedByWithdrawalByALocalComputerWithdrawnAgain(t *testing.T) {
	s, u, v, w, x := newSigner(t), newSigner(t), newSigner(t), newSigner(t), newSigner(t)
	local := []string{u.ID(), v.ID(), w.ID(), x.ID()}
	all := set(s.ID(), u.ID(), v.ID(), w.ID(), x.ID())
	d := Doc{}
	// w is in the trust file, withdrawn by u and vouched for again by v
	d.SayWithdraw(u, all, w.ID(), pubOf(w), r0)
	d.SayVouch(v, all, w.ID(), pubOf(w), true, r0)
	d.SayWithdraw(w, all, x.ID(), pubOf(x), r0)
	d.SayWithdraw(u, all, v.ID(), pubOf(v), r0)
	tS, removed := d.TrustedBy(s.ID(), local)
	if !removed[v.ID()] || !removed[w.ID()] || tS[v.ID()] || tS[w.ID()] {
		t.Fatalf("v and w should go: trusted %v removed %v", tS, removed)
	}
	if removed[x.ID()] || !tS[x.ID()] {
		t.Fatalf("w, withdrawn once v went, still withdrew x: trusted %v removed %v", tS, removed)
	}
}

func TestRosterCapPutsFutureStampsLast(t *testing.T) {
	a := newSigner(t)
	d := onDoc()
	d.SayRevoke(a, set(a.ID()), "dev_NOWNOWNOWNOWNOWNOWNOWNO", r0)
	for i := 0; i < maxDevices+8; i++ {
		x := newSigner(t)
		d.SayRevoke(x, set(x.ID()), "dev_NOWNOWNOWNOWNOWNOWNOWNO", r0.Add(time.Duration(i+1)*time.Hour))
	}
	// no view of its own: every signer counts the same, stamps decide
	m := MergeFor(d, Doc{}, r0, nil)
	if len(m.Devices) != maxDevices {
		t.Fatalf("kept %d", len(m.Devices))
	}
	if _, ok := m.DeviceState("dev_NOWNOWNOWNOWNOWNOWNOWNO", set(a.ID())); !ok {
		t.Fatal("records from the future pushed out the one of now")
	}
}

func TestRosterGenIsBounded(t *testing.T) {
	a := newSigner(t)
	tr := set(a.ID())
	d := onDoc()
	d.SayDevice(a, tr, phone(t), r0)
	v := d.Devices[0]
	v.Gen, v.Sig = maxGen+1, ""
	v.Sig = signWith(a, "device", v)
	d.Devices[0] = v
	if m := merge(d); len(m.Devices) != 0 {
		t.Fatal("a Gen past the bound was kept")
	}
	if nextGen(maxGen) != maxGen || nextGen(maxGen-1) != maxGen {
		t.Fatal("nextGen passes the bound")
	}
}

func TestRosterCapKeepsTrustedRecords(t *testing.T) {
	a, x := newSigner(t), newSigner(t)
	d := onDoc()
	d.SayRevoke(a, set(a.ID()), "dev_KEPTKEPTKEPTKEPTKEPTKEP", r0)
	for i := 0; i < maxDevices+8; i++ {
		d.SayRevoke(x, set(x.ID()), fmt.Sprintf("dev_%024d", i), r0.Add(time.Duration(i+1)*time.Second))
	}
	has := func(m Doc) bool {
		for _, v := range m.Devices {
			if v.By == a.ID() {
				return true
			}
		}
		return false
	}
	if m := MergeFor(d, Doc{}, r0, func(Doc) map[string]bool { return set(a.ID()) }); !has(m) || len(m.Devices) != maxDevices {
		t.Fatalf("a flood of newer records pushed out the trusted one (%d kept)", len(m.Devices))
	}
	if m := Merge(d, Doc{}, r0.Add(24*time.Hour)); has(m) {
		t.Fatal("without keep the oldest should go first")
	}
}

func TestRosterExtStaysSigned(t *testing.T) {
	a := newSigner(t)
	d := onDoc()
	d.SayDevice(a, set(a.ID()), phone(t), r0)
	v := d.Devices[0]
	v.Ext, v.Sig = Ext{"later": json.RawMessage(`{"b":2,"a":[1, 2]}`)}, ""
	v.Sig = signWith(a, "device", v)
	d.Devices[0] = v
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	var back Doc
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if m := merge(back); len(m.Devices) != 1 || string(m.Devices[0].Ext["later"]) == "" {
		t.Fatalf("a record with a field of a later tether did not verify: %+v", m.Devices)
	}
}

func TestUpdateTrustSerializes(t *testing.T) {
	path := filepath.Join(t.TempDir(), TrustFileName)
	var wg sync.WaitGroup
	ids := make([]*identity.Identity, 8)
	for i := range ids {
		ids[i] = newSigner(t)
	}
	for _, id := range ids {
		wg.Add(1)
		go func(id *identity.Identity) {
			defer wg.Done()
			if _, err := UpdateTrust(path, func(tf *TrustFile) (bool, error) {
				return tf.Add(id.ID(), pubOf(id), "owner", r0), nil
			}); err != nil {
				t.Error(err)
			}
		}(id)
	}
	wg.Wait()
	tf, err := LoadTrust(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if !tf.Has(id.ID()) {
			t.Fatalf("a concurrent update was lost: %d of %d", len(tf.Computers), len(ids))
		}
	}
}

func TestComputersSelfSignedAndPerSigner(t *testing.T) {
	a, x := newSigner(t), newSigner(t)
	d := onDoc()
	if !d.SayComputer(a, Computer{Name: "desktop-demo", Relay: "r.example"}, r0) || d.SayComputer(a, Computer{Name: "desktop-demo", Relay: "r.example"}, r0) {
		t.Fatal("computer put")
	}
	d.SayComputer(a, Computer{Name: "desktop-demo", Relay: "r.example", Applied: &Applied{Rev: 3, Digest: "d"}}, r0)
	if c, _ := d.ComputerByID(a.ID()); c.Gen != 2 || c.Applied == nil {
		t.Fatalf("computer = %+v", c)
	}
	// nil Applied keeps the old one
	if d.SayComputer(a, Computer{Name: "desktop-demo", Relay: "r.example"}, r0) {
		t.Fatal("nil Applied rewrote the entry")
	}
	// x cannot say anything of a
	forged := d
	forged.Computers = append([]Computer{}, d.Computers...)
	forged.Computers[0].Relay = "evil.example"
	forged.Computers[0].Gen = 99
	if m := Merge(forged, d, r0); m.Computers[0].Relay != "r.example" {
		t.Fatal("a forged computer entry won")
	}
	_ = x
}

func TestPushKeysOldestTrustedPair(t *testing.T) {
	a, b, x := newSigner(t), newSigner(t), newSigner(t)
	d := onDoc()
	d.SayPushKeys(b, "pubB", "privB", r0.Add(time.Minute))
	d.SayPushKeys(a, "pubA", "privA", r0.Add(2*time.Minute))
	d.SayPushKeys(x, "pubX", "privX", r0) // oldest, but nobody trusts x
	if d.SayPushKeys(a, "pubA2", "privA2", r0) {
		t.Fatal("a computer offered a second pair")
	}
	got := merge(d).PushKeyPairs(set(a.ID(), b.ID()))
	if len(got) != 2 || got[0].Public != "pubB" {
		t.Fatalf("pairs = %+v", got)
	}
}

func TestPushSubsLimitsAndOwnDevice(t *testing.T) {
	a := newSigner(t)
	tr := set(a.ID())
	d := onDoc()
	for i := 0; i < 6; i++ {
		d.SaySub(a, tr, PushSub{Device: "dev_A", Endpoint: "https://push.example/" + string(rune('a'+i)), Added: int64(i)}, r0)
	}
	d.SaySub(a, tr, PushSub{Device: "dev_B", Endpoint: "https://push.example/b1", Added: 1}, r0)
	live := d.LiveSubs(tr)
	per := map[string]int{}
	for _, s := range live {
		per[s.Device]++
	}
	if per["dev_A"] != maxSubsOfDevice || per["dev_B"] != 1 {
		t.Fatalf("per device = %v", per)
	}
	// removing for another device does nothing
	if n := d.SayUnsub(a, tr, "dev_B", "https://push.example/f", r0); n != 0 {
		t.Fatalf("removed %d of another device", n)
	}
	if n := d.SayUnsub(a, tr, "dev_A", "", r0); n != maxSubsOfDevice {
		t.Fatalf("removed %d", n)
	}
	// the two kept out by the cap show up once the others go
	if n := len(d.LiveSubs(tr)); n != 3 {
		t.Fatalf("live after removal = %d", n)
	}
	// tombstones stay, or an old copy would bring the subscription back
	m := Merge(d, Doc{}, r0.Add(365*24*time.Hour))
	gone := 0
	for _, s := range m.PushSubs {
		if s.Removed {
			gone++
		}
	}
	if gone != maxSubsOfDevice {
		t.Fatalf("tombstones kept = %d", gone)
	}
}

func TestDigestFollowsTheState(t *testing.T) {
	a := newSigner(t)
	tr := set(a.ID())
	d := onDoc()
	p := phone(t)
	d.SayDevice(a, tr, p, r0)
	before := d.Digest(tr)
	d.SayComputer(a, Computer{Name: "n"}, r0)
	if d.Digest(tr) != before {
		t.Fatal("a computer entry changed the digest")
	}
	d.SayRevoke(a, tr, p.ID, r0)
	if d.Digest(tr) == before {
		t.Fatal("a revocation left the digest")
	}
}

func TestJoinCodeAndProof(t *testing.T) {
	issuer, joiner := newSigner(t), newSigner(t)
	k, _ := NewKey()
	var tf TrustFile
	nonce, err := tf.NewPending(r0)
	if err != nil {
		t.Fatal(err)
	}
	code := JoinCode(k, issuer.Public(), nonce)
	if !strings.HasPrefix(code, "tpk2.") {
		t.Fatal(code)
	}
	k2, iss, err := ParseJoinCode("here: " + code + " ")
	if err != nil || k2 != k || iss == nil || iss.ID != issuer.ID() {
		t.Fatalf("parse: %v %+v", err, iss)
	}
	if k3, err := ParseKeyCode(code); err != nil || k3 != k {
		t.Fatal("ParseKeyCode does not read a tpk2 code")
	}
	if _, iss, err := ParseJoinCode(k.Code()); err != nil || iss != nil {
		t.Fatal("tpk1 code")
	}
	// the joiner proves the nonce; a stranger with the pool key cannot
	jt := TrustFile{Joined: &Joined{Issuer: iss.ID, Nonce: b64(iss.Nonce)}}
	c := Computer{ID: joiner.ID(), PublicKey: pubOf(joiner), Join: jt.Proof(joiner.ID(), pubOf(joiner))}
	stranger := newSigner(t)
	fake := Computer{ID: stranger.ID(), PublicKey: pubOf(stranger), Join: &JoinProof{Issuer: issuer.ID(), MAC: c.Join.MAC}}
	if tf.Redeem(issuer.ID(), fake, r0) {
		t.Fatal("a proof made for another computer redeemed the code")
	}
	if !tf.Redeem(issuer.ID(), c, r0) || tf.Redeem(issuer.ID(), c, r0) {
		t.Fatal("redeem once")
	}
	// codes expire
	var old TrustFile
	n2, _ := old.NewPending(r0)
	jt2 := TrustFile{Joined: &Joined{Issuer: issuer.ID(), Nonce: b64(n2)}}
	c2 := Computer{ID: joiner.ID(), PublicKey: pubOf(joiner), Join: jt2.Proof(joiner.ID(), pubOf(joiner))}
	if old.Redeem(issuer.ID(), c2, r0.Add(pendingTTL+time.Hour)) {
		t.Fatal("an expired code redeemed")
	}
}

func TestTrustFileRoundTrip(t *testing.T) {
	a := newSigner(t)
	path := filepath.Join(t.TempDir(), TrustFileName)
	tf, err := LoadTrust(path)
	if err != nil || len(tf.Computers) != 0 {
		t.Fatal(err)
	}
	if tf.Add(a.ID(), pubOf(newSigner(t)), "owner", r0) {
		t.Fatal("a key that does not give the id was added")
	}
	if !tf.Add(a.ID(), pubOf(a), "owner", r0) || tf.Add(a.ID(), pubOf(a), "owner", r0) {
		t.Fatal("add")
	}
	if err := SaveTrust(path, tf); err != nil {
		t.Fatal(err)
	}
	got, err := LoadTrust(path)
	if err != nil || !got.Has(a.ID()) {
		t.Fatalf("%v %+v", err, got)
	}
}

func TestStoreUpdatesOfflineKeepEachOther(t *testing.T) {
	dir := t.TempDir()
	mk := func() *Store {
		return &Store{KeyPath: filepath.Join(dir, "k"), LocalPath: filepath.Join(dir, "p.json"), Now: func() time.Time { return r0 }}
	}
	if _, err := mk().Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	const n = 16
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			// a store each, as the node and a CLI command are
			_, _, err := mk().Update(context.Background(), func(d *Doc) (bool, error) {
				d.Put(Entry{ID: fmt.Sprintf("c-%d", i), App: AppCursor}, r0)
				return true, nil
			})
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	d, st, err := mk().Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Entries) != n || !st.Dirty {
		t.Fatalf("%d of %d entries kept, dirty %v", len(d.Entries), n, st.Dirty)
	}
}

func TestRosterSurvivesStoreUpdate(t *testing.T) {
	a := newSigner(t)
	dir := t.TempDir()
	cloud := &fakeCloud{}
	s := &Store{KeyPath: filepath.Join(dir, "k"), LocalPath: filepath.Join(dir, "p.json"), Cloud: cloud, Now: func() time.Time { return r0 }}
	if _, err := s.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	p := phone(t)
	_, _, err := s.Update(context.Background(), func(d *Doc) (bool, error) {
		d.SetRoster(a, set(a.ID()), true, r0)
		return d.SayDevice(a, set(a.ID()), p, r0), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// an entry change elsewhere keeps the roster
	_, _, err = s.Update(context.Background(), func(d *Doc) (bool, error) {
		d.Put(Entry{ID: "c-1", App: AppCursor}, r0)
		return true, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	d, _, err := s.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := d.DeviceState(p.ID, set(a.ID())); !ok || v.Revoked || len(d.Entries) != 1 {
		t.Fatalf("after updates: %+v", d)
	}
}
