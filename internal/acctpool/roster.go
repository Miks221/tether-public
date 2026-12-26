package acctpool

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Miks221/tether-public/internal/identity"
)

// The account roster: the owner's devices every computer of the pool
// accepts, the computers themselves, and the Web Push key pair and
// subscriptions they share. It is off until the owner turns it on (Switch),
// so a pool stays readable by a tether that predates it.
//
// The pool key opens and rewrites the whole pool, so it cannot be what makes
// a device trusted. Every roster record is a statement signed by the node
// identity of the computer that made it (By, ByKey; the id is derived from
// the key, so a statement proves who made it on its own), and a computer
// takes only the statements of the computers it trusts (TrustedBy): itself,
// those in its trust file (trust.go), and those vouched for by one it
// trusts. Each signer has its own slot per subject, so nobody can overwrite
// another's statement; of the trusted statements about one subject the one
// with the highest Gen wins, a tombstone winning a tie. Gen is one more than
// the highest trusted Gen about that subject when the statement is made, so
// the order does not depend on any clock.

// Signer signs statements as one computer: its node identity.
type Signer interface {
	ID() string
	Public() ed25519.PublicKey
	Sign(msg []byte) []byte
}

// Switch is a computer's statement that the roster is on or off. A computer
// follows the winning switch among those of computers it trusts; the pool's
// format follows the winning one among all (RosterOn), so with the owner's
// computers saying off it is sealed as format 1 for a tether that predates
// the roster. Records stay in the pool either way: nothing a switch says
// removes them.
type Switch struct {
	On    bool      `json:"on"`
	Gen   uint64    `json:"gen"`
	By    string    `json:"by"`
	ByKey string    `json:"by_key"`
	At    time.Time `json:"at"`
	Ext   Ext       `json:"ext,omitempty"`
	Sig   string    `json:"sig"`
}

// Ext holds the fields a later tether adds to a record. Every record has
// it, inside what is signed, and keeps it as it came, so a record written
// by a newer tether still verifies here: new fields go in Ext, never next
// to it.
type Ext map[string]json.RawMessage

// sameExt: a and b hold the same keys with the same bytes (nil and empty
// alike).
func sameExt(a, b Ext) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		w, ok := b[k]
		if !ok || string(v) != string(w) {
			return false
		}
	}
	return true
}

// Device is a statement about one of the owner's devices: live (every
// computer that trusts the signer accepts the device under its own account
// grants) or revoked.
type Device struct {
	ID         string    `json:"id"`
	PublicKey  string    `json:"public_key,omitempty"` // base64 Ed25519, identity.EncodePublic
	Name       string    `json:"name,omitempty"`
	KeyStorage string    `json:"key_storage,omitempty"`
	Revoked    bool      `json:"revoked,omitempty"`
	Gen        uint64    `json:"gen"`
	By         string    `json:"by"`
	ByKey      string    `json:"by_key"`
	At         time.Time `json:"at"` // the signer's clock, for display only
	Ext        Ext       `json:"ext,omitempty"`
	Sig        string    `json:"sig"`
}

// Vouch is a statement by one computer that another is the owner's
// (Withdrawn: that it no longer is, which every computer trusting the
// signer follows).
type Vouch struct {
	By        string    `json:"by"`
	ByKey     string    `json:"by_key"`
	Of        string    `json:"of"`
	OfKey     string    `json:"of_key"`
	Withdrawn bool      `json:"withdrawn,omitempty"`
	Gen       uint64    `json:"gen"`
	At        time.Time `json:"at"`
	Ext       Ext       `json:"ext,omitempty"`
	Sig       string    `json:"sig"`
}

