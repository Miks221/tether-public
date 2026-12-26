package node

// Passkeys that approve new devices over the relay (internal/passkey). A
// device that holds passkey.register (not granted by default: whoever can
// register a passkey can pair devices for as long as it stays) registers a
// passkey's public key; locally `tether passkey add|list|revoke` manage
// them. While at least one is registered, the node keeps the relay's
// pairing window open, and a pairing-mode C2 whose proof is a passkey
// assertion (passkey.ProofPrefix) pairs the device with the default grants,
// like a link does. A passkey approves the device key once; revoking the
// passkey does not revoke the devices it approved (tether devices revoke).

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/e2e"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/passkey"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/webpush"
)

const (
	actionPasskeyList   = "passkey.list"
	actionPasskeyAdd    = "passkey.add"
	actionPasskeyRevoke = "passkey.revoke"
	eventDevicePaired   = "device.paired"
	// passkeyWindow is how far ahead the pairing window is told while a
	// passkey is registered; it is told again every passkeyWindowRefresh.
	passkeyWindow        = 6 * time.Hour
	passkeyWindowRefresh = time.Hour
)

func (n *Node) registerPasskeys() error {
	s, err := passkey.Open(n.cfg.PasskeysPath())
	if err != nil {
		return err
	}
	n.pk = s
	n.Handle(string(capability.PasskeyRegister), n.passkeyRegister)
	n.HandleLocal(actionPasskeyList, n.passkeyList)
	n.HandleLocal(actionPasskeyAdd, n.passkeyAdd)
	n.HandleLocal(actionPasskeyRevoke, n.passkeyRevoke)
	return nil
}

// watchPasskeyWindow keeps the relay's pairing window open while passkeys
// are registered.
func (n *Node) watchPasskeyWindow() {
	if n.relayNow() == nil {
		return
	}
	t := time.NewTicker(passkeyWindowRefresh)
	defer t.Stop()
	for {
		select {
		case <-n.ctx.Done():
			return
		case <-t.C:
			if n.pk.Len() > 0 {
				if r := n.relayNow(); r != nil {
					r.updatePairingWindow(n.ctx)
				}
			}
		}
	}
}

func (n *Node) passkeyChanged() {
	if r := n.relayNow(); r != nil {
		go r.updatePairingWindow(n.ctx)
	}
}

func (n *Node) passkeyRegister(_ context.Context, c Caller, args json.RawMessage) (any, error) {
	var a struct {
		ID   string `json:"id"`
		Key  string `json:"key"`
		Name string `json:"name"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	by := c.Device
	if !c.Remote {
		by = "local"
	}
	return n.addPasskey(passkey.Credential{ID: a.ID, Key: a.Key, Name: a.Name, Added: n.now().UnixMilli(), By: by})
}

func (n *Node) addPasskey(cred passkey.Credential) (any, error) {
	added, err := n.pk.Add(cred)
	if errors.Is(err, passkey.ErrInvalid) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "%v", err)
	}
	if err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "%v", err)
	}
	if added {
		n.log.Info("passkey registered", "passkey", logPasskey(cred.ID), "by", cred.By)
		n.passkeyChanged()
	}
	return map[string]any{"registered": true, "already": !added}, nil
}

func (n *Node) passkeyList(_ context.Context, _ Caller, _ json.RawMessage) (any, error) {
	list := n.pk.List()
	out := make([]map[string]any, 0, len(list))
	for _, c := range list {
		out = append(out, map[string]any{"id": c.ID, "name": c.Name, "added": c.Added, "by": c.By, "line": c.Line()})
	}
	return out, nil
}

func (n *Node) passkeyAdd(_ context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		Line string `json:"line"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	cred, err := passkey.ParseLine(a.Line)
	if err != nil {
		return nil, protocol.NewError(protocol.CodeBadRequest, "%v", err)
	}
	cred.Added, cred.By = n.now().UnixMilli(), "local"
	return n.addPasskey(cred)
}

func (n *Node) passkeyRevoke(_ context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		ID string `json:"id"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	ok, err := n.pk.Remove(a.ID)
	if err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "%v", err)
	}
	if !ok {
		return nil, protocol.NewError(protocol.CodeBadRequest, "no passkey %s", a.ID)
	}
	n.log.Info("passkey revoked", "passkey", logPasskey(a.ID))
	n.passkeyChanged()
	return map[string]bool{"revoked": true}, nil
}

// logPasskey is the start of a credential id: enough to tell them apart.
func logPasskey(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// pairWithPasskey is relayOut.pair for a C2 whose proof is a passkey
// assertion: the assertion must be a registered passkey's, for this relay
// host, over the device's key.
func (o *relayOut) pairWithPasskey(p *e2e.Pairing, addr string) error {
	pub, err := identity.DecodePublic(p.Pub)
	if err != nil {
		return errors.New(errPairingRefusal)
	}
	a, err := passkey.ParseProof(p.Proof)
	if err != nil {
		return errors.New(errPairingRefusal)
	}
	cred, err := o.n.pk.Verify(a, pub, o.host, o.n.now())
	if err != nil {
		o.n.log.Warn("passkey pairing refused", "source", addr, "reason", passkeyReason(err))
		return errors.New(errPairingRefusal)
	}
	o.n.log.Info("passkey approved a device", "passkey", logPasskey(cred.ID), "device", identity.DeviceID(pub))
	return nil
}

// notifyPasskeyPaired tells the devices already paired that a passkey just
// paired a new one: an event every page shows, and a push (no names).
func (n *Node) notifyPasskeyPaired(device string) {
	n.EmitData(eventDevicePaired, "", map[string]string{"device": device, "by": "passkey"})
	if n.cf != nil && n.cf.sender() != nil {
		select {
		case n.cf.queue <- webpush.Message{Type: "paired", ID: "pair:" + device, Pending: n.cf.store.Pending()}:
		default:
		}
	}
}

func passkeyReason(err error) string {
	if errors.Is(err, passkey.ErrUnknown) {
		return "unknown-passkey"
	}
	return "invalid-assertion"
}
