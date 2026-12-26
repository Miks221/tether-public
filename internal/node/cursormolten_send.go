package node

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/molten"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc"
	"github.com/Miks221/tether-public/internal/cursor/moltendb"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/queue"
	"github.com/Miks221/tether-public/internal/webpush"
)

const hostCursorMolten = "cursor-molten"

const (
	// moltenReadingFresh: a list older than this is not a positive idle reading.
	moltenReadingFresh = 5 * time.Second
	// moltenConfirmFor: a send whose answer does not already show the turn
	// waits this long for the list to show it. Past that it is unconfirmed
	// and is not sent again.
	moltenConfirmFor  = 10 * time.Second
	moltenConfirmTick = 200 * time.Millisecond
)

// moltenNewMessageID is the id of one SendMessage. The daemon does not
// dedupe on it, so a send that may have arrived is not repeated with the
// same id; tests pin it to show a second send is a new turn.
var moltenNewMessageID = uuid4

var (
	errMoltenNotFound      = errors.New("molten session not found")
	errMoltenUnconfirmed   = errors.New("molten send unconfirmed")
	errMoltenSteerDeclined = errors.New("molten steer declined")
	// errMoltenSteerHeld means the daemon accepted the text but did not
	// insert it. The tether copy must not be sent again.
	errMoltenSteerHeld = errors.New("molten steer held")
	// errMoltenGuestSteer: a share guest never steers. The message is queued.
	errMoltenGuestSteer = errors.New("molten guest does not steer")
)

// moltenConvTitle is the title from the Molten library when the old library
// does not list conv. ok is false when there is no Molten library to ask.
// A library that cannot be read counts as the owner's, with no title.
func (n *Node) moltenConvTitle(ctx context.Context, conv string) (title string, own, ok bool) {
	r := n.moltenReader()
	if r == nil {
		return "", false, false
	}
	rows, err := r.List(ctx, moltendb.ListOptions{Only: []string{conv}, Limit: 1})
	if err != nil {
		return "", true, true
	}
	for _, c := range rows {
		if c.ID == conv {
			return c.Title, true, true
		}
	}
	return "", false, true
}

func (n *Node) registerMoltenSend() {
	n.Handle(string(capability.CursorInterrupt), n.cursorInterrupt)
	n.Handle(string(capability.CursorInteractionRespond), n.cursorRespond)
}

// moltenFielded: a queued item Molten cannot send. A model, an effort and
// Fast go out on the message. Pictures do not: the whole queue stays as
// it is and is held.
func moltenFielded(it queue.Item) bool {
	return len(it.Attachments) > 0
}

// moltenCatalogFor is how long a ListModels answer is reused.
const moltenCatalogFor = 30 * time.Second

// moltenChoice is the model a later send uses when the sender does not name one.
type moltenChoice struct {
	model, effort string
	fast          *bool
}

func cloneFast(v *bool) *bool {
	if v == nil {
		return nil
	}
	b := *v
	return &b
}

func (n *Node) moltenStickyGet(conv string) (moltenChoice, bool) {
	c := &n.mx.ctl
	c.mu.Lock()
	defer c.mu.Unlock()
	ch, ok := c.choices[conv]
	if !ok {
		return moltenChoice{}, false
	}
	ch.fast = cloneFast(ch.fast)
	return ch, true
}

func (n *Node) moltenStickySet(conv, model, effort string, fast *bool) {
	c := &n.mx.ctl
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.choices == nil {
		c.choices = map[string]moltenChoice{}
	}
	if _, exists := c.choices[conv]; !exists && len(c.choices) >= maxHostMarks {
		for k := range c.choices {
			delete(c.choices, k)
			break
		}
	}
	c.choices[conv] = moltenChoice{model: model, effort: effort, fast: cloneFast(fast)}
}

func (n *Node) moltenStickyClear(conv string) {
	c := &n.mx.ctl
	c.mu.Lock()
	delete(c.choices, conv)
	c.mu.Unlock()
}

// moltenCatalog is the daemon's model list, reused for a short while.
func (n *Node) moltenCatalog(ctx context.Context, cl *rpc.Client, b *adapters.Bundle) ([]moltenModel, error) {
	c := &n.mx.ctl
	c.mu.Lock()
	if c.catalog != nil && !c.catalogAt.IsZero() && n.now().Sub(c.catalogAt) < moltenCatalogFor {
		cat := c.catalog
		c.mu.Unlock()
		return cat, nil
	}
	c.mu.Unlock()
	var ans map[string]json.RawMessage
	if err := cl.Call(ctx, rpc.ListModels(), map[string]any{}, &ans); err != nil {
		return nil, err
	}
	cat, _, err := moltenReadCatalog(b, ans)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.catalog = cat
	c.catalogAt = n.now()
	c.mu.Unlock()
	return cat, nil
}

func (n *Node) moltenListError(err error) error {
	classified := n.classifySend(err)
	if errors.Is(classified, errHostUncertain) {
		return protocol.NewError(protocol.CodeUnavailable, "send: the daemon did not answer and the message was not sent")
	}
	return protocol.NewError(protocol.CodeUnavailable, "send: Molten did not list models; nothing was sent")
}

// moltenCheckChoice resolves a named model against the catalog. Nothing is sent.
func (n *Node) moltenCheckChoice(ctx context.Context, model, effort string, fast *bool) error {
	b, _ := n.moltenBundle()
	if b == nil || !moltenModelFields(b.Models) {
		return protocol.NewError(protocol.CodeUnsupported, "send: this Cursor cannot run a Molten chat on a chosen model; nothing was sent")
	}
	cl, why := n.moltenClient()
	if cl == nil {
		return moltenWriteError(string(why))
	}
	cat, err := n.moltenCatalog(ctx, cl, b)
	if err != nil {
		return n.moltenListError(err)
	}
	_, err = moltenRequested(b, model, effort, fast, cat, "send")
	return err
}