// Computer is what a computer says of itself, signed with its own key: how
// a phone reaches it, the roster state it last applied (the receipt for a
// revocation) and, right after it joined, its proof of the join code.
type Computer struct {
	ID        string     `json:"id"`
	PublicKey string     `json:"public_key"`
	Name      string     `json:"name,omitempty"`
	Relay     string     `json:"relay,omitempty"` // the relay host name; "" = tailnet only
	Applied   *Applied   `json:"applied,omitempty"`
	Join      *JoinProof `json:"join,omitempty"`
	Gen       uint64     `json:"gen"`
	At        time.Time  `json:"at"`
	Ext       Ext        `json:"ext,omitempty"`
	Sig       string     `json:"sig"`
}

// Applied is the roster state a computer last took in: the cloud revision
// and the Digest of what it trusted there.
type Applied struct {
	Rev    int64     `json:"rev"`
	Digest string    `json:"digest"`
	At     time.Time `json:"at"`
}

// JoinProof shows that a computer holds the join code Issuer gave out
// (JoinMAC), so Issuer starts trusting it.
type JoinProof struct {
	Issuer string `json:"issuer"`
	MAC    string `json:"mac"`
}

// PushKeys is a VAPID key pair a computer offers for all to share; the
// computers use the oldest a trusted computer offered.
type PushKeys struct {
	Public    string    `json:"public"`
	Private   string    `json:"private"`
	CreatedAt time.Time `json:"created_at"`
	By        string    `json:"by"`
	ByKey     string    `json:"by_key"`
	Ext       Ext       `json:"ext,omitempty"`
	Sig       string    `json:"sig"`
}

// PushSub is a statement about one push subscription of a device, by the
// computer that took it (or, removed, by the one that saw it go).
type PushSub struct {
	Device   string    `json:"device"`
	Endpoint string    `json:"endpoint"`
	P256dh   string    `json:"p256dh,omitempty"`
	Auth     string    `json:"auth,omitempty"`
	Added    int64     `json:"added,omitempty"` // unix ms
	Removed  bool      `json:"removed,omitempty"`
	Gen      uint64    `json:"gen"`
	By       string    `json:"by"`
	ByKey    string    `json:"by_key"`
	At       time.Time `json:"at"`
	Ext      Ext       `json:"ext,omitempty"`
	Sig      string    `json:"sig"`
}

// Limits on what one pool holds, so a damaged or hostile copy cannot grow
// without bound.
const (
	maxDevices      = 1024
	maxVouches      = 512
	maxComputers    = 64
	maxPushKeys     = 16
	maxPushSubs     = 1024
	maxLiveSubs     = 512
	maxSubsOfDevice = 4
	maxSwitches     = 64

	// maxGen bounds Gen, so one more than any accepted Gen never wraps.
	maxGen = 1 << 40
)

func nextGen(max uint64) uint64 {
	if max >= maxGen {
		return maxGen
	}
	return max + 1
}

// switchState is the winning switch among those signed by a computer in t
// (t nil: among all).
func (d Doc) switchState(t map[string]bool) (Switch, bool) {
	var best Switch
	found := false
	for _, s := range d.Switches {
		if t != nil && !t[s.By] {
			continue
		}
		if !found || beats(s.Gen, !s.On, s.Sig, best.Gen, !best.On, best.Sig) {
			best, found = s, true
		}
	}
	return best, found
}

// RosterOn reports whether the winning switch of the pool says on: what
// its format follows. A computer goes by RosterOnFor.
func (d Doc) RosterOn() bool {
	s, ok := d.switchState(nil)
	return ok && s.On
}

// RosterOnFor reports whether the winning switch among those of computers
// in t says on.
func (d Doc) RosterOnFor(t map[string]bool) bool {
	s, ok := d.switchState(t)
	return ok && s.On
}

// SetRoster says, as s, that the roster is on or off, past the switches of
// the computers in t (nil: all); false when that is what they say already.
// Untrusted switches do not raise its Gen, so one pushed to the bound
// cannot stop it from winning among the trusted.
func (d *Doc) SetRoster(s Signer, t map[string]bool, on bool, now time.Time) bool {
	if d.RosterOnFor(t) == on {
		return false
	}
	var max uint64
	for _, o := range d.Switches {
		if (t == nil || t[o.By]) && o.Gen > max {
			max = o.Gen
		}
	}
	v := Switch{On: on, Gen: nextGen(max), By: s.ID(), ByKey: identity.EncodePublic(s.Public()), At: stamp(now)}
	v.Sig = signWith(s, "switch", v)
	for i, o := range d.Switches {
		if o.By == v.By {
			d.Switches[i] = v
			return true
		}
	}
	d.Switches = append(d.Switches, v)
	return true
}

