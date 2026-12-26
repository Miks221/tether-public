package node

// The account roster: the owner's devices and computers, kept in the
// account pool (internal/acctpool, roster.go) once the owner turns it on, so
// a device paired on one computer is accepted by every computer of the
// pool, under each one's own account grants, and a page that paired one
// computer finds the others. A computer that is not in a pool, or whose
// pool has the roster off, does none of this.
//
// Every record is signed with this node's identity, and this computer takes
// only the records of the computers it trusts (its trust file, and those
// they vouch for): the pool key alone adds nobody. What it takes it writes
// into its own devices.json (Source "account", inheriting), so the one
// authorization point stays Device.Has; an adopted device follows the
// roster, and goes when no trusted record keeps it. Revoking is
// account-wide unless --here, which also keeps the roster from adding the
// device back to this computer (account-roster-skip.json).
//
// The computers also share one VAPID key pair and the push subscriptions,
// so a phone that turned push on once hears from all of them. Logs carry
// device and computer ids and counts only.

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Miks221/tether-public/internal/accounts"
	"github.com/Miks221/tether-public/internal/acctpool"
	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/fsutil"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/webpush"
)

const (
	actionDevicesShare    = "devices.share"
	actionComputersList   = "account.computers.list"
	actionComputersTrust  = "account.computers.trust"
	actionComputersRemove = "account.computers.rm"

	// rosterEvery is how often a computer of a pool syncs the roster.
	rosterEvery = time.Minute
	// A device this computer does not know may be one the roster just
	// gained: its handshake starts a sync in the background (the device is
	// refused this time; a page retries a computer it found in the roster),
	// at most once a minute per device and once per rosterMissEvery in all.
	rosterMissEvery  = 5 * time.Second
	rosterMissDevice = time.Minute
	rosterOpTimeout  = 45 * time.Second

	rosterSkipFile = "account-roster-skip.json"
)

type accountRoster struct {
	n     *Node
	store func() *acctpool.Store
	sem   chan struct{} // one pool operation of this node at a time
	every time.Duration
	bg    sync.WaitGroup // updates run in the background

	mu        sync.Mutex
	doc       acctpool.Doc // the last copy synced
	have      bool
	on        bool            // the switch of the trusted computers says on
	trusted   map[string]bool // the computers this one trusts in doc
	removed   map[string]bool
	push      *acctpool.PushKeys // the pair the trusted computers share
	syncedAt  time.Time          // the last sync that reached the cloud
	applied   *acctpool.Applied  // the receipt to publish
	pending   map[string]uint64  // devices paired here whose record is on its way, by publish
	pubSeq    uint64
	closed    bool // the node is closing: no new background updates
	following bool // a follow-up update is queued
	offering  bool
	missAt    time.Time
	missOf    map[string]time.Time
}

func (n *Node) registerRoster() {
	n.acct = &accountRoster{
		n:       n,
		store:   func() *acctpool.Store { return accounts.PoolStore(n.cfg) },
		sem:     make(chan struct{}, 1),
		every:   rosterEvery,
		pending: map[string]uint64{},
		missOf:  map[string]time.Time{},
	}
	n.Handle(string(capability.AccountComputers), n.accountComputers)
	n.HandleLocal(actionDevicesShare, n.devicesShare)
	n.HandleLocal(actionComputersList, n.computersList)
	n.HandleLocal(actionComputersTrust, n.computersTrust)
	n.HandleLocal(actionComputersRemove, n.computersRemove)
}

// inPool reports whether this computer holds a pool key.
func (r *accountRoster) inPool() bool {
	if r == nil {
		return false
	}
	_, err := acctpool.LoadKey(r.store().KeyPath)
	return err == nil
}

func (r *accountRoster) self() string { return r.n.rem.id.ID() }

func (r *accountRoster) trustPath() string {
	return filepath.Join(r.n.cfg.Paths.Config, acctpool.TrustFileName)
}

// loadTrust reads the trust file; a damaged one trusts nobody but this
// computer.
func (r *accountRoster) loadTrust() acctpool.TrustFile {
	tf, err := acctpool.LoadTrust(r.trustPath())
	if err != nil {
		r.n.log.Error("account trust file unreadable: trusting no other computer", "err", err.Error())
		return acctpool.TrustFile{}
	}
	return tf
}

// view is the last copy synced and what this computer trusts in it.
type rosterView struct {
	doc     acctpool.Doc
	have    bool
	isOn    bool
	trusted map[string]bool
	removed map[string]bool
}

func (r *accountRoster) view() rosterView {
	r.mu.Lock()
	defer r.mu.Unlock()
	return rosterView{doc: r.doc, have: r.have, isOn: r.on, trusted: r.trusted, removed: r.removed}
}

