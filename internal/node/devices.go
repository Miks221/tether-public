package node

// Device management for `tether devices` and the account grants for
// `tether grants`. The roster is what the tailnet entry trusts, so every
// action here is local-only: a device can never list, revoke or grant
// devices, its own entry included.

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/protocol"
)

const (
	actionDevicesList    = "devices.list"
	actionDevicesRevoke  = "devices.revoke"
	actionDevicesGrant   = "devices.grant"
	actionDevicesInherit = "devices.inherit"
	actionGrantsGet      = "grants.get"
	actionGrantsSet      = "grants.set"
)

func (n *Node) registerDevices() {
	n.HandleLocal(actionDevicesList, n.devicesList)
	n.HandleLocal(actionDevicesRevoke, n.devicesRevoke)
	n.HandleLocal(actionDevicesGrant, n.devicesGrant)
	n.HandleLocal(actionDevicesInherit, n.devicesInherit)
	n.HandleLocal(actionGrantsGet, n.grantsGet)
	n.HandleLocal(actionGrantsSet, n.grantsSet)
}

// devicesGrant adds and removes grants of one device in devices.json. The
// device's next request is checked against the new set.
func (n *Node) devicesGrant(_ context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		ID     string              `json:"id"`
		Add    []capability.Action `json:"add"`
		Remove []capability.Action `json:"remove"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if !deviceIDPattern.MatchString(a.ID) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "id must be a device id (dev_ and 24 characters)")
	}
	if len(a.Add)+len(a.Remove) == 0 {
		return nil, protocol.NewError(protocol.CodeBadRequest, "name at least one action to add or remove")
	}
	if n.plugins != nil {
		n.plugins.Refresh()
	}
	d, err := n.rem.roster.SetGrants(a.ID, a.Add, a.Remove)
	if err := rosterError(n, "device grant failed", a.ID, err); err != nil {
		return nil, err
	}
	n.log.Info("device grants changed", "device", a.ID, "added", len(a.Add), "removed", len(a.Remove), "every_action", d.Has(capability.Any))
	return deviceGrants(d), nil
}

// devicesInherit puts one device on the account grants (Roster.Inherit).
func (n *Node) devicesInherit(_ context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		ID string `json:"id"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if !deviceIDPattern.MatchString(a.ID) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "id must be a device id (dev_ and 24 characters)")
	}
	d, err := n.rem.roster.Inherit(a.ID)
	if err := rosterError(n, "device inherit failed", a.ID, err); err != nil {
		return nil, err
	}
	n.log.Info("device inherits account grants", "device", a.ID, "own", len(d.Grants))
	n.acct.publishDevice(d)
	return deviceGrants(d), nil
}

func deviceGrants(d *capability.Device) map[string]any {
	return map[string]any{"id": d.ID, "grants": d.Grants, "inherit": d.Inherit, "denied": d.Denied}
}

func rosterError(n *Node, msg, id string, err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, capability.ErrUnknownAction):
		return protocol.NewError(protocol.CodeBadRequest, "%v (see tether capabilities)", err)
	case errors.Is(err, capability.ErrDeviceOnly):
		return protocol.NewError(protocol.CodeBadRequest, "%v: use tether devices grant", err)
	case errors.Is(err, capability.ErrNoDevice):
		return protocol.NewError(protocol.CodeBadRequest, "%s is not in the roster", id)
	}
	n.log.Error(msg, "device", id, "err", err.Error())
	return protocol.NewError(protocol.CodeUnavailable, "the roster was not changed: %v", err)
}

// accountInfo is the grants.get and grants.set reply.
type accountInfo struct {
	Grants []capability.Action `json:"grants"`
	Except []capability.Action `json:"except"`
	// DeviceOnly are the actions the account grants never cover.
	DeviceOnly []capability.Action `json:"device_only"`
}

func accountReply(g capability.AccountGrants) accountInfo {
	out := accountInfo{Grants: g.Grants, Except: g.Except, DeviceOnly: capability.DeviceOnly}
	if out.Grants == nil {
		out.Grants = []capability.Action{}
	}
	if out.Except == nil {
		out.Except = []capability.Action{}
	}
	return out
}

// grantsGet returns the account grants every inheriting device holds.
func (n *Node) grantsGet(context.Context, Caller, json.RawMessage) (any, error) {
	g, err := n.rem.roster.Account()
	if err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "every remote request is refused until the grants can be read: %v", err)
	}
	return accountReply(g), nil
}