// Signing. A statement is signed over a fixed prefix and its JSON without
// the signature; the id it is signed by is derived from the key beside it.

func signedBytes(kind string, unsigned any) []byte {
	b, _ := json.Marshal(unsigned)
	return append([]byte("tether-roster-"+kind+"-v1\n"), b...)
}

func signWith(s Signer, kind string, unsigned any) string {
	return base64.StdEncoding.EncodeToString(s.Sign(signedBytes(kind, unsigned)))
}

// keyOf is the key behind id: b64 decodes to a key that is not weak and
// from which id is derived.
func keyOf(id, b64 string) (ed25519.PublicKey, bool) {
	pub, err := identity.DecodePublic(b64)
	if err != nil || identity.WeakKey(pub) || identity.DeviceID(pub) != id {
		return nil, false
	}
	return pub, true
}

func verifiedBy(kind, by, byKey, sig string, unsigned any) bool {
	pub, ok := keyOf(by, byKey)
	if !ok {
		return false
	}
	s, err := base64.StdEncoding.DecodeString(sig)
	return err == nil && identity.Verify(pub, signedBytes(kind, unsigned), s)
}

func (s Switch) valid() bool {
	if s.Gen > maxGen {
		return false
	}
	u := s
	u.Sig = ""
	return verifiedBy("switch", s.By, s.ByKey, s.Sig, u)
}

func (v Device) valid() bool {
	if v.ID == "" || v.Gen > maxGen || (!v.Revoked && !keyMatches(v.ID, v.PublicKey)) {
		return false
	}
	u := v
	u.Sig = ""
	return verifiedBy("device", v.By, v.ByKey, v.Sig, u)
}

func keyMatches(id, b64 string) bool {
	_, ok := keyOf(id, b64)
	return ok
}

func (v Vouch) valid() bool {
	if v.Of == "" || v.Of == v.By || v.Gen > maxGen || !keyMatches(v.Of, v.OfKey) {
		return false
	}
	u := v
	u.Sig = ""
	return verifiedBy("vouch", v.By, v.ByKey, v.Sig, u)
}

func (c Computer) valid() bool {
	if c.Gen > maxGen {
		return false
	}
	u := c
	u.Sig = ""
	return verifiedBy("computer", c.ID, c.PublicKey, c.Sig, u)
}

func (k PushKeys) valid() bool {
	if k.Public == "" || k.Private == "" {
		return false
	}
	u := k
	u.Sig = ""
	return verifiedBy("push-keys", k.By, k.ByKey, k.Sig, u)
}

func (s PushSub) valid() bool {
	if s.Device == "" || s.Endpoint == "" || s.Gen > maxGen {
		return false
	}
	u := s
	u.Sig = ""
	return verifiedBy("push-sub", s.By, s.ByKey, s.Sig, u)
}

func stamp(now time.Time) time.Time { return now.UTC().Truncate(time.Millisecond) }

// beats orders two statements about one subject: the higher Gen, then the
// tombstone, then the larger signature (any fixed order will do).
func beats(gen uint64, tomb bool, sig string, ogen uint64, otomb bool, osig string) bool {
	if gen != ogen {
		return gen > ogen
	}
	if tomb != otomb {
		return tomb
	}
	return sig > osig
}

// Trust.

