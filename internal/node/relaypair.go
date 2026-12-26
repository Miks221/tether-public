package node

// Pairing over the relay (design D6). pair.issue hands out a link next to
// the 8-digit code when the relay is connected; the link's secret lives
// only in memory, pairs one device and opens the relay's pairing window
// until it expires. The device proves the secret inside the end-to-end
// handshake (relayOut.pair); the code is never taken through the relay.
// pair.wait lets `tether pair` show the device that paired.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/e2e"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/passkey"
	"github.com/Miks221/tether-public/internal/protocol"
)

const (
	actionPairWait     = "pair.wait"
	maxPairWait        = 5 * time.Minute
	pairedLogSize      = 16
	pairWindowSlack    = time.Second // after a secret expires, before the window is told again
	errPairingRefusal  = "pairing refused"
	errPairingNotSaved = "pairing not saved"
)

// pairedDevice is a device that paired, through Entry, for pair.wait.
type pairedDevice struct {
	ID         string
	Name       string
	KeyStorage string
	Entry      string
	At         time.Time
}

// pairNotes keeps the last devices that paired, with a link over the relay
// or the code over the tailnet, and wakes pair.wait when one does.
type pairNotes struct {
	mu   sync.Mutex
	log  []pairedDevice
	wake chan struct{} // closed and replaced on every pairing
}

func (p *pairNotes) add(d pairedDevice) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.log = append(p.log, d)
	if len(p.log) > pairedLogSize {
		p.log = p.log[len(p.log)-pairedLogSize:]
	}
	if p.wake != nil {
		close(p.wake)
		p.wake = nil
	}
}

// since returns the first device that paired at or after t, or a channel
// closed at the next pairing.
func (p *pairNotes) since(t time.Time) (*pairedDevice, <-chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.log {
		if !p.log[i].At.Before(t) {
			d := p.log[i]
			return &d, nil
		}
	}
	if p.wake == nil {
		p.wake = make(chan struct{})
	}
	return nil, p.wake
}

// pairLink issues a link secret and opens the relay's pairing window for
// it; the window is told again once the secret expired.
func (n *Node) relayNow() *relayOut {
	n.relayMu.RLock()
	defer n.relayMu.RUnlock()
	return n.relay
}

func (n *Node) setRelay(r *relayOut) {
	n.relayMu.Lock()
	n.relay = r
	n.relayMu.Unlock()
}

func (n *Node) pairLink(ctx context.Context, out map[string]any) {
	relay := n.relayNow()
	if relay == nil {
		return
	}
	st := relay.status()
	if !st.Connected {
		why := "the relay is not connected"
		if st.LastError != "" {
			why += ": " + st.LastError
		}
		out["link_error"] = why
		return
	}
	r := n.rem
	secret, exp, err := r.links.Issue()
	if err != nil {
		n.log.Error("pairing link", "err", err.Error())
		out["link_error"] = "could not issue a pairing link"
		return
	}
	link := identity.PairLink{Node: r.self, Key: r.id.Public(), Secret: secret, Expiry: exp, Name: relay.name}
	// the window is open before tether pair shows the link
	relay.updatePairingWindow(ctx)
	time.AfterFunc(time.Until(exp)+pairWindowSlack, func() {
		if cur := n.relayNow(); cur != nil {
			cur.updatePairingWindow(n.ctx)
		}
	})
	n.log.Info("pairing link issued", "expires", exp.UTC().Format(time.RFC3339))
	out["link"] = link.URL(relay.host)
	out["link_expires_at"] = exp.UnixMilli()
	out["fingerprint"] = identity.Fingerprint(r.id.Public())
}

// updatePairingWindow tells the relay the window of the live link secrets:
// open until the last expires, closed when none is live. The secrets are
// read under pairMu, so concurrent updates reach the relay in order.
func (o *relayOut) updatePairingWindow(ctx context.Context) {
	o.pairMu.Lock()
	defer o.pairMu.Unlock()
	var until int64
	if t := o.n.rem.links.Until(); !t.IsZero() {
		until = t.Unix()
	}
	if o.n.pk != nil && o.n.pk.Len() > 0 {
		// a registered passkey can approve a device any time
		if t := o.n.now().Add(passkeyWindow).Unix(); t > until {
			until = t
		}
	}
	if o.n.shares != nil {
		if t := o.n.shares.pairingUntil(o.n.now()); t > until {
			until = t
		}
	}
	o.tellPairingWindowLocked(ctx, until)
}