// prepareMoltenChoice is the model a fresh send carries. An empty choice
// repeats the conversation's last one. "default" is the daemon's own model
// and clears that memory. A choice the catalog does not offer is refused
// and the memory stays as it was.
func (n *Node) prepareMoltenChoice(ctx context.Context, conv, model, effort string, fast *bool) (string, string, *bool, error) {
	if model == "default" {
		if effort != "" || fast != nil {
			return "", "", nil, protocol.NewError(protocol.CodeBadRequest, "send: Auto does not take an effort or Fast; nothing was sent")
		}
		n.moltenStickyClear(conv)
		return "", "", nil, nil
	}
	if model == "" && effort == "" && fast == nil {
		ch, ok := n.moltenStickyGet(conv)
		if !ok {
			return "", "", nil, nil
		}
		return ch.model, ch.effort, ch.fast, nil
	}
	if model == "" {
		ch, ok := n.moltenStickyGet(conv)
		if !ok || ch.model == "" {
			return "", "", nil, protocol.NewError(protocol.CodeBadRequest, "send: name a model to set an effort; nothing was sent")
		}
		model = ch.model
	}
	if err := n.moltenCheckChoice(ctx, model, effort, fast); err != nil {
		return "", "", nil, err
	}
	n.moltenStickySet(conv, model, effort, fast)
	return model, effort, cloneFast(fast), nil
}

// moltenSelect records the model a Molten conversation will send with.
// The daemon has no call that sets it on the session itself.
func (n *Node) moltenSelect(ctx context.Context, conv, model, effort string, fast *bool) (any, error) {
	model, effort, fast, err := n.prepareMoltenChoice(ctx, conv, model, effort, fast)
	if err != nil {
		return nil, err
	}
	if model == "" {
		model = "default"
	}
	return map[string]any{"conversation": conv, "model_id": model, "max_mode": false}, nil
}

func moltenWriteError(why string) error {
	if why == "" {
		why = string(molten.ReasonSurface)
	}
	return protocol.NewError(protocol.CodeUnavailable, "Molten is not taking writes (%s)", why)
}

func (n *Node) moltenSendError(err error) error {
	switch {
	case errors.Is(err, errHostUncertain):
		return protocol.NewError(protocol.CodeUnavailable, "send: the daemon did not answer and the message may have gone out; it was not sent again")
	case errors.Is(err, errMoltenUnconfirmed):
		return protocol.NewError(protocol.CodeUnavailable, "failed: unconfirmed")
	case errors.Is(err, errMoltenNotFound):
		return protocol.NewError(protocol.CodeBadRequest, "not_found")
	default:
		if why := rpc.Reason(err); why != "" {
			return moltenWriteError(why)
		}
		return protocol.NewError(protocol.CodeUnavailable, "send: Molten did not take the message")
	}
}

// moltenSendRoute handles conversation.send when the conversation is
// Molten's. Glass conversations are left to the bridge. An idle session
// with an empty queue is sent now. So is a session that stays running only
// because background subagents outlived the parent turn: there is no turn
// to stop or to steer into, and Cursor starts a new one. Anything else
// waits on Cursor when requested by a queue-aware client, or on tether
// when the client cannot see desktop rows or local entries must go first.
// A queued item sent now (taken) skips the queue when the session can take
// it and stops the running turn otherwise. steer inserts into the running
// turn; with no turn it sends the item the same way. A new message while a
// turn streams follows Cursor's queueMessageDefaultBehavior.
func (n *Node) moltenSendRoute(ctx context.Context, caller Caller, conv, text, model, effort string, fast *bool, attachments []string, taken *queue.Item, source, share string, steer, native bool) (bool, any, error) {
	route, why := n.moltenRoute(ctx, conv)
	switch route {
	case routeGlass:
		return false, nil, nil
	case routeReadOnly:
		n.restoreTaken(conv, taken)
		return true, nil, moltenWriteError(why)
	}
	if err := n.moltenFollowupsRefusal(conv); err != nil {
		n.restoreTaken(conv, taken)
		return true, nil, err
	}
	if len(attachments) > 0 || taken != nil && len(taken.Attachments) > 0 {
		n.restoreTaken(conv, taken)
		return true, nil, protocol.NewError(protocol.CodeUnsupported, "send: Molten does not take pictures; nothing was sent")
	}
	var err error
	if taken == nil {
		model, effort, fast, err = n.prepareMoltenChoice(ctx, conv, model, effort, fast)
	} else if model != "" || effort != "" || fast != nil {
		if err = n.moltenCheckChoice(ctx, model, effort, fast); err == nil {
			n.moltenStickySet(conv, model, effort, fast)
		}
	}
	if err != nil {
		n.restoreTaken(conv, taken)
		return true, nil, err
	}
	done, _, err := n.lineUp(ctx, conv)
	if err != nil {
		n.restoreTaken(conv, taken)
		return true, nil, protocol.NewError(protocol.CodeUnavailable, "send: an earlier send to this conversation has not settled")
	}
	defer done()
	sess, err := n.moltenFresh(ctx)
	if err != nil {
		n.restoreTaken(conv, taken)
		return true, nil, err
	}
	// the fresh list may name a parent the cached one did not
	if err := n.moltenFollowupsRefusal(conv); err != nil {
		n.restoreTaken(conv, taken)
		return true, nil, err
	}
	s, found := sess[conv]
	gap := moltenSubagentGap(s, found) && !n.moltenHasLive(conv)
	sessionBusy := (found && (!s.idle || s.gen || s.ask || s.queued > 0) && !gap) || n.moltenHasLive(conv)
	streaming := found && s.turn != "" && (s.gen || s.ask)
	if taken != nil && steer && streaming {
		if err := n.moltenSteerAllowed(caller); err != nil {
			n.restoreTaken(conv, taken)
			if errors.Is(err, errMoltenGuestSteer) {
				n.clientSend(conv)
				return true, moltenQueued(n.Queue.List(conv), taken.ID), nil
			}
			return true, nil, err
		}
		res, err := n.moltenSteer(ctx, conv, text, model, effort, fast, "")
		if err == nil {
			n.clientSend(conv)
			return true, res, nil
		}
		if errors.Is(err, errMoltenSteerHeld) {
			n.clientSend(conv)
			return true, map[string]any{"queued": true, "how": "stop", "fallback": "steer", "item_id": taken.ID}, nil
		}
		if moltenSteerRefused(err) {
			stopped, err := n.moltenStopAndSend(ctx, caller, conv, s, taken)
			if err != nil {
				return true, nil, err
			}
			if m, ok := stopped.(map[string]any); ok {
				m["fallback"] = "steer"
			}
			return true, stopped, nil
		}
		if !errors.Is(err, errHostUncertain) && !errors.Is(err, errMoltenUnconfirmed) {
			n.restoreTaken(conv, taken)
		}
		return true, nil, n.moltenSendError(err)
	}
	if taken == nil && streaming {
		switch n.composerQueue().Default {
		case "steer":
			if n.moltenSteerAllowed(caller) == nil {
				res, err := n.moltenSteer(ctx, conv, text, model, effort, fast, "")
				if err == nil {
					n.clientSend(conv)
					return true, res, nil
				}
				if errors.Is(err, errMoltenSteerHeld) {
					n.hostInterrupted(conv, true)
					n.noteMoltenStop(conv, s.turn, "interrupted")
					n.clientSend(conv)
					return true, map[string]any{"sent": true, "how": "stop", "fallback": "steer"}, nil
				}
				if !moltenSteerRefused(err) {
					return true, nil, n.moltenSendError(err)
				}
			}
			queued, err := n.hostEnqueue(hostCursorMolten, conv, text, model, effort, source, share, fast, nil, false)
			if err != nil {
				return true, nil, err
			}
			if m, ok := queued.(map[string]any); ok {
				m["fallback"] = "steer"
				m["how"] = "queue"
			}
			n.clientSend(conv)
			return true, queued, nil
		case "stop-and-send":
			if err := n.moltenMayInterrupt(caller); err != nil {
				return true, nil, err
			}
			res, err := n.hostEnqueue(hostCursorMolten, conv, text, model, effort, source, share, fast, nil, false)
			if err != nil {
				return true, nil, err
			}
			id, _ := res.(map[string]any)["item_id"].(string)
			it, takeErr := n.Queue.Take(conv, id)
			if takeErr != nil {
				n.clientSend(conv)
				return true, res, nil
			}
			out, err := n.moltenStopAndSend(ctx, caller, conv, s, &it)
			return true, out, err
		}
	}
	if taken != nil && sessionBusy {
		res, err := n.moltenStopAndSend(ctx, caller, conv, s, taken)
		return true, res, err
	}
	// The daemon owns the item from acceptance through cancellation or delivery.
	// Keep the old dispatcher for callers that only read tether's queue.
	if native && sessionBusy && found && (streaming || s.queued > 0) && n.Queue.Len(conv) == 0 && !n.held(conv) && !n.hq.judging(conv) {
		if b, _ := n.moltenBundle(); b != nil && b.Enums.DeliveryQueue != "" && b.List.QueuedTurns != "" && b.Send.Delivered != "" {
			res, err := n.moltenDirect(ctx, conv, text, model, effort, fast, source, nil, true)
			return true, res, err
		}
	}
	if taken == nil && (sessionBusy || n.Queue.Len(conv) > 0) {
		res, err := n.hostEnqueue(hostCursorMolten, conv, text, model, effort, source, share, fast, nil, !sessionBusy)
		if err != nil {
			return true, nil, err
		}
		n.clientSend(conv)
		return true, res, nil
	}
	res, err := n.moltenDirect(ctx, conv, text, model, effort, fast, source, taken, native)
	return true, res, err
}