// TrustedBy returns the computers self trusts in d: itself, those of local
// (its trust file), and those vouched for by a computer it trusts; less
// those whose latest statement from a trusted computer is a withdrawal.
// self is never withdrawn. A round settles only the withdrawals whose maker
// stays trusted with all of the round's candidates left out, and trust is
// worked out again without the withdrawn (their own statements stop
// counting) before the next. removed are the settled ones, which the caller may drop from its
// trust file; computers caught in a ring of withdrawals (each withdrawn by
// another being withdrawn) are left out of trusted but not removed, until
// the owner vouches for one of them again.
func (d Doc) TrustedBy(self string, local []string) (trusted, removed map[string]bool) {
	removed = map[string]bool{}
	out := map[string]bool{}
	for {
		t := d.closure(self, local, out)
		by := map[string]string{}
		for id := range t {
			if id == self {
				continue
			}
			if best, ok := d.latestVouch(id, t); ok && best.Withdrawn {
				by[id] = best.By
			}
		}
		if len(by) == 0 {
			return t, removed
		}
		// a withdrawal settles when its maker stays trusted with every
		// candidate left out: not withdrawn itself, nor trusted only
		// through one that is
		without := map[string]bool{}
		for id := range out {
			without[id] = true
		}
		for id := range by {
			without[id] = true
		}
		stays := d.closure(self, local, without)
		settled := false
		for id, w := range by {
			// a computer in the trust file is in every closure: it must
			// also not be withdrawn there itself
			if w == self || stays[w] && !d.withdrawnIn(w, stays) {
				out[id], removed[id], settled = true, true, true
			}
		}
		if !settled {
			for id := range by {
				out[id] = true
			}
		}
	}
}

// closure is self, local and those vouched for by them, transitively,
// leaving out the computers in out.
func (d Doc) closure(self string, local []string, out map[string]bool) map[string]bool {
	t := map[string]bool{self: true}
	for _, id := range local {
		if !out[id] {
			t[id] = true
		}
	}
	for grew := true; grew; {
		grew = false
		for _, v := range d.Vouches {
			if t[v.Of] || out[v.Of] || !t[v.By] {
				continue
			}
			if best, ok := d.latestVouch(v.Of, t); ok && !best.Withdrawn {
				t[v.Of], grew = true, true
			}
		}
	}
	return t
}

// latestVouch is the winning statement about of among those signed by a
// computer in t.
func (d Doc) latestVouch(of string, t map[string]bool) (Vouch, bool) {
	var best Vouch
	found := false
	for _, v := range d.Vouches {
		if v.Of != of || !t[v.By] {
			continue
		}
		if !found || beats(v.Gen, v.Withdrawn, v.Sig, best.Gen, best.Withdrawn, best.Sig) {
			best, found = v, true
		}
	}
	return best, found
}

func (d Doc) withdrawnIn(of string, t map[string]bool) bool {
	best, ok := d.latestVouch(of, t)
	return ok && best.Withdrawn
}

func (d Doc) nextVouchGen(of string, t map[string]bool) uint64 {
	var max uint64
	for _, v := range d.Vouches {
		if v.Of == of && (t == nil || t[v.By]) && v.Gen > max {
			max = v.Gen
		}
	}
	return nextGen(max)
}

// Vouched reports whether s has a live vouch for of in its own slot.
func (d Doc) Vouched(by, of string) bool {
	for _, v := range d.Vouches {
		if v.By == by && v.Of == of {
			return !v.Withdrawn
		}
	}
	return false
}

// SayVouch vouches for of as s. Unless force, nothing is written when s
// already vouches for it and the latest trusted statement about it is not a
// withdrawal (force is the owner trusting it again, which outranks one).
func (d *Doc) SayVouch(s Signer, t map[string]bool, of, ofKey string, force bool, now time.Time) bool {
	if of == s.ID() {
		return false
	}
	if best, ok := d.latestVouch(of, t); ok {
		if !force && best.Withdrawn {
			return false
		}
		if !best.Withdrawn && d.Vouched(s.ID(), of) {
			return false
		}
	}
	gen := d.nextVouchGen(of, t)
	if force {
		// past every statement about of, also those of computers caught in
		// a ring of withdrawals, which t leaves out
		gen = d.nextVouchGen(of, nil)
	}
	d.putVouch(s, Vouch{Of: of, OfKey: ofKey}, gen, now)
	return true
}