func (v rosterView) on() bool { return v.have && v.isOn }

// knownDeviceIDs is the live device ids in the account roster this computer
// trusts. A revoked record does not take a short-number suffix. The short
// number is recomputed from this set plus the local roster, so a device
// that is not on this computer yet can still lengthen a local one.
func (r *accountRoster) knownDeviceIDs() []string {
	if r == nil {
		return nil
	}
	v := r.view()
	if !v.on() {
		return nil
	}
	var ids []string
	for id, dev := range v.doc.DeviceStates(v.trusted) {
		if dev.Revoked || !deviceIDPattern.MatchString(id) {
			continue
		}
		ids = append(ids, id)
	}
	return ids
}

var (
	errNotInPool = errors.New("this computer is not in an account pool (tether account init or join)")
	errRosterOff = errors.New("the account roster is off (tether account roster on)")
)

// update brings this computer and the pool level, applies fn with the
// computers this one trusts (fn may run more than once and must only edit
// the document; it runs only with the roster on), publishes what this
// computer says of itself and its vouches, then takes what the roster says
// into devices.json.
func (r *accountRoster) update(ctx context.Context, fn func(*acctpool.Doc, map[string]bool) bool) (acctpool.Doc, acctpool.SyncState, error) {
	if !r.inPool() {
		return acctpool.Doc{}, acctpool.SyncState{}, errNotInPool
	}
	select {
	case r.sem <- struct{}{}:
	case <-ctx.Done():
		return acctpool.Doc{}, acctpool.SyncState{}, ctx.Err()
	}
	defer func() { <-r.sem }()
	s := r.store()
	if s.Now == nil {
		s.Now = r.n.now
	}
	tf := r.loadTrust()
	me := r.n.rem.id
	d, st, err := s.Update(ctx, func(d *acctpool.Doc) (bool, error) {
		t, removed := d.TrustedBy(me.ID(), tf.IDs())
		on := d.RosterOnFor(t)
		// its own record only says how to reach it: written while any
		// computer has the roster on, so one it does not trust yet can
		// name it in computers trust
		if !on && !d.RosterOn() {
			return false, nil
		}
		changed := r.publishSelf(d, tf)
		if !on {
			return changed, nil
		}
		if fn != nil && fn(d, t) {
			changed = true
		}
		for _, c := range tf.Computers {
			if !removed[c.ID] && d.SayVouch(me, t, c.ID, c.Key, false, r.n.now()) {
				changed = true
			}
		}
		return changed, nil
	})
	if err != nil {
		return d, st, err
	}
	r.apply(d, st)
	return d, st, nil
}

// later runs an update in the background: a pairing or a subscription
// succeeds whether or not the pool can be reached now (an offline change
// stays in the local copy until the next sync). done runs after it.
func (r *accountRoster) later(what string, fn func(*acctpool.Doc, map[string]bool) bool, done func()) {
	in := r.inPool()
	r.mu.Lock()
	if r.closed || !in {
		r.mu.Unlock()
		if done != nil {
			done()
		}
		return
	}
	r.bg.Add(1)
	r.mu.Unlock()
	go func() {
		defer r.bg.Done()
		if done != nil {
			defer done()
		}
		ctx, cancel := context.WithTimeout(r.n.ctx, rosterOpTimeout)
		defer cancel()
		if _, _, err := r.update(ctx, fn); err != nil && r.n.ctx.Err() == nil {
			r.n.log.Warn("account roster not updated", "what", what, "err", rosterErr(err))
		}
	}()
}

// rosterErr is a pool error for the log: the pool's own messages carry no
// secret, a mailbox error is cut to its first line.
func rosterErr(err error) string {
	s := err.Error()
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	if len(s) > 160 {
		s = s[:160]
	}
	return s
}

// publishSelf writes what this computer says of itself: how to reach it,
// the receipt of the roster it applied, and its join proof until the
// issuer vouches for it.
func (r *accountRoster) publishSelf(d *acctpool.Doc, tf acctpool.TrustFile) bool {
	me := r.n.rem.id
	r.mu.Lock()
	applied := r.applied
	r.mu.Unlock()
	c := acctpool.Computer{Name: r.n.cfg.Relay.DisplayName(), Relay: r.n.cfg.Relay.Host(), Applied: applied,
		Join: tf.Proof(me.ID(), identity.EncodePublic(me.Public()))}
	return d.SayComputer(me, c, r.n.now())
}