// moltenSubagentGap is a session the daemon still calls running after the
// parent turn ended. Background subagents keep that status. There is no
// turn id and this session has nothing queued, so nothing can be stopped
// or steered into.
func moltenSubagentGap(s daemonSession, found bool) bool {
	return found && s.gen && !s.ask && s.turn == "" && s.queued == 0
}

// moltenQueued is the position answer for an item that was put back because
// the session was not idle.
func moltenQueued(items []queue.Item, id string) map[string]any {
	pos := len(items)
	for i, it := range items {
		if it.ID == id {
			pos = i + 1
			break
		}
	}
	return map[string]any{"queued": true, "item_id": id, "position": pos}
}

// moltenStopAndSend is send-now for a queued item while the session works.
// The item goes back to the head of the queue and the running turn is
// stopped; the end of that turn sends it. A session busy without a running
// turn (only its own queue) keeps the item first in line. Steering a message
// into the running turn is moltenSteer, not this.
// moltenMayInterrupt is the stop button's grant. A remote caller without
// cursor.conversation.interrupt does not stop the turn and does not send.
// A stop that the approval gate would hold is refused the same way.
// A local caller is the node itself.
func (n *Node) moltenMayInterrupt(c Caller) error {
	if n.shouldHold(string(capability.CursorInterrupt), nil) {
		return protocol.NewError(protocol.CodeUnauthorized, "send: stopping the running turn needs approval; nothing was sent")
	}
	if c.Remote && !n.deviceHas(c.Device, capability.CursorInterrupt) {
		return protocol.NewError(protocol.CodeUnauthorized, "send: this device cannot stop a running turn; nothing was sent")
	}
	return nil
}

// moltenSteerAllowed is moltenMayInterrupt for every steer. Send-now is an
// interrupt unless Cursor's own setting is steer, and tether cannot see
// which one the daemon applied. A share guest never steers. A refusal here
// means nothing has been sent to the daemon yet.
func (n *Node) moltenSteerAllowed(c Caller) error {
	if c.Share != "" {
		return errMoltenGuestSteer
	}
	return n.moltenMayInterrupt(c)
}