// grantsSet adds and removes account grants; every inheriting device's
// next request is checked against them.
func (n *Node) grantsSet(_ context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		Add    []capability.Action `json:"add"`
		Remove []capability.Action `json:"remove"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if len(a.Add)+len(a.Remove) == 0 {
		return nil, protocol.NewError(protocol.CodeBadRequest, "name at least one action to add or remove")
	}
	if n.plugins != nil {
		n.plugins.Refresh()
	}
	g, err := n.rem.roster.SetAccount(a.Add, a.Remove)
	if err := rosterError(n, "account grants change failed", "", err); err != nil {
		return nil, err
	}
	n.log.Info("account grants changed", "added", len(a.Add), "removed", len(a.Remove), "except", len(g.Except))
	return accountReply(g), nil
}

// deviceInfo is one devices.list entry.
type deviceInfo struct {
	ID       string              `json:"id"`
	Name     string              `json:"name"`
	Short    string              `json:"short,omitempty"`
	PairedAt int64               `json:"paired_at"` // unix milliseconds
	Grants   []capability.Action `json:"grants"`
	// Inherit: the device also holds the account grants, less Denied.
	Inherit bool                `json:"inherit"`
	Denied  []capability.Action `json:"denied,omitempty"`
	// KeyStorage is how the device keeps its key; a device paired over
	// the tailnet never said, and counts as exportable (D9).
	KeyStorage string `json:"key_storage"`
	// Source is "account" for a device taken from the account roster.
	Source string `json:"source,omitempty"`
}

// devicesList returns the roster as devices.json holds it now.
func (n *Node) devicesList(context.Context, Caller, json.RawMessage) (any, error) {
	list, err := n.rem.roster.Devices()
	if err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "every remote request is refused until the roster can be read: %v", err)
	}
	shorts := n.deviceShorts(list)
	out := make([]deviceInfo, 0, len(list))
	for _, d := range list {
		grants := append([]capability.Action{}, d.Grants...)
		storage := d.KeyStorage
		if storage == "" {
			storage = capability.KeyExportable
		}
		out = append(out, deviceInfo{ID: d.ID, Name: d.Name, Short: shorts[d.ID], PairedAt: d.PairedAt.UnixMilli(), Grants: grants,
			Inherit: d.Inherit, Denied: append([]capability.Action(nil), d.Denied...), KeyStorage: storage, Source: d.Source})
	}
	return out, nil
}

// devicesRevoke removes a device from devices.json. Its next request is
// refused; a connection it holds is closed at its next event or ping. On a
// computer of an account pool the revocation goes into the account roster
// too, so every computer drops it, unless here is set: then this computer
// alone drops it and the roster no longer adds it back here.
func (n *Node) devicesRevoke(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		ID   string `json:"id"`
		Here bool   `json:"here"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if !deviceIDPattern.MatchString(a.ID) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "id must be a device id (dev_ and 24 characters)")
	}
	// before the device goes here, so a sync in between neither adds it
	// back nor publishes it
	n.acct.cancelPublish(a.ID)
	skipped := false
	if a.Here && n.acct.inPool() {
		added, err := n.acct.skip(a.ID)
		if err != nil {
			n.log.Error("account roster skip list not saved", "err", err.Error())
			return nil, protocol.NewError(protocol.CodeUnavailable, "not revoked: the account roster skip list was not saved: %v", err)
		}
		skipped = added
	}
	local := true
	switch err := n.rem.roster.Revoke(a.ID); {
	case errors.Is(err, capability.ErrNoDevice):
		local = false
		if skipped {
			n.acct.unskip(a.ID) // nothing was revoked here
		}
	case err != nil:
		n.log.Error("device revoke failed", "device", a.ID, "err", err.Error())
		return nil, protocol.NewError(protocol.CodeUnavailable, "the roster was not changed: %v", err)
	}
	if local {
		n.pushForget(a.ID)
		n.log.Info("device revoked", "device", a.ID, "here_only", a.Here)
	}
	if a.Here {
		if !local {
			return nil, protocol.NewError(protocol.CodeBadRequest, "%s is not in the roster", a.ID)
		}
		return map[string]bool{"revoked": true, "account": false}, nil
	}
	known := local
	if !known && n.acct.inPool() {
		v := n.acct.view()
		if !v.have {
			known = true // not synced yet: let the roster say
		} else if s, ok := v.doc.DeviceState(a.ID, v.trusted); ok && !s.Revoked {
			known = true
		}
	}
	if !known {
		return nil, protocol.NewError(protocol.CodeBadRequest, "%s is not in the roster", a.ID)
	}
	account, online, others, err := n.revokeEverywhere(ctx, a.ID)
	if err != nil {
		n.log.Error("device not revoked in the account roster", "device", a.ID, "err", rosterErr(err))
		return nil, protocol.NewError(protocol.CodeUnavailable, "revoked on this computer only; the account roster was not changed: %s", rosterErr(err))
	}
	if !account && !local {
		return nil, protocol.NewError(protocol.CodeBadRequest, "%s is not in the roster", a.ID)
	}
	if account {
		n.log.Info("device revoked in the account roster", "device", a.ID, "online", online)
	}
	return map[string]any{"revoked": true, "account": account, "online": online, "others": others}, nil
}