// apply takes what the roster says into this computer: the trust file
// follows withdrawals and redeems the join codes it gave out, devices.json
// follows the device records, the sender the shared push keys; then the
// receipt of this state is published.
func (r *accountRoster) apply(d acctpool.Doc, st acctpool.SyncState) {
	now := r.n.now()
	r.mu.Lock()
	r.doc, r.have = d, true
	if st.Online {
		r.syncedAt = now
	}
	r.mu.Unlock()
	self := r.self()
	if t, _ := d.TrustedBy(self, r.loadTrust().IDs()); !d.RosterOnFor(t) {
		r.mu.Lock()
		r.on, r.trusted, r.removed, r.push = false, nil, nil, nil
		r.mu.Unlock()
		return
	}
	var redeemed []acctpool.Computer
	tf, err := acctpool.UpdateTrust(r.trustPath(), func(tf *acctpool.TrustFile) (bool, error) {
		redeemed = nil
		_, removed := d.TrustedBy(self, tf.IDs())
		changed := false
		for id := range removed {
			if tf.Drop(id) {
				changed = true
				r.n.log.Info("computer withdrawn through the account roster", "computer", id)
			}
		}
		for _, c := range d.Computers {
			if c.ID == self || tf.Has(c.ID) {
				continue
			}
			if tf.Redeem(self, c, now) && tf.Add(c.ID, c.PublicKey, "join", now) {
				redeemed = append(redeemed, c)
				changed = true
				r.n.log.Info("computer joined with a code from this computer", "computer", c.ID)
			}
		}
		if tf.Joined != nil && d.Vouched(tf.Joined.Issuer, self) {
			tf.Joined = nil
			changed = true
		}
		return changed, nil
	})
	if err != nil {
		r.n.log.Error("account trust file not updated: trusting no other computer directly", "err", err.Error())
		tf = acctpool.TrustFile{}
	}
	t, removed := d.TrustedBy(self, tf.IDs())
	push := r.pushPair(d, t)
	r.mu.Lock()
	r.on, r.trusted, r.removed, r.push = true, t, removed, push
	r.mu.Unlock()
	r.applyDevices(d, t)
	r.adoptPushKeys(push)
	if st.Online && push == nil {
		r.offerPushKeys()
	}
	digest := d.Digest(t)
	own, _ := d.ComputerByID(self)
	if len(redeemed) > 0 || own.Applied == nil || own.Applied.Digest != digest {
		r.mu.Lock()
		r.applied = &acctpool.Applied{Rev: st.Rev, Digest: digest, At: now.UTC().Truncate(time.Second)}
		r.mu.Unlock()
		r.followUp(redeemed)
	}
}

// followUp publishes, once more, the receipt and the vouches for computers
// that just proved a join code (which outrank an earlier withdrawal: the
// owner gave them the code).
func (r *accountRoster) followUp(redeemed []acctpool.Computer) {
	r.mu.Lock()
	if r.following && len(redeemed) == 0 {
		r.mu.Unlock()
		return
	}
	r.following = true
	r.mu.Unlock()
	me := r.n.rem.id
	r.later("receipt", func(d *acctpool.Doc, t map[string]bool) bool {
		changed := false
		for _, c := range redeemed {
			if d.SayVouch(me, t, c.ID, c.PublicKey, true, r.n.now()) {
				changed = true
			}
		}
		return changed
	}, func() {
		r.mu.Lock()
		r.following = false
		r.mu.Unlock()
	})
}

// applyDevices adds the live devices this computer does not hold, removes
// the revoked ones, and removes adopted devices no trusted record keeps.
func (r *accountRoster) applyDevices(d acctpool.Doc, t map[string]bool) {
	roster := r.n.rem.roster
	states := d.DeviceStates(t)
	skip := r.skipped()
	now := r.n.now()
	r.mu.Lock()
	pending := map[string]bool{}
	for id := range r.pending {
		pending[id] = true
	}
	r.mu.Unlock()
	added, gone := 0, 0
	for id, v := range states {
		if v.Revoked {
			if pending[id] || roster.Get(id) == nil {
				continue
			}
			if err := roster.Revoke(id); err != nil {
				if !errors.Is(err, capability.ErrNoDevice) {
					r.n.log.Error("account roster: revoked device not removed", "device", id, "err", err.Error())
				}
				continue
			}
			r.n.pushForget(id)
			r.n.log.Info("device revoked through the account roster", "device", id, "by", v.By)
			gone++
			continue
		}
		if skip[id] || roster.Get(id) != nil {
			continue
		}
		pub, ok := rosterKey(id, v.PublicKey)
		if !ok {
			continue
		}
		name, ok := deviceName(v.Name)
		if !ok {
			name = "device"
		}
		storage := v.KeyStorage
		if storage != capability.KeyNonExportable && storage != capability.KeyExportable {
			storage = ""
		}
		dev, err := roster.AddFromAccount(name, pub, storage, now)
		switch {
		case errors.Is(err, capability.ErrPresent):
		case err != nil:
			r.n.log.Error("account roster: device not added", "device", id, "err", err.Error())
		default:
			r.n.log.Info("device added from the account roster", "device", dev.ID, "by", v.By)
			added++
		}
	}
	for _, dev := range roster.List() {
		if dev.Source != capability.SourceAccount {
			continue
		}
		if v, ok := states[dev.ID]; ok && !v.Revoked {
			continue
		}
		if ok, err := roster.RevokeAdopted(dev.ID); err != nil {
			r.n.log.Error("account roster: device not removed", "device", dev.ID, "err", err.Error())
		} else if ok {
			r.n.pushForget(dev.ID)
			r.n.log.Info("device no longer in the account roster", "device", dev.ID)
			gone++
		}
	}
	if added+gone > 0 {
		r.n.log.Info("account roster synced", "added", added, "removed", gone)
	}
}