func (n *Node) moltenStopAndSend(ctx context.Context, c Caller, conv string, s daemonSession, taken *queue.Item) (any, error) {
	n.restoreTaken(conv, taken)
	if s.turn == "" || !s.gen && !s.ask {
		n.clientSend(conv)
		n.log.Info("molten send-now waits", "conversation", conv, "item", taken.ID, "reason", "no running turn to stop")
		return moltenQueued(n.Queue.List(conv), taken.ID), nil
	}
	cl, why := n.moltenClient()
	if cl == nil {
		return nil, moltenWriteError(string(why))
	}
	if err := n.moltenMayInterrupt(c); err != nil {
		return nil, err
	}
	if err := cl.Interrupt(rpc.WithSession(ctx, conv), rpc.InterruptRequest{SessionID: conv, TurnID: s.turn}); err != nil {
		if errors.Is(err, rpc.ErrTransport) {
			return nil, protocol.NewError(protocol.CodeUnavailable, "interrupt: the daemon did not answer and the stop may have gone out; it was not sent again")
		}
		return nil, protocol.NewError(protocol.CodeUnavailable, "interrupt: Molten did not take it")
	}
	n.hostInterrupted(conv, true)
	n.noteMoltenStop(conv, s.turn, "interrupted")
	n.clientSend(conv)
	n.log.Info("molten interrupt", "conversation", conv, "via", "molten-daemon", "for", "send-now", "item", taken.ID)
	res := moltenQueued(n.Queue.List(conv), taken.ID)
	res["how"] = "stop"
	return res, nil
}

// moltenSteer inserts text into the running turn. The request delivery is
// send-now. The daemon inserts it when its send-now behavior is steer and
// answers with the steered delivery; that is the only success. replace, when
// set, must be a turn the daemon already has queued for this Molten session.
// A refusal is errMoltenSteerDeclined or a daemon error. errMoltenSteerHeld
// means the daemon kept the text. An uncertain transport failure is neither.
func (n *Node) moltenSteer(ctx context.Context, conv, text, model, effort string, fast *bool, replace string) (map[string]any, error) {
	route, why := n.moltenRoute(ctx, conv)
	if route != routeMolten {
		return nil, moltenWriteError(why)
	}
	if err := n.moltenFollowupsRefusal(conv); err != nil {
		return nil, err
	}
	b, _ := n.moltenBundle()
	cl, w := n.moltenClient()
	if cl == nil || b == nil || b.Profile.Action.Session == "" {
		return nil, moltenWriteError(string(w))
	}
	if b.Profile.Action.Now == "" || b.Profile.Action.Steered == "" || deliveryNamed(b, "STEERED") == "" {
		return nil, protocol.NewError(protocol.CodeUnsupported, "steer: this Cursor has no steered delivery")
	}
	if replace != "" {
		sess, err := n.moltenFresh(ctx)
		if err != nil {
			return nil, err
		}
		s, found := sess[conv]
		if !found || !hasID(s.queuedIDs, replace) {
			return nil, protocol.NewError(protocol.CodeBadRequest, "steer: that queued turn is not on this conversation")
		}
	}
	var requested map[string]any
	if model != "" || effort != "" || fast != nil {
		if !moltenModelFields(b.Models) {
			return nil, protocol.NewError(protocol.CodeUnsupported, "send: this Cursor cannot run a Molten chat on a chosen model; nothing was sent")
		}
		cat, err := n.moltenCatalog(ctx, cl, b)
		if err != nil {
			return nil, n.moltenListError(err)
		}
		requested, err = moltenRequested(b, model, effort, fast, cat, "send")
		if err != nil {
			return nil, err
		}
	}
	req := rpc.SendActionRequest{
		SessionID: conv, Text: text, MessageID: moltenNewMessageID(),
		ReplaceQueuedTurnID: replace, RequestedModel: requested,
		OmitFiles: true, HostHooks: true,
	}
	n.log.Info("molten steer", "conversation", conv, "bytes", len(text), "replace", replace != "", "via", "molten-daemon")
	var ans map[string]json.RawMessage
	if err := cl.Call(rpc.WithSession(ctx, conv), rpc.SendAction(), req, &ans); err != nil {
		msg := err.Error()
		if len(msg) > 180 {
			msg = msg[:180]
		}
		n.log.Info("molten steer refused", "conversation", conv, "err", msg)
		return nil, n.classifySend(err)
	}
	f := b.Send
	sent := moltenSent{
		turn: rawText(ans[f.Turn]), delivered: rawText(ans[f.Delivered]),
		running: rawText(ans[f.Running]), message: req.MessageID,
	}
	if sent.turn != "" && sent.delivered == b.Profile.Action.Steered {
		n.ar.reset(conv)
		return map[string]any{"sent": true, "via": "molten-daemon", "how": "steer", "turn_id": sent.turn}, nil
	}
	if sent.turn != "" {
		n.log.Info("molten steer held", "conversation", conv, "delivered", sent.delivered)
		return nil, errMoltenSteerHeld
	}
	n.log.Info("molten steer declined", "conversation", conv, "delivered", sent.delivered)
	return nil, errMoltenSteerDeclined
}

// moltenSteerQueued steers a turn the daemon already has queued. The id has
// to be one of that session's queued turns. When the daemon will not steer,
// the running turn is stopped so the queued turn goes next. Both the steer
// and that stop need the interrupt grant; a share guest has nothing to
// queue here and is told the item is not there.
func (n *Node) moltenSteerQueued(ctx context.Context, c Caller, conv, turn string) (any, error) {
	route, _ := n.moltenRoute(ctx, conv)
	if route != routeMolten {
		return nil, protocol.NewError(protocol.CodeBadRequest, "no such queue item")
	}
	if err := n.moltenFollowupsRefusal(conv); err != nil {
		return nil, err
	}
	done, _, err := n.lineUp(ctx, conv)
	if err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "send: an earlier send to this conversation has not settled")
	}
	defer done()
	sess, err := n.moltenFresh(ctx)
	if err != nil {
		return nil, err
	}
	s, found := sess[conv]
	if !found || !hasID(s.queuedIDs, turn) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "steer: that queued turn is not on this conversation")
	}
	if s.turn == "" || (!s.gen && !s.ask) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "not-running")
	}
	if err := n.moltenSteerAllowed(c); err != nil {
		if errors.Is(err, errMoltenGuestSteer) {
			return nil, protocol.NewError(protocol.CodeBadRequest, "no such queue item")
		}
		return nil, err
	}
	res, err := n.moltenSteer(ctx, conv, "", "", "", nil, turn)
	if err == nil {
		n.clientSend(conv)
		return res, nil
	}
	if errors.Is(err, errMoltenSteerHeld) {
		n.clientSend(conv)
		return map[string]any{"queued": true, "how": "stop", "fallback": "steer", "item_id": turn}, nil
	}
	if !moltenSteerRefused(err) {
		return nil, n.moltenSendError(err)
	}
	cl, w := n.moltenClient()
	if cl == nil {
		return nil, moltenWriteError(string(w))
	}
	if err := cl.Interrupt(rpc.WithSession(ctx, conv), rpc.InterruptRequest{SessionID: conv, TurnID: s.turn}); err != nil {
		if errors.Is(err, rpc.ErrTransport) {
			return nil, protocol.NewError(protocol.CodeUnavailable, "interrupt: the daemon did not answer and the stop may have gone out; it was not sent again")
		}
		return nil, protocol.NewError(protocol.CodeUnavailable, "interrupt: Molten did not take it")
	}
	n.hostInterrupted(conv, true)
	n.clientSend(conv)
	n.log.Info("molten interrupt", "conversation", conv, "via", "molten-daemon", "for", "steer-fallback", "item", turn)
	return map[string]any{"queued": true, "how": "stop", "fallback": "steer", "item_id": turn}, nil
}

