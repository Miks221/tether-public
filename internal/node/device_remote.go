package node

import (
	"context"
	"encoding/json"
	"sort"
	"strings"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/protocol"
)

// remoteDevice is one row of device.list. It carries no key and no grants.
type remoteDevice struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Short    string `json:"short,omitempty"`
	Kind     string `json:"kind"`
	Source   string `json:"source"`
	Added    int64  `json:"added"`
	LastSeen int64  `json:"last_seen,omitempty"`
	Self     bool   `json:"self,omitempty"`
}

func (n *Node) registerDeviceRemote() {
	n.Handle(string(capability.DeviceList), n.deviceList)
	n.Handle(string(capability.DeviceUnpair), n.deviceUnpair)
	n.Handle(string(capability.DeviceRename), n.deviceRename)
	n.Handle(string(capability.DeviceRevoke), n.deviceRevokeRemote)
}

func (n *Node) deviceList(_ context.Context, c Caller, _ json.RawMessage) (any, error) {
	list, err := n.rem.roster.Devices()
	if err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "every remote request is refused until the roster can be read")
	}
	shorts := n.deviceShorts(list)
	out := make([]remoteDevice, 0, len(list))
	for _, d := range list {
		row := remoteDevice{
			ID: d.ID, Name: d.Name, Short: shorts[d.ID], Kind: deviceKind(d), Source: deviceSource(d),
			Added: d.PairedAt.UnixMilli(), Self: d.ID == c.Device && c.Device != "",
		}
		if at, ok := n.lastSeen(d.ID); ok {
			row.LastSeen = at.UnixMilli()
		}
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// deviceShorts is the one place a node derives short numbers. The set is
// the local roster plus live account-roster devices. Clients use the
// returned short and do not recompute it.
func (n *Node) deviceShorts(local []*capability.Device) map[string]string {
	ids := make([]string, 0, len(local)+8)
	for _, d := range local {
		if d != nil {
			ids = append(ids, d.ID)
		}
	}
	if n.acct != nil {
		ids = append(ids, n.acct.knownDeviceIDs()...)
	}
	return identity.ShortIDs(ids)
}

// deviceRename changes the caller's own name. There is no id argument: a
// device cannot rename another. An empty name is refused (it is not
// replaced with a default). The log records the device id and not the note.
func (n *Node) deviceRename(_ context.Context, c Caller, args json.RawMessage) (any, error) {
	if !deviceIDPattern.MatchString(c.Device) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "only a paired device can rename itself")
	}
	var a struct {
		Name string `json:"name"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if strings.TrimSpace(a.Name) == "" {
		return nil, protocol.NewError(protocol.CodeBadRequest, "name must be 1 to 64 characters without control characters")
	}
	name, ok := deviceName(a.Name)
	if !ok {
		return nil, protocol.NewError(protocol.CodeBadRequest, "name must be 1 to 64 characters without control characters")
	}
	prev := n.rem.roster.Get(c.Device)
	if prev == nil {
		return nil, protocol.NewError(protocol.CodeBadRequest, "%s is not in the roster", c.Device)
	}
	if prev.Name == name {
		return n.renameReply(prev), nil
	}
	dev, err := n.rem.roster.Rename(c.Device, name)
	if err := rosterError(n, "device rename failed", c.Device, err); err != nil {
		return nil, err
	}
	n.log.Info("device renamed", "device", logDevice(c.Device))
	if dev.Inherit && n.acct != nil {
		n.acct.publishDevice(dev)
	}
	return n.renameReply(dev), nil
}

func (n *Node) renameReply(dev *capability.Device) map[string]any {
	out := map[string]any{"id": dev.ID, "name": dev.Name}
	if list, err := n.rem.roster.Devices(); err == nil {
		if s := n.deviceShorts(list)[dev.ID]; s != "" {
			out["short"] = s
		}
	}
	return out
}

func deviceKind(d *capability.Device) string {
	switch d.Kind {
	case capability.KindPhone, "browser":
		return "phone"
	case capability.KindCLI:
		return "cli"
	}
	switch d.KeyStorage {
	case capability.KeyNonExportable:
		return "phone"
	case capability.KeyExportable, "":
		return "cli"
	default:
		return "other"
	}
}

func deviceSource(d *capability.Device) string {
	switch {
	case d.Source == capability.SourceAccount:
		return "account"
	case d.KeyStorage == capability.KeyNonExportable && !d.Inherit:
		return "passkey"
	case d.KeyStorage == capability.KeyNonExportable && d.Inherit:
		return "link"
	default:
		return "pair"
	}
}

// deviceUnpair revokes the caller only, including the account roster when
// this computer shares one. The session is closed after the answer is written.
func (n *Node) deviceUnpair(ctx context.Context, c Caller, _ json.RawMessage) (any, error) {
	if c.Device == "" {
		return nil, protocol.NewError(protocol.CodeBadRequest, "id must be a device id (dev_ and 24 characters)")
	}
	// this computer only: the page forgets this computer and keeps the others of the account pool
	raw, _ := json.Marshal(map[string]any{"id": c.Device, "here": true})
	return n.devicesRevoke(ctx, c, raw)
}

// deviceRevokeRemote removes another device. The caller cannot remove itself.
func (n *Node) deviceRevokeRemote(ctx context.Context, c Caller, args json.RawMessage) (any, error) {
	var a struct {
		ID string `json:"id"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if a.ID == c.Device {
		return nil, protocol.NewError(protocol.CodeBadRequest, "a device cannot revoke itself")
	}
	raw, _ := json.Marshal(map[string]any{"id": a.ID, "here": false})
	return n.devicesRevoke(ctx, c, raw)
}