// rosterKey is the key of a roster entry whose id is derived from it, and
// that is not weak.
func rosterKey(id, b64 string) (ed25519.PublicKey, bool) {
	pub, err := identity.DecodePublic(b64)
	if err != nil || identity.WeakKey(pub) || identity.DeviceID(pub) != id {
		return nil, false
	}
	return pub, true
}

// revokedInRoster reports whether the computers this one trusts revoked id.
func (r *accountRoster) revokedInRoster(id string) bool {
	if r == nil {
		return false
	}
	v := r.view()
	if !v.have && r.inPool() {
		// not synced since the start: the copy kept here says
		d, err := r.store().Peek()
		if err != nil {
			return true
		}
		t, _ := d.TrustedBy(r.self(), r.loadTrust().IDs())
		st, ok := d.DeviceState(id, t)
		return d.RosterOnFor(t) && ok && st.Revoked
	}
	if !v.on() {
		return false
	}
	s, ok := v.doc.DeviceState(id, v.trusted)
	return ok && s.Revoked
}

// close stops new background updates and waits for those running.
func (r *accountRoster) close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
	r.bg.Wait()
}

// Push.

// pushPair is the oldest key pair a trusted computer offered that is a
// valid pair.
func (r *accountRoster) pushPair(d acctpool.Doc, t map[string]bool) *acctpool.PushKeys {
	for _, k := range d.PushKeyPairs(t) {
		if webpush.ValidPair(webpush.Keys{Public: k.Public, Private: k.Private}) {
			k := k
			return &k
		}
	}
	return nil
}

// offerPushKeys offers this computer's key pair when no trusted computer
// offered one: right after a sync that reached the cloud, and only if the
// pool still has none then (the first written stays).
func (r *accountRoster) offerPushKeys() {
	if !r.n.cfg.Push.Enabled {
		return
	}
	k, err := webpush.LoadKeys(r.n.cfg.VAPIDPath())
	if err != nil || !webpush.ValidPair(k) {
		return
	}
	r.mu.Lock()
	if r.offering {
		r.mu.Unlock()
		return
	}
	r.offering = true
	r.mu.Unlock()
	me := r.n.rem.id
	r.later("push keys", func(d *acctpool.Doc, t map[string]bool) bool {
		if r.pushPair(*d, t) != nil {
			return false
		}
		return d.SayPushKeys(me, k.Public, k.Private, r.n.now())
	}, func() {
		r.mu.Lock()
		r.offering = false
		r.mu.Unlock()
	})
}

// adoptPushKeys makes the shared pair this computer's: vapid.json is kept
// beside as a backup and the sender switches without a restart.
func (r *accountRoster) adoptPushKeys(k *acctpool.PushKeys) {
	cf := r.n.cf
	if k == nil || cf == nil || !r.n.cfg.Push.Enabled {
		return
	}
	keys := webpush.Keys{Public: k.Public, Private: k.Private}
	if s := cf.sender(); s != nil {
		cf.pushMu.RLock()
		same := s.Keys == keys
		cf.pushMu.RUnlock()
		if same {
			return
		}
	}
	if err := webpush.Replace(r.n.cfg.VAPIDPath(), keys, r.n.now()); err != nil {
		r.n.log.Error("push keys of the account not saved", "err", err.Error())
		return
	}
	cf.setPushKeys(keys, r.n.pushSubject())
	r.n.log.Info("push keys taken from the account roster", "by", k.By)
}