func moltenSteerRefused(err error) bool {
	if err == nil || errors.Is(err, errHostUncertain) || errors.Is(err, errMoltenUnconfirmed) || moltenAnswerUncertain(err) {
		return false
	}
	if errors.Is(err, errMoltenSteerDeclined) {
		return true
	}
	var de *rpc.Error
	return errors.As(err, &de)
}

func deliveryNamed(b *adapters.Bundle, suffix string) string {
	if b == nil {
		return ""
	}
	for _, name := range b.Enums.Deliveries {
		if strings.HasSuffix(name, "_"+suffix) {
			return name
		}
	}
	return ""
}

func hasID(ids []string, id string) bool {
	for _, v := range ids {
		if v == id {
			return true
		}
	}
	return false
}

func (n *Node) moltenDirect(ctx context.Context, conv, text, model, effort string, fast *bool, source string, taken *queue.Item, native bool) (any, error) {
	sent, err := n.moltenSendMode(ctx, conv, text, model, effort, fast, native)
	if err != nil {
		if errors.Is(err, errHostUncertain) || errors.Is(err, errMoltenUnconfirmed) {
			n.setStopHold(conv, "uncertain", "", n.now())
		} else if moltenDefiniteMiss(err) {
			n.restoreTaken(conv, taken)
		}
		return nil, n.moltenSendError(err)
	}
	n.clientSend(conv)
	if sent.position > 0 {
		return cursorQueuedReply(sent.turn, sent.position), nil
	}
	n.log.Info("sent", "conversation", conv, "source", source, "via", "molten-daemon", "bytes", len(text))
	return map[string]any{"sent": true, "via": "molten-daemon", "turn_id": sent.turn}, nil
}

type moltenSent struct {
	turn, delivered, running, message string
	position                          int // nonzero only after matching the exact ID in the native queue
}

// moltenSend is one SendMessage. A transport failure or an unconfirmed
// answer is not retried: the same message id would open another turn.
func (n *Node) moltenSend(ctx context.Context, conv, text, model, effort string, fast *bool) (moltenSent, error) {
	return n.moltenSendMode(ctx, conv, text, model, effort, fast, false)
}

func (n *Node) moltenSendMode(ctx context.Context, conv, text, model, effort string, fast *bool, native bool) (moltenSent, error) {
	b, _ := n.moltenBundle()
	cl, why := n.moltenClient()
	if cl == nil || b == nil || b.Send.Session == "" {
		return moltenSent{}, moltenWriteError(string(why))
	}
	route, why2 := n.moltenRoute(ctx, conv)
	if route != routeMolten {
		return moltenSent{}, moltenWriteError(why2)
	}
	if err := n.moltenFollowupsRefusal(conv); err != nil {
		return moltenSent{}, err
	}
	var requested map[string]any
	if model != "" || effort != "" || fast != nil {
		if !moltenModelFields(b.Models) {
			return moltenSent{}, protocol.NewError(protocol.CodeUnsupported, "send: this Cursor cannot run a Molten chat on a chosen model; nothing was sent")
		}
		cat, err := n.moltenCatalog(ctx, cl, b)
		if err != nil {
			return moltenSent{}, n.moltenListError(err)
		}
		requested, err = moltenRequested(b, model, effort, fast, cat, "send")
		if err != nil {
			return moltenSent{}, err
		}
	}
	msg := moltenNewMessageID()
	f := b.Send
	body := map[string]any{
		f.Session: conv, f.Text: text, f.MessageID: msg,
		f.Options: map[string]any{f.OmitFiles: true, f.HostHooks: true},
	}
	if requested != nil {
		body[b.Models.Requested] = requested
	}
	n.primeMoltenFollow(conv)
	n.log.Info("molten send", "conversation", conv, "bytes", len(text), "via", "molten-daemon")
	t0 := n.now().UnixMilli()
	var ans map[string]json.RawMessage
	err := cl.Call(rpc.WithSession(ctx, conv), rpc.SendMessage(), body, &ans)
	if err != nil {
		err = n.classifySend(err)
		// A definite refusal started no turn. An uncertain answer may have,
		// and that turn can be waiting on an approval, so its stream stays.
		if !errors.Is(err, errHostUncertain) {
			n.dropMoltenFollow(conv)
		}
		return moltenSent{}, err
	}
	sent := moltenSent{
		turn: rawText(ans[f.Turn]), delivered: rawText(ans[f.Delivered]),
		running: rawText(ans[f.Running]), message: msg,
	}
	if moltenSendLanded(b, sent) {
		n.noteMoltenSent(conv, sent.turn, t0)
		return sent, nil
	}
	var queued *int
	if native && b.Enums.DeliveryQueue != "" && sent.delivered == b.Enums.DeliveryQueue && moltenTurnID.MatchString(sent.turn) {
		queued = &sent.position
	}
	ok, err := n.moltenConfirm(ctx, cl, b, conv, sent.turn, queued)
	if err != nil {
		return sent, errHostUncertain
	}
	if sent.position > 0 {
		return sent, nil
	}
	if !ok {
		return sent, errMoltenUnconfirmed
	}
	n.noteMoltenSent(conv, sent.turn, t0)
	return sent, nil
}