// SayWithdraw withdraws of as s: every computer trusting s stops trusting
// of, until a computer it trusts vouches for of again.
func (d *Doc) SayWithdraw(s Signer, t map[string]bool, of, ofKey string, now time.Time) bool {
	if of == s.ID() {
		return false
	}
	if best, ok := d.latestVouch(of, t); ok && best.Withdrawn {
		return false
	}
	d.putVouch(s, Vouch{Of: of, OfKey: ofKey, Withdrawn: true}, d.nextVouchGen(of, t), now)
	return true
}

func (d *Doc) putVouch(s Signer, v Vouch, gen uint64, now time.Time) {
	v.By, v.ByKey, v.Gen, v.At, v.Sig = s.ID(), identity.EncodePublic(s.Public()), gen, stamp(now), ""
	v.Sig = signWith(s, "vouch", v)
	for i, old := range d.Vouches {
		if old.By == v.By && old.Of == v.Of {
			d.Vouches[i] = v
			return
		}
	}
	d.Vouches = append(d.Vouches, v)
}

// Computers.

// ComputerByID returns what id says of itself.
func (d Doc) ComputerByID(id string) (Computer, bool) {
	for _, c := range d.Computers {
		if c.ID == id {
			return c, true
		}
	}
	return Computer{}, false
}

// SayComputer writes what s says of itself: c's Name, Relay, Applied and
// Join (nil Applied keeps the one written before); false when that is what
// it says already.
func (d *Doc) SayComputer(s Signer, c Computer, now time.Time) bool {
	c.ID, c.PublicKey = s.ID(), identity.EncodePublic(s.Public())
	old, had := d.ComputerByID(c.ID)
	if had {
		if c.Applied == nil {
			c.Applied = old.Applied
		}
		if old.PublicKey == c.PublicKey && old.Name == c.Name && old.Relay == c.Relay &&
			sameApplied(old.Applied, c.Applied) && sameJoin(old.Join, c.Join) {
			return false
		}
		c.Gen = nextGen(old.Gen)
	} else {
		c.Gen = 1
	}
	c.At, c.Sig = stamp(now), ""
	c.Sig = signWith(s, "computer", c)
	for i, o := range d.Computers {
		if o.ID == c.ID {
			d.Computers[i] = c
			return true
		}
	}
	d.Computers = append(d.Computers, c)
	return true
}

func sameApplied(a, b *Applied) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Rev == b.Rev && a.Digest == b.Digest
}

func sameJoin(a, b *JoinProof) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// Devices.

// DeviceState is the winning statement about id among those signed by a
// computer in t.
func (d Doc) DeviceState(id string, t map[string]bool) (Device, bool) {
	var best Device
	found := false
	for _, v := range d.Devices {
		if v.ID != id || !t[v.By] {
			continue
		}
		if !found || beats(v.Gen, v.Revoked, v.Sig, best.Gen, best.Revoked, best.Sig) {
			best, found = v, true
		}
	}
	return best, found
}

// DeviceStates is DeviceState for every device a computer in t spoke of.
func (d Doc) DeviceStates(t map[string]bool) map[string]Device {
	out := map[string]Device{}
	for _, v := range d.Devices {
		if !t[v.By] {
			continue
		}
		if best, ok := out[v.ID]; ok && !beats(v.Gen, v.Revoked, v.Sig, best.Gen, best.Revoked, best.Sig) {
			continue
		}
		out[v.ID] = v
	}
	return out
}

func (d Doc) nextDeviceGen(id string, t map[string]bool) uint64 {
	var max uint64
	for _, v := range d.Devices {
		if v.ID == id && t[v.By] && v.Gen > max {
			max = v.Gen
		}
	}
	return nextGen(max)
}

