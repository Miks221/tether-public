package node

// Read-only notices (internal/notice). A program on this computer submits
// one through the loopback entry (notice.submit, local only). Paired devices
// list and read them. Every add, read or deletion is broadcast as
// notice.changed, which carries no title or body. A newly added notice is
// pushed to subscribed devices that may read notices and have not muted
// them. Logs name ids, sources, states and devices, never a title or a body.

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/notice"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/webpush"
)

const (
	actionNoticeSubmit = "notice.submit"
	eventNoticeChanged = "notice.changed"
	// maxNoticeArgs leaves room for JSON escaping around a 40 KiB body; the
	// store enforces the body and title limits themselves.
	maxNoticeArgs = 256 << 10
)

func (n *Node) registerNotice() error {
	store, err := notice.Open(n.cfg.NoticesPath(), n.now)
	if err != nil {
		return err
	}
	if store.SetAside != "" {
		n.log.Warn("notice store unreadable; set aside and started empty", "path", store.SetAside)
	}
	n.notices = store
	store.OnChange = n.noticeChanged
	store.Sweep()
	n.HandleLocal(actionNoticeSubmit, n.noticeSubmit)
	n.Handle(string(capability.NoticeList), n.noticeList)
	n.Handle(string(capability.NoticeRead), n.noticeRead)
	return nil
}

func noticeError(err error) error {
	switch {
	case errors.Is(err, notice.ErrNotFound), errors.Is(err, notice.ErrInvalid):
		return protocol.NewError(protocol.CodeBadRequest, "%v", err)
	default:
		return protocol.NewError(protocol.CodeUnavailable, "the notice store failed: %v", err)
	}
}

func (n *Node) noticeSubmit(_ context.Context, _ Caller, args json.RawMessage) (any, error) {
	if len(args) > maxNoticeArgs {
		return nil, protocol.NewError(protocol.CodeBadRequest, "request larger than %d bytes", maxNoticeArgs)
	}
	var in notice.Input
	if err := decodeArgs(args, &in); err != nil {
		return nil, err
	}
	// Host and Conversation are not part of this call. A program on this
	// computer cannot point a notice at a conversation; only the node does.
	in.Host, in.Conversation = "", ""
	nt, created, err := n.notices.Submit(in)
	if err != nil {
		if errors.Is(err, notice.ErrInvalid) {
			n.log.Info("notice refused", "reason", "invalid")
		}
		return nil, noticeError(err)
	}
	return map[string]any{"id": nt.ID, "created": created}, nil
}

// noticeItem is a list row. The body is never on it; the title is only for
// a caller that may read notices.
type noticeItem struct {
	ID      string `json:"id"`
	Source  string `json:"source"`
	State   string `json:"state"`
	Created int64  `json:"created"`
	Expires int64  `json:"expires"`
	Title   string `json:"title,omitempty"`
}

func (n *Node) noticeList(_ context.Context, c Caller, _ json.RawMessage) (any, error) {
	read := !c.Remote || n.deviceHas(c.Device, capability.NoticeRead)
	list := n.notices.List()
	out := make([]noticeItem, 0, len(list))
	unread := 0
	for _, nt := range list {
		if nt.State == notice.Unread {
			unread++
		}
		it := noticeItem{ID: nt.ID, Source: nt.Source, State: nt.State, Created: nt.Created, Expires: nt.Expires}
		if read {
			it.Title = nt.Title
		}
		out = append(out, it)
	}
	return map[string]any{"notices": out, "unread": unread}, nil
}

func (n *Node) noticeRead(_ context.Context, c Caller, args json.RawMessage) (any, error) {
	var a struct {
		ID string `json:"id"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	nt, changed, err := n.notices.Read(a.ID)
	if err != nil {
		return nil, noticeError(err)
	}
	if changed {
		device := c.Device
		if !c.Remote {
			device = "local"
		}
		n.log.Info("notice read", "id", nt.ID, "source", nt.Source, "state", notice.Read, "device", device)
	}
	return nt, nil
}

// noticePush is the push for a notice just added. The id is the notification
// tag. pc and nd name this computer, the same way a conversation push does.
func (n *Node) noticePush(nt notice.Notice) webpush.Message {
	return webpush.Message{
		Type:     webpush.KindNotice,
		ID:       nt.ID,
		Title:    clipTitle(nt.Title),
		Source:   nt.Source,
		Computer: n.cfg.Relay.DisplayName(),
		Node:     n.rem.id.ID(),
	}
}

// noticeChanged broadcasts a content-free change. Only an added notice is
// queued for push; a read or a deletion is not.
func (n *Node) noticeChanged(ch notice.Change) {
	nt := ch.Notice
	n.EmitData(eventNoticeChanged, "", map[string]any{
		"id": nt.ID, "source": nt.Source, "state": ch.State, "unread": ch.Unread,
	})
	switch ch.State {
	case notice.Unread:
		n.log.Info("notice submitted", "id", nt.ID, "source", nt.Source, "state", notice.Unread, "device", "local")
	case notice.Gone:
		n.log.Info("notice gone", "id", nt.ID, "source", nt.Source, "state", notice.Gone)
		return
	default:
		return
	}
	msg := n.noticePush(nt)
	if n.cf.sender() == nil {
		if n.cfg.Push.Enabled {
			n.noteNoPush("no VAPID", msg.Type, msg.ID, 0, 0, false)
		}
		return
	}
	select {
	case n.cf.queue <- msg:
	default:
		n.log.Warn("push queue full; change not pushed", "id", nt.ID)
	}
}