// sharesPush reports whether this computer pushes with the shared keys, so
// a subscription made with them may be shared.
func (r *accountRoster) sharesPush() bool {
	if r == nil || r.n.cf == nil {
		return false
	}
	r.mu.Lock()
	k := r.push
	r.mu.Unlock()
	s := r.n.cf.sender()
	if k == nil || s == nil {
		return false
	}
	r.n.cf.pushMu.RLock()
	defer r.n.cf.pushMu.RUnlock()
	return s.Keys.Public == k.Public
}

// subs are the shared live subscriptions of devices this computer accepts,
// when it pushes with the keys they were made for.
func (r *accountRoster) subs() []webpush.Subscription {
	if !r.sharesPush() {
		return nil
	}
	v := r.view()
	var out []webpush.Subscription
	for _, s := range v.doc.LiveSubs(v.trusted) {
		if r.n.rem.roster.Get(s.Device) == nil {
			continue
		}
		out = append(out, webpush.Subscription{Device: s.Device, Endpoint: s.Endpoint, P256dh: s.P256dh, Auth: s.Auth, Added: s.Added, Mute: subMute(s.Ext)})
	}
	return out
}

// subMute reads the kinds a shared subscription turned off from its Ext.
// A kind this computer does not know is ignored; only broken JSON yields none.
func subMute(ext acctpool.Ext) []string {
	raw, ok := ext[extMute]
	if !ok {
		return nil
	}
	var mute []string
	if json.Unmarshal(raw, &mute) != nil {
		return nil
	}
	on := map[string]bool{}
	for _, k := range mute {
		for _, kind := range webpush.Kinds {
			if k == kind {
				on[k] = true
				break
			}
		}
	}
	var out []string
	for _, kind := range webpush.Kinds {
		if on[kind] {
			out = append(out, kind)
		}
	}
	return out
}

// extMute is the Ext key of a shared subscription's muted kinds.
const extMute = "mute"

// shareSub puts a subscription made here into the pool.
func (r *accountRoster) shareSub(sub webpush.Subscription) {
	if !r.sharesPush() {
		return
	}
	var ext acctpool.Ext
	if len(sub.Mute) > 0 {
		raw, _ := json.Marshal(sub.Mute)
		ext = acctpool.Ext{extMute: raw}
	}
	me := r.n.rem.id
	r.later("push subscription", func(d *acctpool.Doc, t map[string]bool) bool {
		return d.SaySub(me, t, acctpool.PushSub{Device: sub.Device, Endpoint: sub.Endpoint, P256dh: sub.P256dh, Auth: sub.Auth, Added: sub.Added, Ext: ext}, r.n.now())
	}, nil)
}

// dropSubs removes shared subscriptions: of device ("" = any) at endpoint
// ("" = all of the device's).
func (r *accountRoster) dropSubs(device, endpoint string) {
	if r == nil {
		return
	}
	v := r.view()
	if !v.on() {
		return
	}
	any := false
	for _, s := range v.doc.LiveSubs(v.trusted) {
		if (device == "" || s.Device == device) && (endpoint == "" || s.Endpoint == endpoint) {
			any = true
			break
		}
	}
	if !any {
		return
	}
	me := r.n.rem.id
	r.later("push unsubscribe", func(d *acctpool.Doc, t map[string]bool) bool {
		return d.SayUnsub(me, t, device, endpoint, r.n.now()) > 0
	}, nil)
}

// Devices.

// publishDevice puts a device paired here into the roster, and takes it
// off this computer's skip list. Until the record is written the device is
// not removed for an older revocation.
func (r *accountRoster) publishDevice(dev *capability.Device) {
	if r == nil || dev == nil || !r.inPool() {
		return
	}
	r.unskip(dev.ID)
	v := accountDevice(dev)
	r.mu.Lock()
	r.pubSeq++
	seq := r.pubSeq
	r.pending[v.ID] = seq
	r.mu.Unlock()
	mine := func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.pending[v.ID] == seq
	}
	me := r.n.rem.id
	r.later("device", func(d *acctpool.Doc, t map[string]bool) bool {
		// revoked here (or paired again) since: that stands
		if !mine() {
			return false
		}
		return d.SayDevice(me, t, v, r.n.now())
	}, func() {
		r.mu.Lock()
		if r.pending[v.ID] == seq {
			delete(r.pending, v.ID)
		}
		r.mu.Unlock()
	})
}

// cancelPublish drops a record of id still on its way: the owner revoked
// the device here.
func (r *accountRoster) cancelPublish(id string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	delete(r.pending, id)
	r.mu.Unlock()
}

func accountDevice(dev *capability.Device) acctpool.Device {
	return acctpool.Device{ID: dev.ID, PublicKey: dev.PublicKey, Name: dev.Name, KeyStorage: dev.KeyStorage}
}