// SayDevice says, as s, that v is the owner's device (bringing a revoked
// one back); false when the state t sees is that already.
func (d *Doc) SayDevice(s Signer, t map[string]bool, v Device, now time.Time) bool {
	if cur, ok := d.DeviceState(v.ID, t); ok && !cur.Revoked && cur.PublicKey == v.PublicKey && cur.Name == v.Name && cur.KeyStorage == v.KeyStorage {
		return false
	}
	v.Revoked = false
	d.putDevice(s, v, d.nextDeviceGen(v.ID, t), now)
	return true
}

// SayRevoke revokes id as s, even one no trusted computer spoke of (so a
// copy that holds it cannot bring it back); false when it is revoked
// already.
func (d *Doc) SayRevoke(s Signer, t map[string]bool, id string, now time.Time) bool {
	cur, ok := d.DeviceState(id, t)
	if ok && cur.Revoked {
		return false
	}
	v := Device{ID: id, Revoked: true}
	if ok {
		v.PublicKey = cur.PublicKey
	}
	d.putDevice(s, v, d.nextDeviceGen(id, t), now)
	return true
}

func (d *Doc) putDevice(s Signer, v Device, gen uint64, now time.Time) {
	v.Gen, v.By, v.ByKey, v.At, v.Sig = gen, s.ID(), identity.EncodePublic(s.Public()), stamp(now), ""
	v.Sig = signWith(s, "device", v)
	for i, old := range d.Devices {
		if old.ID == v.ID && old.By == v.By {
			d.Devices[i] = v
			return
		}
	}
	d.Devices = append(d.Devices, v)
}

// Push.

// PushKeyPairs are the key pairs computers in t offered, oldest first; the
// caller takes the first that is a valid pair.
func (d Doc) PushKeyPairs(t map[string]bool) []PushKeys {
	var out []PushKeys
	for _, k := range d.Pushes {
		if t[k.By] {
			out = append(out, k)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].Public < out[j].Public
	})
	return out
}

// SayPushKeys offers a key pair as s; false when s offered one already.
func (d *Doc) SayPushKeys(s Signer, public, private string, now time.Time) bool {
	for _, k := range d.Pushes {
		if k.By == s.ID() {
			return false
		}
	}
	k := PushKeys{Public: public, Private: private, CreatedAt: stamp(now), By: s.ID(), ByKey: identity.EncodePublic(s.Public())}
	k.Sig = signWith(s, "push-keys", k)
	d.Pushes = append(d.Pushes, k)
	return true
}

// subState is the winning statement about endpoint among those signed by a
// computer in t.
func (d Doc) subState(endpoint string, t map[string]bool) (PushSub, bool) {
	var best PushSub
	found := false
	for _, s := range d.PushSubs {
		if s.Endpoint != endpoint || !t[s.By] {
			continue
		}
		if !found || beats(s.Gen, s.Removed, s.Sig, best.Gen, best.Removed, best.Sig) {
			best, found = s, true
		}
	}
	return best, found
}

func (d Doc) nextSubGen(endpoint string, t map[string]bool) uint64 {
	var max uint64
	for _, s := range d.PushSubs {
		if s.Endpoint == endpoint && t[s.By] && s.Gen > max {
			max = s.Gen
		}
	}
	return nextGen(max)
}

// LiveSubs are the live subscriptions computers in t spoke of: at most
// maxSubsOfDevice per device (the newest) and maxLiveSubs in all.
func (d Doc) LiveSubs(t map[string]bool) []PushSub {
	seen := map[string]bool{}
	var live []PushSub
	for _, s := range d.PushSubs {
		if seen[s.Endpoint] {
			continue
		}
		seen[s.Endpoint] = true
		if best, ok := d.subState(s.Endpoint, t); ok && !best.Removed {
			live = append(live, best)
		}
	}
	sort.SliceStable(live, func(i, j int) bool { return live[i].Added > live[j].Added })
	per := map[string]int{}
	var out []PushSub
	for _, s := range live {
		if per[s.Device] >= maxSubsOfDevice || len(out) >= maxLiveSubs {
			continue
		}
		per[s.Device]++
		out = append(out, s)
	}
	return out
}