// pair decides on a pairing-mode C2 from source addr: the device's key,
// name and key storage first, so a malformed C2 does not burn the secret,
// then the proof of a live link secret, which it uses up. The device joins
// the roster with the default grants, as a device paired over the tailnet.
func (o *relayOut) pair(h2 []byte, p *e2e.Pairing, addr string) error {
	r := o.n.rem
	pub, err := identity.DecodePublic(p.Pub)
	if err != nil || identity.WeakKey(pub) {
		return errors.New(errPairingRefusal)
	}
	if p.KeyStorage != capability.KeyNonExportable && p.KeyStorage != capability.KeyExportable {
		return errors.New(errPairingRefusal)
	}
	if strings.HasPrefix(p.Proof, identity.ShareProofPrefix) {
		return o.n.joinShare(h2, p, addr)
	}
	name, ok := deviceName(p.Name)
	if !ok {
		return errors.New(errPairingRefusal)
	}
	if strings.HasPrefix(p.Proof, passkey.ProofPrefix) {
		if err := o.pairWithPasskey(p, addr); err != nil {
			return err
		}
		if d := r.roster.Get(identity.DeviceID(pub)); d != nil {
			return nil // already paired: the same approval reached this node again
		}
		if o.n.acct.revokedInRoster(identity.DeviceID(pub)) {
			// revoked account-wide: only a pairing the owner makes here brings it back
			o.n.log.Warn("pairing refused: the device is revoked in the account roster", "device", identity.DeviceID(pub))
			return errors.New(errPairingRefusal)
		}
	} else {
		if r.links.Redeem(h2, pub, p.Proof) != nil {
			return errors.New(errPairingRefusal)
		}
		// telling the relay may take relaySendTimeout: not inside the handshake
		go o.updatePairingWindow(o.n.ctx)
	}
	var dev *capability.Device
	if strings.HasPrefix(p.Proof, passkey.ProofPrefix) {
		// a page the relay serves could have asked for this approval
		dev, err = r.roster.AddStored(name, pub, capability.DefaultSet(), p.KeyStorage, o.n.now())
	} else {
		kind := ""
		if p.KeyStorage == capability.KeyNonExportable {
			kind = capability.KindPhone
		}
		dev, err = r.roster.AddPaired(name, pub, p.KeyStorage, kind, o.n.now())
	}
	if err != nil {
		o.n.log.Error("pairing: roster not saved", "err", err.Error())
		return errors.New(errPairingNotSaved)
	}
	o.n.log.Info("device paired", "device", dev.ID, "entry", entryRelay, "source", addr, "key_storage", dev.KeyStorage)
	r.paired.add(pairedDevice{ID: dev.ID, Name: dev.Name, KeyStorage: dev.KeyStorage, Entry: entryRelay, At: dev.PairedAt})
	if strings.HasPrefix(p.Proof, passkey.ProofPrefix) {
		o.n.notifyPasskeyPaired(dev.ID) // the roster gets it after tether devices inherit
	} else {
		o.n.acct.publishDevice(dev)
	}
	return nil
}

// pairWait waits for a device to pair, with a link or the code: the first
// one that paired at or after args.after (unix milliseconds; pair.issue's
// issued_at), for at most timeout_ms (default and most: 5 minutes). Which
// link or code it used is not told: one owner pairs one device at a time.
func (n *Node) pairWait(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		After     int64 `json:"after"`
		TimeoutMS int64 `json:"timeout_ms"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if a.After < 0 || a.TimeoutMS < 0 || a.TimeoutMS > maxPairWait.Milliseconds() {
		return nil, protocol.NewError(protocol.CodeBadRequest, "after must be 0 or more, timeout_ms from 0 to %d", maxPairWait.Milliseconds())
	}
	wait := maxPairWait
	if a.TimeoutMS > 0 {
		wait = time.Duration(a.TimeoutMS) * time.Millisecond
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		d, wake := n.rem.paired.since(time.UnixMilli(a.After))
		if d != nil {
			return map[string]any{"device": d.ID, "name": d.Name, "key_storage": d.KeyStorage, "entry": d.Entry, "paired_at": d.At.UnixMilli()}, nil
		}
		select {
		case <-wake:
		case <-timer.C:
			return nil, protocol.NewError(protocol.CodeUnavailable, "no device paired within %s", wait)
		case <-ctx.Done():
			return nil, protocol.NewError(protocol.CodeUnavailable, "stopped waiting")
		}
	}
}