// syncForMiss starts a sync for a device this computer does not know; it
// does not wait (the id is the device's own unchecked claim).
func (r *accountRoster) syncForMiss(id string) {
	if r == nil || !r.view().on() {
		return
	}
	now := time.Now()
	r.mu.Lock()
	if now.Sub(r.missAt) < rosterMissEvery || now.Sub(r.missOf[id]) < rosterMissDevice {
		r.mu.Unlock()
		return
	}
	if len(r.missOf) >= 256 {
		r.missOf = map[string]time.Time{}
	}
	r.missAt, r.missOf[id] = now, now
	r.mu.Unlock()
	r.later("device seen", nil, nil)
}

// watch syncs every r.every while this computer is in a pool.
func (r *accountRoster) watch() {
	first := time.NewTimer(3 * time.Second)
	defer first.Stop()
	select {
	case <-r.n.ctx.Done():
		return
	case <-first.C:
	}
	t := time.NewTicker(r.every)
	defer t.Stop()
	for {
		if r.inPool() {
			ctx, cancel := context.WithTimeout(r.n.ctx, rosterOpTimeout)
			if _, _, err := r.update(ctx, nil); err != nil && r.n.ctx.Err() == nil {
				r.n.log.Debug("account roster sync failed", "err", rosterErr(err))
			}
			cancel()
		}
		select {
		case <-r.n.ctx.Done():
			return
		case <-t.C:
		}
	}
}

// The skip list: devices revoked on this computer only, which the roster
// must not bring back here.

func (r *accountRoster) skipPath() string { return filepath.Join(r.n.cfg.Paths.Config, rosterSkipFile) }

func (r *accountRoster) skipped() map[string]bool {
	out := map[string]bool{}
	raw, err := os.ReadFile(r.skipPath())
	if err != nil {
		return out
	}
	var ids []string
	if json.Unmarshal(raw, &ids) != nil {
		return out
	}
	for _, id := range ids {
		out[id] = true
	}
	return out
}

func (r *accountRoster) setSkipped(m map[string]bool) error {
	ids := make([]string, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	raw, _ := json.Marshal(ids)
	return fsutil.WriteFileAtomic(r.skipPath(), raw, 0o600)
}

// skip keeps the roster from adding id here; added says it was not skipped
// before.
func (r *accountRoster) skip(id string) (added bool, err error) {
	m := r.skipped()
	if m[id] {
		return false, nil
	}
	m[id] = true
	return true, r.setSkipped(m)
}

func (r *accountRoster) unskip(id string) {
	m := r.skipped()
	if !m[id] {
		return
	}
	delete(m, id)
	if err := r.setSkipped(m); err != nil {
		r.n.log.Error("account roster skip list not saved", "err", err.Error())
	}
}

// Requests.

// computerInfo is one computer as account.computers gives it.
type computerInfo struct {
	ID    string `json:"id"`
	Key   string `json:"key"` // base64 Ed25519, as a pairing link carries it
	Name  string `json:"name"`
	Relay string `json:"relay,omitempty"`
	Self  bool   `json:"self,omitempty"`
}

// accountComputers tells a device of the roster the computers this one
// trusts, so a page adds the others; any other device learns only whether
// there is a roster.
func (n *Node) accountComputers(ctx context.Context, c Caller, _ json.RawMessage) (any, error) {
	out := map[string]any{"pool": false, "shared": false, "computers": []computerInfo{}}
	r := n.acct
	if !r.inPool() {
		return out, nil
	}
	v := r.view()
	if !v.have {
		uctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, _, err := r.update(uctx, nil)
		cancel()
		if err != nil {
			return nil, protocol.NewError(protocol.CodeUnavailable, "the account roster cannot be read now")
		}
		v = r.view()
	}
	if !v.on() {
		return out, nil
	}
	out["pool"] = true
	if c.Device == "" {
		return out, nil
	}
	if s, ok := v.doc.DeviceState(c.Device, v.trusted); !ok || s.Revoked {
		return out, nil
	}
	self := n.rem.id.ID()
	list := []computerInfo{}
	for _, comp := range v.doc.Computers {
		if !v.trusted[comp.ID] {
			continue
		}
		name := strings.TrimSpace(comp.Name)
		if !nodeNameOK(name) {
			name = ""
		}
		relay := comp.Relay
		if !relayHostOK(relay) {
			relay = ""
		}
		list = append(list, computerInfo{ID: comp.ID, Key: comp.PublicKey, Name: name, Relay: relay, Self: comp.ID == self})
	}
	out["shared"], out["computers"] = true, list
	return out, nil
}

func nodeNameOK(s string) bool {
	if s == "" || len([]rune(s)) > 64 {
		return false
	}
	for _, c := range s {
		if c < 0x20 || c == 0x7f {
			return false
		}
	}
	return true
}

// relayHostOK accepts a host name: letters, digits, dots and hyphens.
func relayHostOK(s string) bool {
	if s == "" || len(s) > 253 {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '-') {
			return false
		}
	}
	return true
}