// SaySub adds a subscription as s; false when the state t sees is that
// already.
func (d *Doc) SaySub(s Signer, t map[string]bool, sub PushSub, now time.Time) bool {
	if cur, ok := d.subState(sub.Endpoint, t); ok && !cur.Removed && cur.Device == sub.Device && cur.P256dh == sub.P256dh && cur.Auth == sub.Auth && sameExt(cur.Ext, sub.Ext) {
		return false
	}
	sub.Removed = false
	d.putSub(s, sub, d.nextSubGen(sub.Endpoint, t), now)
	return true
}

// SayUnsub removes, as s, the live subscriptions t sees of device ("" =
// any) at endpoint ("" = every endpoint), each only for its own device; it
// reports how many.
func (d *Doc) SayUnsub(s Signer, t map[string]bool, device, endpoint string, now time.Time) int {
	n := 0
	for _, cur := range d.LiveSubs(t) {
		if (device != "" && cur.Device != device) || (endpoint != "" && cur.Endpoint != endpoint) {
			continue
		}
		d.putSub(s, PushSub{Device: cur.Device, Endpoint: cur.Endpoint, Removed: true}, d.nextSubGen(cur.Endpoint, t), now)
		n++
	}
	return n
}

func (d *Doc) putSub(s Signer, sub PushSub, gen uint64, now time.Time) {
	sub.Gen, sub.By, sub.ByKey, sub.At, sub.Sig = gen, s.ID(), identity.EncodePublic(s.Public()), stamp(now), ""
	sub.Sig = signWith(s, "push-sub", sub)
	for i, old := range d.PushSubs {
		if old.Endpoint == sub.Endpoint && old.By == sub.By {
			d.PushSubs[i] = sub
			return
		}
	}
	d.PushSubs = append(d.PushSubs, sub)
}

// Digest names the roster state t sees (the winning statement about every
// device and computer), so a computer can say which one it applied.
func (d Doc) Digest(t map[string]bool) string {
	var lines []string
	for id, v := range d.DeviceStates(t) {
		lines = append(lines, fmt.Sprintf("d %s %d %t", id, v.Gen, v.Revoked))
	}
	seen := map[string]bool{}
	for _, v := range d.Vouches {
		if seen[v.Of] {
			continue
		}
		seen[v.Of] = true
		if best, ok := d.latestVouch(v.Of, t); ok {
			lines = append(lines, fmt.Sprintf("v %s %d %t", v.Of, best.Gen, best.Withdrawn))
		}
	}
	sort.Strings(lines)
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:8])
}

// Merging.