func (n *Node) classifySend(err error) error {
	if errors.Is(err, rpc.ErrTransport) || moltenAnswerUncertain(err) {
		return errHostUncertain
	}
	var de *rpc.Error
	if errors.As(err, &de) && de.Code == "not_found" {
		return errMoltenNotFound
	}
	return err
}

// moltenAnswerUncertain: the request was already written and the answer
// could not be read. A request that was refused before the write is not
// one of these.
func moltenAnswerUncertain(err error) bool {
	if errors.Is(err, rpc.ErrDecode) {
		return true
	}
	return errors.Is(err, rpc.ErrTooLarge) && strings.HasSuffix(err.Error(), " answer")
}

// moltenDefiniteMiss is a failure that cannot have delivered the message:
// admission failed before the write, or the daemon returned an error other
// than 404. An uncertain transport failure, an answer that arrived but
// could not be read, an unconfirmed answer and a 404 stay where they are.
func moltenDefiniteMiss(err error) bool {
	return err != nil &&
		!errors.Is(err, errHostUncertain) &&
		!errors.Is(err, errMoltenUnconfirmed) &&
		!errors.Is(err, errMoltenNotFound) &&
		!moltenAnswerUncertain(err)
}

// moltenSendLanded: the answer shows this turn running. An idle send's
// deliveredAs is still the queue value when runningTurnId is the new turn.
// Any other answer, including one queued behind a different turn, waits
// for the list instead of counting as delivered.
func moltenSendLanded(b *adapters.Bundle, s moltenSent) bool {
	return b != nil && s.turn != "" && s.running == s.turn
}

// moltenConfirm waits until the list shows this turn running or waiting for
// input. A caller explicitly accepting a native queue can instead learn
// the position of this turn. A queued turn is never marked as running.
func (n *Node) moltenConfirm(ctx context.Context, cl *rpc.Client, b *adapters.Bundle, conv, turn string, queued *int) (bool, error) {
	deadline := time.Now().Add(moltenConfirmFor)
	for {
		sess, err := listMolten(ctx, cl, b)
		if err != nil {
			if errors.Is(err, rpc.ErrTransport) || rpc.Reason(err) != "" {
				return false, err
			}
		} else if moltenTurnVisible(sess[conv], turn) {
			return true, nil
		} else if queued != nil {
			for i, id := range sess[conv].queuedIDs {
				if id == turn {
					n.storeMoltenList(cl, sess)
					*queued = i + 1
					return false, nil
				}
			}
		}
		if !time.Now().Before(deadline) {
			return false, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(moltenConfirmTick):
		}
	}
}

func moltenTurnVisible(s daemonSession, turn string) bool {
	return turn != "" && s.turn == turn && (s.gen || s.ask)
}

func (n *Node) moltenReading(ctx context.Context, conv string) hostReading {
	if n.hq.judging(conv) {
		return readingBusy
	}
	c := &n.mx.ctl
	c.mu.Lock()
	ok, listed, at := c.ok, c.listed, c.listedAt
	s, found := c.sess[conv]
	c.mu.Unlock()
	if !ok || !listed || at.IsZero() || n.now().Sub(at) > moltenReadingFresh {
		return readingUnknown
	}
	if !found {
		return readingUnknown
	}
	// A pending interaction is not on this list until it is watched. Until
	// then, waiting for input is the not-idle signal, with a queued turn.
	if !s.idle || s.gen || s.ask || s.queued > 0 || n.moltenHasLive(conv) {
		return readingBusy
	}
	return readingIdle
}

func (n *Node) moltenQueueDeliver(ctx context.Context, conv string, it queue.Item) error {
	n.ar.reset(conv)
	if moltenFielded(it) {
		n.noteMoltenUnsupported(conv, it)
		return errHostBusy
	}
	route, _ := n.moltenRoute(ctx, conv)
	if route != routeMolten {
		n.holdForSurface(conv)
		return errHostBusy
	}
	sess, err := n.moltenFresh(ctx)
	if err != nil {
		return err
	}
	if sub, ok, _ := n.moltenFollowups(conv); sub && !ok {
		n.holdMoltenLocked(conv, it)
		return errHostBusy
	}
	if s, ok := sess[conv]; ok && !moltenSessionFree(s) {
		return errHostBusy
	}
	_, err = n.moltenSend(ctx, conv, it.Text, it.Model, it.Effort, it.Fast)
	if err == nil && (it.Model != "" || it.Effort != "" || it.Fast != nil) {
		n.moltenStickySet(conv, it.Model, it.Effort, it.Fast)
	}
	return err
}

// moltenSessionFree: the daemon lists the session idle, with no turn
// running, none waiting for input and none in its own queue.
func moltenSessionFree(s daemonSession) bool {
	return s.idle && !s.gen && !s.ask && s.queued == 0
}

// moltenIdleSend is one SendMessage into conv when a fresh list has it
// free, and nothing else: it holds nothing and queues nothing. A session
// the list does not have, or one that takes no follow-ups, is busy.
func (n *Node) moltenIdleSend(ctx context.Context, conv, text string) error {
	sess, err := n.moltenFresh(ctx)
	if err != nil {
		return err
	}
	if sub, ok, _ := n.moltenFollowups(conv); sub && !ok {
		return errHostBusy
	}
	if s, ok := sess[conv]; !ok || !moltenSessionFree(s) || n.moltenHasLive(conv) {
		return errHostBusy
	}
	if _, err := n.moltenSend(ctx, conv, text, "", "", nil); err != nil {
		return err
	}
	n.ar.reset(conv)
	return nil
}

// moltenNoteEnds marks a turn end before the list is treated as idle, so a
// sweep does not deliver while the end is still being judged.
func (n *Node) moltenNoteEnds(old, now map[string]daemonSession) {
	for id, s := range now {
		if s.hidden {
			continue
		}
		o := old[id]
		if (o.gen || o.ask) && !s.gen && !s.ask {
			n.hq.endSeen(id)
		}
	}
}