// devicesShare puts devices paired here that inherit the account grants
// into the roster (those paired before the roster are not put there by
// themselves). A device with grants of its own is refused: elsewhere it
// would get the account grants, so the owner decides with devices inherit,
// which shares it too.
func (n *Node) devicesShare(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		IDs []string `json:"ids"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if len(a.IDs) == 0 || len(a.IDs) > 64 {
		return nil, protocol.NewError(protocol.CodeBadRequest, "name one to 64 device ids")
	}
	var devs []acctpool.Device
	for _, id := range a.IDs {
		if !deviceIDPattern.MatchString(id) {
			return nil, protocol.NewError(protocol.CodeBadRequest, "id must be a device id (dev_ and 24 characters)")
		}
		d := n.rem.roster.Get(id)
		if d == nil {
			return nil, protocol.NewError(protocol.CodeBadRequest, "%s is not in the roster of this computer", id)
		}
		if !d.Inherit {
			return nil, protocol.NewError(protocol.CodeBadRequest, "%s has grants of its own: tether devices inherit %s gives it the account grants and shares it", id, id)
		}
		devs = append(devs, accountDevice(d))
	}
	if !n.acct.inPool() {
		return nil, protocol.NewError(protocol.CodeUnavailable, "%v", errNotInPool)
	}
	for _, v := range devs {
		n.acct.unskip(v.ID)
	}
	me := n.rem.id
	uctx, cancel := context.WithTimeout(ctx, rosterOpTimeout)
	defer cancel()
	_, st, err := n.acct.update(uctx, func(d *acctpool.Doc, t map[string]bool) bool {
		changed := false
		for _, v := range devs {
			if d.SayDevice(me, t, v, n.now()) {
				changed = true
			}
		}
		return changed
	})
	if err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "the account roster was not changed: %s", rosterErr(err))
	}
	if !n.acct.view().on() {
		return nil, protocol.NewError(protocol.CodeUnavailable, "%v", errRosterOff)
	}
	n.log.Info("devices shared to the account roster", "count", len(devs), "online", st.Online)
	return map[string]any{"shared": len(devs), "online": st.Online}, nil
}

// revokeEverywhere records a revocation in the roster; account is false
// when this computer is not in a pool with the roster on. others are the
// other computers that are to apply it.
func (n *Node) revokeEverywhere(ctx context.Context, id string) (account, online bool, others int, err error) {
	if !n.acct.inPool() {
		return false, false, 0, nil
	}
	me := n.rem.id
	uctx, cancel := context.WithTimeout(ctx, rosterOpTimeout)
	defer cancel()
	_, st, err := n.acct.update(uctx, func(d *acctpool.Doc, t map[string]bool) bool {
		a := d.SayRevoke(me, t, id, n.now())
		b := d.SayUnsub(me, t, id, "", n.now()) > 0
		return a || b
	})
	if err != nil {
		return false, false, 0, err
	}
	if !n.acct.view().on() {
		return false, false, 0, nil
	}
	return true, st.Online, len(n.acct.view().trusted) - 1, nil
}

// computerRow is one computer as `tether account computers` lists it.
type computerRow struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Relay    string `json:"relay,omitempty"`
	Self     bool   `json:"self,omitempty"`
	Trusted  bool   `json:"trusted"`
	Direct   bool   `json:"direct,omitempty"`  // in this computer's trust file
	Removed  bool   `json:"removed,omitempty"` // withdrawn by a computer this one trusts
	Current  bool   `json:"current"`           // applied the roster state this computer sees
	Applied  int64  `json:"applied,omitempty"` // when it last published its receipt (unix ms)
	AppliedR int64  `json:"applied_rev,omitempty"`
}

func (n *Node) computersList(ctx context.Context, _ Caller, _ json.RawMessage) (any, error) {
	uctx, cancel := context.WithTimeout(ctx, rosterOpTimeout)
	defer cancel()
	d, st, err := n.acct.update(uctx, nil)
	if err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "%s", rosterErr(err))
	}
	out := map[string]any{"roster": n.acct.view().on(), "online": st.Online, "rev": st.Rev, "computers": []computerRow{}, "devices": 0}
	if !n.acct.view().on() {
		return out, nil
	}
	v := n.acct.view()
	tf := n.acct.loadTrust()
	digest := d.Digest(v.trusted)
	self := n.rem.id.ID()
	rows := []computerRow{}
	for _, c := range d.Computers {
		row := computerRow{ID: c.ID, Name: c.Name, Relay: c.Relay, Self: c.ID == self, Trusted: v.trusted[c.ID],
			Direct: tf.Has(c.ID), Removed: v.removed[c.ID]}
		if c.Applied != nil {
			row.Current, row.Applied, row.AppliedR = c.Applied.Digest == digest, c.Applied.At.UnixMilli(), c.Applied.Rev
		}
		rows = append(rows, row)
	}
	devices := 0
	for _, s := range d.DeviceStates(v.trusted) {
		if !s.Revoked {
			devices++
		}
	}
	n.acct.mu.Lock()
	synced := n.acct.syncedAt
	n.acct.mu.Unlock()
	out["computers"], out["devices"] = rows, devices
	if !synced.IsZero() {
		out["synced"] = synced.UnixMilli()
	}
	return out, nil
}

// computersTrust trusts a computer of the pool on the owner's word (its id,
// read on that computer): this computer then takes its records and vouches
// for it, which outranks an earlier withdrawal.
func (n *Node) computersTrust(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		ID string `json:"id"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	self := n.rem.id.ID()
	if !deviceIDPattern.MatchString(a.ID) || a.ID == self {
		return nil, protocol.NewError(protocol.CodeBadRequest, "id must be another computer's id (tether status on it)")
	}
	uctx, cancel := context.WithTimeout(ctx, rosterOpTimeout)
	defer cancel()
	d, _, err := n.acct.update(uctx, nil)
	if err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "%s", rosterErr(err))
	}
	c, ok := d.ComputerByID(a.ID)
	if !ok {
		return nil, protocol.NewError(protocol.CodeBadRequest, "%s has not written itself into the roster yet (it does within a minute of joining, with the roster on)", a.ID)
	}
	if _, err := acctpool.UpdateTrust(n.acct.trustPath(), func(tf *acctpool.TrustFile) (bool, error) {
		return tf.Add(c.ID, c.PublicKey, "owner", n.now()), nil
	}); err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "trust file not saved: %v", err)
	}
	me := n.rem.id
	_, st, err := n.acct.update(uctx, func(d *acctpool.Doc, t map[string]bool) bool {
		return d.SayVouch(me, t, c.ID, c.PublicKey, true, n.now())
	})
	if err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "trusted here; the roster was not changed: %s", rosterErr(err))
	}
	n.log.Info("computer trusted in the account roster", "computer", c.ID)
	return map[string]any{"id": c.ID, "trusted": true, "online": st.Online}, nil
}