// mergeRoster fills out's roster from a and b: per signer slot the higher
// Gen wins and statements whose signature does not hold are dropped;
// nothing else goes (tombstones stay, whatever the switches say), except
// over the limits, where the statements of computers keep does not name go
// first (keep nil: the oldest go first).
func mergeRoster(out *Doc, a, b Doc, now time.Time, keep func(Doc) map[string]bool) {
	out.Switches = mergeSlots(a.Switches, b.Switches, Switch.valid,
		func(s Switch) string { return s.By },
		func(s, o Switch) bool { return beats(s.Gen, !s.On, s.Sig, o.Gen, !o.On, o.Sig) },
		func(Switch) bool { return false })
	out.Devices = mergeSlots(a.Devices, b.Devices, Device.valid,
		func(v Device) string { return v.ID + "\x00" + v.By },
		func(v, o Device) bool { return beats(v.Gen, v.Revoked, v.Sig, o.Gen, o.Revoked, o.Sig) },
		func(Device) bool { return false })
	out.Vouches = mergeSlots(a.Vouches, b.Vouches, Vouch.valid,
		func(v Vouch) string { return v.Of + "\x00" + v.By },
		func(v, o Vouch) bool { return beats(v.Gen, v.Withdrawn, v.Sig, o.Gen, o.Withdrawn, o.Sig) },
		func(Vouch) bool { return false })
	out.Computers = mergeSlots(a.Computers, b.Computers, Computer.valid,
		func(c Computer) string { return c.ID },
		func(c, o Computer) bool { return beats(c.Gen, false, c.Sig, o.Gen, false, o.Sig) },
		func(Computer) bool { return false })
	out.Pushes = mergeSlots(a.Pushes, b.Pushes, PushKeys.valid,
		func(k PushKeys) string { return k.By },
		func(k, o PushKeys) bool { return k.CreatedAt.Before(o.CreatedAt) },
		func(PushKeys) bool { return false })
	out.PushSubs = mergeSlots(a.PushSubs, b.PushSubs, PushSub.valid,
		func(s PushSub) string { return s.Endpoint + "\x00" + s.By },
		func(s, o PushSub) bool { return beats(s.Gen, s.Removed, s.Sig, o.Gen, o.Removed, o.Sig) },
		func(PushSub) bool { return false })
	var k map[string]bool
	if keep != nil && overLimits(out) {
		k = keep(*out)
	}
	out.Switches = capKept(out.Switches, maxSwitches, now, k, func(s Switch) (string, time.Time) { return s.By, s.At })
	out.Devices = capKept(out.Devices, maxDevices, now, k, func(v Device) (string, time.Time) { return v.By, v.At })
	out.Vouches = capKept(out.Vouches, maxVouches, now, k, func(v Vouch) (string, time.Time) { return v.By, v.At })
	out.Computers = capKept(out.Computers, maxComputers, now, k, func(c Computer) (string, time.Time) { return c.ID, c.At })
	out.Pushes = capKept(out.Pushes, maxPushKeys, now, k, func(p PushKeys) (string, time.Time) { return p.By, p.CreatedAt })
	out.PushSubs = capKept(out.PushSubs, maxPushSubs, now, k, func(s PushSub) (string, time.Time) { return s.By, s.At })
}

func overLimits(d *Doc) bool {
	return len(d.Switches) > maxSwitches || len(d.Devices) > maxDevices || len(d.Vouches) > maxVouches ||
		len(d.Computers) > maxComputers || len(d.Pushes) > maxPushKeys || len(d.PushSubs) > maxPushSubs
}

func mergeSlots[T any](a, b []T, valid func(T) bool, key func(T) string, wins func(T, T) bool, drop func(T) bool) []T {
	byKey := map[string]T{}
	var order []string
	for _, src := range [][]T{a, b} {
		for _, v := range src {
			if !valid(v) {
				continue
			}
			k := key(v)
			old, ok := byKey[k]
			if !ok {
				order = append(order, k)
				byKey[k] = v
				continue
			}
			if wins(v, old) {
				byKey[k] = v
			}
		}
	}
	var out []T
	for _, k := range order {
		if v := byKey[k]; !drop(v) {
			out = append(out, v)
		}
	}
	return out
}

// capKept keeps max entries, in their order: first those whose signer is in
// keep, then the newest by the signer's clock.
// futureSlack is how far past this computer's clock a record's stamp may be
// before capping takes it for made up.
const futureSlack = 10 * time.Minute

func capKept[T any](list []T, max int, now time.Time, keep map[string]bool, of func(T) (string, time.Time)) []T {
	if len(list) <= max {
		return list
	}
	idx := make([]int, len(list))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(i, j int) bool {
		bi, ai := of(list[idx[i]])
		bj, aj := of(list[idx[j]])
		if keep[bi] != keep[bj] {
			return keep[bi]
		}
		limit := now.Add(futureSlack)
		if fi, fj := ai.After(limit), aj.After(limit); fi != fj {
			return fj
		}
		return ai.After(aj)
	})
	kept := map[int]bool{}
	for _, i := range idx[:max] {
		kept[i] = true
	}
	out := make([]T, 0, max)
	for i, v := range list {
		if kept[i] {
			out = append(out, v)
		}
	}
	return out
}