// moltenAfterList retags legacy queues, judges turn ends and lets a queue
// go that was held only because Molten had stopped taking writes.
func (n *Node) moltenAfterList(old, now map[string]daemonSession) {
	for _, conv := range n.Queue.Conversations() {
		if n.owned(conv) {
			n.retagMoltenQueue(conv)
		}
	}
	b, _ := n.moltenBundle()
	for _, id := range sortedKeys(now) {
		s, o := now[id], old[id]
		if s.hidden {
			continue
		}
		if s.gen && !o.gen {
			n.hq.turnBegan(id, n.now())
		}
		ended := (o.gen || o.ask) && !s.gen && !s.ask
		if ended {
			n.noteRan(id)
			reason := outcomeWord(b, s.outcome)
			n.moltenTurnEnded(id, reason)
			if runningKids(now, id) == 0 {
				if reason == "failed" {
					n.moltenFailed(id, s)
				} else {
					n.moltenRecovered(id)
				}
			}
			continue
		}
		if n.Queue.Len(id) > 0 && (s.ask != o.ask || moltenSubagentGap(s, true) != moltenSubagentGap(o, true)) {
			n.publishQueueFace(id)
		}
		if n.moltenSurfaceHeld(id) && s.idle && !s.gen && !s.ask && s.queued == 0 {
			n.releaseMoltenSurface(id)
		}
	}
}

func (n *Node) moltenTurnEnded(conv, reason string) {
	// An unrecognized outcome is not a normal end. hostEnd holds instead of
	// releasing a stop from before this turn and does not send the head.
	// A later completed end still releases a hold set before that turn began.
	stopped := reason != "completed"
	if reason == "completed" && n.moltenSurfaceHeld(conv) {
		n.release(conv)
	} else {
		n.clearMoltenSurface(conv)
	}
	switch reason {
	case "completed":
		n.convPush(webpush.KindDone, hostCursor, conv, "")
	case "failed":
		n.convPush(webpush.KindError, hostCursor, conv, "")
	}
	n.hostEndWord(hostCursorMolten, conv, stopped, reason)
}

// retagMoltenQueue moves Host-less items of an owned conversation onto the
// Molten queue. An item that names a model, an effort, Fast or a picture
// keeps its fields; the whole queue is held and nothing is retagged.
func (n *Node) retagMoltenQueue(conv string) bool {
	if !n.owned(conv) {
		return false
	}
	items := n.Queue.List(conv)
	legacy := false
	for _, it := range items {
		if it.Host == "" {
			legacy = true
			break
		}
	}
	if !legacy {
		return false
	}
	done, _, err := n.lineUp(n.ctx, conv)
	if err != nil {
		return false
	}
	defer done()
	var popped []queue.Item
	for {
		it, ok, err := n.Queue.Pop(conv)
		if err != nil || !ok {
			break
		}
		popped = append(popped, it)
	}
	for _, it := range popped {
		if it.Host == "" && moltenFielded(it) {
			n.requeueAll(conv, popped)
			n.noteMoltenUnsupported(conv, it)
			return false
		}
	}
	changed := false
	for i := len(popped) - 1; i >= 0; i-- {
		it := popped[i]
		if it.Host == "" {
			it.Host = hostCursorMolten
			changed = true
		}
		if err := n.Queue.Requeue(conv, it); err != nil {
			n.log.Error("queue requeue", "conversation", conv, "err", err.Error())
		}
	}
	if changed {
		n.emitQueue(conv)
	}
	return changed
}

func (n *Node) requeueAll(conv string, popped []queue.Item) {
	for i := len(popped) - 1; i >= 0; i-- {
		if err := n.Queue.Requeue(conv, popped[i]); err != nil {
			n.log.Error("queue requeue", "conversation", conv, "err", err.Error())
		}
	}
}

func (n *Node) noteMoltenUnsupported(conv string, it queue.Item) {
	c := &n.mx.ctl
	c.mu.Lock()
	if c.unsupportedNoted == nil {
		c.unsupportedNoted = map[string]bool{}
	}
	if c.unsupportedNoted[conv] {
		c.mu.Unlock()
		return
	}
	c.unsupportedNoted[conv] = true
	c.mu.Unlock()
	n.setStopHold(conv, "molten_unsupported", "", n.now())
	n.EmitData(protocol.EventConversation, conv, queueEventData("failed", it, map[string]string{"reason": "molten_unsupported", "via": "molten-daemon"}))
}

func (n *Node) moltenControlLost() {
	for _, conv := range n.Queue.Conversations() {
		if n.Queue.Len(conv) == 0 {
			continue
		}
		if !n.owned(conv) {
			if h := n.queueHostOf(conv); h == nil || h.name != hostCursorMolten {
				continue
			}
		}
		n.holdForSurface(conv)
	}
}

func (n *Node) holdForSurface(conv string) {
	if n.held(conv) {
		return
	}
	n.setStopHold(conv, "surface", "", n.now())
	c := &n.mx.ctl
	c.mu.Lock()
	if c.surfaceHeld == nil {
		c.surfaceHeld = map[string]bool{}
	}
	c.surfaceHeld[conv] = true
	c.mu.Unlock()
}

func (n *Node) moltenSurfaceHeld(conv string) bool {
	c := &n.mx.ctl
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.surfaceHeld[conv]
}

func (n *Node) clearMoltenSurface(conv string) {
	c := &n.mx.ctl
	c.mu.Lock()
	delete(c.surfaceHeld, conv)
	c.mu.Unlock()
}

func (n *Node) releaseMoltenSurface(conv string) {
	if !n.moltenSurfaceHeld(conv) {
		return
	}
	n.release(conv)
	if n.Queue.Len(conv) == 0 {
		return
	}
	n.hq.goRun(func() {
		if sleepCtx(n.ctx, n.hq.settle) {
			n.hostTry(conv, "end", time.Time{})
		}
	})
}

func (n *Node) tetherItem(conv, item string) bool {
	for _, it := range n.Queue.List(conv) {
		if it.ID == item {
			return true
		}
	}
	return false
}