// computersRemove withdraws a computer: every computer that trusts this
// one stops taking its records (the devices only it published go from
// them) and pages stop adding it. It keeps the pool key: see AGENTS.md.
func (n *Node) computersRemove(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		ID string `json:"id"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	self := n.rem.id.ID()
	if !deviceIDPattern.MatchString(a.ID) || a.ID == self {
		return nil, protocol.NewError(protocol.CodeBadRequest, "id must be another computer's id (see tether account computers)")
	}
	tf := n.acct.loadTrust()
	key := ""
	for _, c := range tf.Computers {
		if c.ID == a.ID {
			key = c.Key
		}
	}
	if v := n.acct.view(); key == "" && v.have {
		if c, ok := v.doc.ComputerByID(a.ID); ok {
			key = c.PublicKey
		}
	}
	if key == "" {
		return nil, protocol.NewError(protocol.CodeBadRequest, "%s is not a computer of the account", a.ID)
	}
	if _, err := acctpool.UpdateTrust(n.acct.trustPath(), func(tf *acctpool.TrustFile) (bool, error) {
		return tf.Drop(a.ID), nil
	}); err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "trust file not saved: %v", err)
	}
	me := n.rem.id
	uctx, cancel := context.WithTimeout(ctx, rosterOpTimeout)
	defer cancel()
	_, st, err := n.acct.update(uctx, func(d *acctpool.Doc, t map[string]bool) bool {
		return d.SayWithdraw(me, t, a.ID, key, n.now())
	})
	if err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "no longer trusted here; the roster was not changed: %s", rosterErr(err))
	}
	if !n.acct.view().on() {
		return nil, protocol.NewError(protocol.CodeUnavailable, "%v", errRosterOff)
	}
	n.log.Info("computer withdrawn from the account roster", "computer", a.ID)
	return map[string]any{"id": a.ID, "removed": true, "online": st.Online}, nil
}