// moltenComputerItem reports whether item is a turn the daemon has queued
// for an owned conversation. A tether row is left to the tether queue.
// Not writable: nothing is asked of the daemon.
func (n *Node) moltenComputerItem(ctx context.Context, conv, item string) (skip, queued bool, err error) {
	if item == "" || !n.owned(conv) || n.tetherItem(conv, item) {
		return true, false, nil
	}
	route, why := n.moltenRoute(ctx, conv)
	if route != routeMolten {
		return false, false, moltenWriteError(why)
	}
	sess, err := n.moltenFresh(ctx)
	if err != nil {
		return false, false, err
	}
	for _, id := range sess[conv].queuedIDs {
		if id == item {
			return false, true, nil
		}
	}
	return false, false, nil
}

func (n *Node) moltenFresh(ctx context.Context) (map[string]daemonSession, error) {
	b, _ := n.moltenBundle()
	cl, why := n.moltenClient()
	if cl == nil || b == nil {
		return nil, moltenWriteError(string(why))
	}
	if err := cl.Ready(ctx); err != nil {
		if w := rpc.Reason(err); w != "" {
			return nil, moltenWriteError(w)
		}
		return nil, moltenWriteError(string(molten.ReasonDaemonMissing))
	}
	sess, err := listMolten(ctx, cl, b)
	if err != nil {
		return nil, err
	}
	n.storeMoltenList(cl, sess)
	return sess, nil
}

// refuseMoltenComputerEdit rejects sorting or editing a turn the daemon
// has queued. An id it does not have is not a tether row either.
func (n *Node) refuseMoltenComputerEdit(ctx context.Context, conv, item string) error {
	skip, queued, err := n.moltenComputerItem(ctx, conv, item)
	if err != nil {
		return err
	}
	if skip {
		return nil
	}
	if queued {
		return protocol.NewError(protocol.CodeBadRequest, "queued in Molten on the computer: reorder and edit it on the computer")
	}
	return protocol.NewError(protocol.CodeBadRequest, "no such queue item")
}

func (n *Node) cancelMoltenTurn(ctx context.Context, conv, turn string) (any, error) {
	route, why := n.moltenRoute(ctx, conv)
	if route != routeMolten {
		return nil, moltenWriteError(why)
	}
	b, _ := n.moltenBundle()
	cl, w := n.moltenClient()
	if cl == nil || b == nil || b.Send.Session == "" {
		return nil, moltenWriteError(string(w))
	}
	body := map[string]string{b.Send.Session: conv, b.Send.Turn: turn}
	if err := cl.Call(rpc.WithSession(ctx, conv), rpc.CancelQueuedTurn(), body, nil); err != nil {
		if errors.Is(err, rpc.ErrTransport) {
			return nil, protocol.NewError(protocol.CodeUnavailable, "cancel: the daemon did not answer and the cancel may have gone out; it was not sent again")
		}
		return nil, protocol.NewError(protocol.CodeUnavailable, "cancel: Molten did not take it")
	}
	if skip, queued, err := n.moltenComputerItem(ctx, conv, turn); err != nil {
		return nil, err
	} else if !skip && queued {
		return nil, protocol.NewError(protocol.CodeUnavailable, "cancel: the turn is still queued on the computer")
	}
	n.log.Info("molten queue cancel", "conversation", conv, "item", turn, "via", "molten-daemon")
	return map[string]any{"cancelled": true, "via": "molten-daemon"}, nil
}

func (n *Node) cursorInterrupt(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		ID   string `json:"id"`
		Turn string `json:"turn"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if !validConv(a.ID) || a.Turn == "" {
		return nil, protocol.NewError(protocol.CodeBadRequest, "id and turn required")
	}
	// The cached surface is what cursor.status shows. Whether this stop is
	// sent follows a fresh recognition, the same one a send uses.
	surf := n.recognizeMolten().Surface()
	if surf == molten.SurfaceGlass || surf == molten.SurfaceGlassHint {
		return nil, protocol.NewError(protocol.CodeUnsupported, "interrupt: that conversation is not in the Molten window")
	}
	if !n.owned(a.ID) {
		return nil, moltenWriteError(reasonNotImported)
	}
	route, why := n.moltenRoute(ctx, a.ID)
	if route != routeMolten {
		return nil, moltenWriteError(why)
	}
	sess, err := n.moltenFresh(ctx)
	if err != nil {
		return nil, err
	}
	running := sess[a.ID].turn
	if running == "" {
		return nil, protocol.NewError(protocol.CodeBadRequest, "not-running")
	}
	if running != a.Turn {
		return nil, protocol.NewError(protocol.CodeBadRequest, "changed")
	}
	cl, w := n.moltenClient()
	if cl == nil {
		return nil, moltenWriteError(string(w))
	}
	// InterruptTurn carries only the session, the turn and the user stop.
	// The client fills that; a session tree or a stop reason is not sent.
	err = cl.Interrupt(rpc.WithSession(ctx, a.ID), rpc.InterruptRequest{SessionID: a.ID, TurnID: a.Turn})
	if err != nil {
		if errors.Is(err, rpc.ErrTransport) {
			return nil, protocol.NewError(protocol.CodeUnavailable, "interrupt: the daemon did not answer and the stop may have gone out; it was not sent again")
		}
		return nil, protocol.NewError(protocol.CodeUnavailable, "interrupt: Molten did not take it")
	}
	n.hostInterrupted(a.ID, true)
	n.noteMoltenStop(a.ID, a.Turn, "interrupted")
	n.log.Info("molten interrupt", "conversation", a.ID, "via", "molten-daemon")
	return map[string]any{"interrupted": true}, nil
}

// cursorRespond rechecks admission before any answer is built. A surface
// that no longer takes writes does not reach the daemon.
func (n *Node) cursorRespond(ctx context.Context, c Caller, args json.RawMessage) (any, error) {
	var a moltenDecision
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if a.ID != "" && !validConv(a.ID) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "invalid conversation id")
	}
	route, why := n.moltenRoute(ctx, a.ID)
	if route != routeMolten {
		return nil, moltenWriteError(why)
	}
	return n.moltenAnswer(ctx, c, a)
}
