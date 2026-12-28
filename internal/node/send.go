package node

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/codex"
	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/hooks"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/queue"
	"github.com/Miks221/tether-public/internal/webpush"
)

// Sender puts a message into a Cursor conversation and submits it (the
// patch bridge implements it). model, when given, is the model of the turn;
// effort, when given, is that model's reasoning effort.
type Sender interface {
	Connected() bool
	Send(ctx context.Context, conversation, text, model, effort string) error
}

const (
	// after a dispatch the next one waits until the dispatched turn has
	// started (or this long has passed without any sign of it)
	awaitTurn = 20 * time.Second
	// Cursor ignores stop follow-ups past the per-script loop limit (default 5)
	followupLoopLimit     = 5
	defaultDispatchSettle = 300 * time.Millisecond
	// defaultIdleGrace covers a stop hook that says the turn was stopped:
	// Cursor starting `tether hook stop` and its loopback round trip
	defaultIdleGrace = time.Second
)

// dispatchState tracks the last message sent into a conversation.
type dispatchState struct {
	at         time.Time
	generation string // generation of the turn that ended when it was sent
	started    bool   // its own turn has been seen running (or ending); for a recovery, by a window only together with resumed
	recovery   bool   // a network recovery (Resume / 继续), not a queued message
	resumed    bool   // recovery only: a window has since shown the conversation go from idle to running
}

// turnView is what the node has seen of a conversation's turns, mostly in
// window reports.
type turnView struct {
	running bool      // the last report that showed it had it running
	open    bool      // shown running since a report last showed how one of its turns ended
	began   time.Time // its current turn's start: a report showed it running after it had been idle
	grace   int       // numbers the graces, so only the timer of the latest one acts
	until   time.Time // idle reports before this leave its queue to the grace's timer
}

// turnLocked is conv's turnView, created on first use. Caller holds n.mu.
func (n *Node) turnLocked(conv string) *turnView {
	t := n.turns[conv]
	if t == nil {
		t = &turnView{}
		n.turns[conv] = t
	}
	return t
}

// SetSender installs the bridge sender.
func (n *Node) SetSender(s Sender) {
	n.mu.Lock()
	n.snd = s
	n.mu.Unlock()
}

func (n *Node) sender() Sender {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.snd == nil || !n.snd.Connected() {
		return nil
	}
	return n.snd
}

func (n *Node) registerQueue() {
	n.Handle(string(capability.ConversationSend), n.conversationSend)
	n.Handle(string(capability.QueueList), n.queueList)
	n.Handle(string(capability.QueuePrioritize), n.queuePrioritize)
	n.Handle(string(capability.QueueMove), n.queueMove)
	n.Handle(string(capability.QueueCancel), n.queueCancel)
	n.Handle(string(capability.QueueEdit), n.queueEdit)
	n.Handle(string(capability.QueueResume), n.queueResume)
}

// conversationSend sends at once when the conversation is idle and the bridge
// is up; while it is generating (or others are already waiting, or the
// script finds it generating) the message joins the conversation's queue. A
// client's own message lets a held queue go on. Sends to one conversation
// take turns with each other, with queue dispatches and with the automatic
// 继续: a later one waits until the earlier one has settled.
func (n *Node) conversationSend(ctx context.Context, c Caller, args json.RawMessage) (any, error) {
	return n.conversationSendTo(ctx, c, args, nil)
}

func (n *Node) conversationSendTo(ctx context.Context, c Caller, args json.RawMessage, front *bridgeConn) (any, error) {
	var a struct {
		ID          string   `json:"id"`
		Text        string   `json:"text"`
		Model       string   `json:"model"`
		Effort      string   `json:"effort"`
		Fast        *bool    `json:"fast,omitempty"`
		WithCursor  bool     `json:"with_cursor"`       // caller can display and cancel native Cursor rows
		Now         bool     `json:"now,omitempty"`     // send while the turn runs, the way the desktop does
		Steer       bool     `json:"steer,omitempty"`   // insert a queued Molten row into the running turn
		ItemID      string   `json:"item_id,omitempty"` // a queued item to send that way; its text is used
		Attachments []string `json:"attachments,omitempty"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	conv := a.ID
	if conv == "" {
		var err error
		conv, front, err = n.frontConversation(ctx)
		if err != nil {
			return nil, err
		}
	}
	if conv == "" {
		return nil, protocol.NewError(protocol.CodeBadRequest, "no conversation given and none is active")
	}
	if !validConv(conv) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "invalid conversation id")
	}
	source := "local"
	if c.Remote {
		source = c.Device
	}
	var taken *queue.Item
	if a.ItemID != "" {
		it, err := n.Queue.Take(conv, a.ItemID)
		if errors.Is(err, queue.ErrNoItem) {
			if a.Steer {
				return n.moltenSteerQueued(ctx, c, conv, a.ItemID)
			}
			return nil, protocol.NewError(protocol.CodeBadRequest, "no such queue item")
		}
		if err != nil {
			n.log.Error("queue take", "err", err.Error())
			return nil, protocol.NewError(protocol.CodeInternal, "queue unavailable")
		}
		if it.Host != "" && it.Host != hostCursor && it.Host != hostCursorMolten {
			_ = n.Queue.Requeue(conv, it)
			return nil, protocol.NewError(protocol.CodeBadRequest, "that queued message belongs to another app")
		}
		taken = &it
		a.Text, a.Model, a.Effort, a.Fast = it.Text, it.Model, it.Effort, it.Fast
		a.Now = true
		n.emitQueue(conv)
	}
	if strings.TrimSpace(a.Text) == "" || strings.ContainsRune(a.Text, 0) || len(a.Text) > queue.MaxText || !utf8.ValidString(a.Text) {
		n.restoreTaken(conv, taken)
		return nil, protocol.NewError(protocol.CodeBadRequest, "text must be non-empty, at most 64 KiB")
	}
	// Never hand share-owned entries or a local backlog to another dispatcher.
	native := a.WithCursor && !a.Now && c.Share == "" && len(a.Attachments) == 0
	if handled, res, err := n.moltenSendRoute(ctx, c, conv, a.Text, a.Model, a.Effort, a.Fast, a.Attachments, taken, source, c.Share, a.Steer, native); handled {
		return res, err
	}
	if err := n.checkSendModel(c, a.Model, a.Effort, a.Fast); err != nil {
		n.restoreTaken(conv, taken)
		return nil, err
	}
	var pics []attachFile
	if taken != nil {
		var err error
		if pics, err = n.queuedPictures(hostCursor, *taken); err != nil {
			n.log.Warn("queue item dropped: an attached picture is gone", "conversation", conv, "item", taken.ID)
			n.EmitData(protocol.EventConversation, conv, queueEventData("failed", *taken, map[string]string{"reason": "attachment_gone", "via": "bridge"}))
			return nil, protocol.NewError(protocol.CodeBadRequest, "an attached picture is gone; the queued message was dropped")
		}
	} else {
		var err error
		if pics, err = n.sendPictures(c, hostCursor, a.Attachments); err != nil {
			return nil, err
		}
	}
	if len(pics) > 0 && !n.cursorTakesPictures() {
		n.restoreTaken(conv, taken)
		return nil, attachRefused("Cursor")
	}
	images := bridgeImages(pics)
	n.release(conv)
	done, _, err := n.lineUp(ctx, conv)
	if err != nil {
		n.restoreTaken(conv, taken)
		return nil, protocol.NewError(protocol.CodeUnavailable, "send: an earlier send to this conversation has not settled")
	}
	defer done()
	if front != nil && !n.br.isFront(front, conv) {
		n.restoreTaken(conv, taken)
		return nil, protocol.NewError(protocol.CodeUnavailable, "the focused Cursor conversation changed; nothing was sent or queued")
	}
	tryNative := func(win *bridgeConn) (any, error) {
		if !native || win == nil || n.Queue.Len(conv) > 0 || n.held(conv) || n.cursorAsking(conv) {
			return nil, nil
		}
		if front != nil && (front != win || !n.br.isFront(front, conv)) {
			return nil, protocol.NewError(protocol.CodeUnavailable, "the focused Cursor conversation changed; nothing was sent or queued")
		}
		res, err := n.br.enqueueGlass(ctx, win, conv, a.Text, a.Model, a.Effort, a.Fast)
		if errors.Is(err, errSendUnanswered) {
			n.setStopHold(conv, "uncertain", "", n.now())
			return nil, protocol.NewError(protocol.CodeUnavailable, "send: Cursor did not confirm its queue; the message may have gone out; it was not sent again")
		}
		if err == nil {
			return res, nil
		}
		if bridgeUnsupported(err) || bridgeBusy(err) {
			return nil, nil
		}
		return nil, bridgeError("send", err)
	}
	busy := n.Generating(conv) || n.cursorAsking(conv) || n.cursorHasQueued(conv)
	if !a.Now && (busy || n.Queue.Len(conv) > 0) {
		if busy {
			mode, win, ferr := n.br.follow(ctx, conv)
			if ferr == nil && mode == "steer" {
				a.Now = true // Cursor would insert this into the running turn
			} else if res, err := tryNative(win); res != nil || err != nil {
				return res, err
			}
		}
		if !a.Now {
			out, err := n.enqueue(conv, a.Text, a.Model, a.Effort, source, c.Share, a.Fast, pictureIDs(pics), !busy)
			if err == nil && n.windowNames(conv) {
				// only a window says it runs: should that window go before it
				// reports the end, the queue still tries again
				go n.pollBusy(conv)
			}
			return out, err
		}
	}
	s := n.sender()
	if s == nil && !a.Now {
		n.restoreTaken(conv, taken)
		if n.cursorDown() {
			// Not a reconnect: the CLI must not wait for a bridge that is not coming.
			return nil, protocol.NewError(protocol.CodeUnavailable, "Cursor is not running; nothing was sent or queued (Cursor 没在运行，没发出也没入队)")
		}
		return nil, protocol.NewError(protocol.CodeUnavailable, protocol.SendBridgeReconnecting)
	}
	at := n.now()
	n.markDispatched(conv, "")
	var how string
	switch {
	case a.Now:
		win := front
		if win == nil {
			win = n.br.pick(conv)
		}
		if win == nil {
			err = errNoBridge
		} else {
			how, err = n.br.sendTo(ctx, win, conv, a.Text, a.Model, a.Effort, a.Fast, front != nil, true, images)
		}
	case front != nil:
		how, err = n.br.sendTo(ctx, front, conv, a.Text, a.Model, a.Effort, a.Fast, true, false, images)
	case a.Fast != nil, len(images) > 0, n.owned(conv):
		err = n.br.sendTurn(ctx, conv, a.Text, a.Model, a.Effort, a.Fast, images)
		how = "sent"
	default:
		err = s.Send(ctx, conv, a.Text, a.Model, a.Effort)
		how = "sent"
	}
	if err != nil {
		n.clearDispatched(conv)
		if errors.Is(err, errAttachUnsupported) {
			n.restoreTaken(conv, taken)
			return nil, attachRefused("Cursor")
		}
		if bridgeBusy(err) && taken == nil {
			if native && !a.Now {
				_, win, _ := n.br.follow(ctx, conv)
				if res, err := tryNative(win); res != nil || err != nil {
					return res, err
				}
			}
			// the node had no sign of the turn (no hooks, not in front); the
			// script has just seen it running, so the message waits for it.
			// Later sends were kept out of the queue meanwhile: this one is
			// its head unless a failed dispatch put an older one back.
			out, err := n.enqueue(conv, a.Text, a.Model, a.Effort, source, c.Share, a.Fast, pictureIDs(pics), false)
			if err == nil {
				go n.pollBusy(conv)
			}
			return out, err
		}
		if taken != nil && !errors.Is(err, errSendUnanswered) {
			n.restoreTaken(conv, taken)
		}
		if errors.Is(err, errSendUnanswered) {
			// the script may have typed and submitted it all the same: like
			// an unanswered dispatch it is not tried again, the clients hear
			// of it and the queue waits for a person
			n.log.Warn("send unanswered: not sent again", "conversation", conv, "source", source)
			n.setStopHold(conv, "uncertain", "", at)
			n.EmitData(protocol.EventConversation, conv, map[string]string{"type": "queue", "action": "failed", "reason": "uncertain", "via": "bridge"})
			return nil, protocol.NewError(protocol.CodeUnavailable, "send: Cursor did not answer in time and the message may have gone out; look at the conversation before sending it again")
		}
		n.log.Warn("send failed", "conversation", conv, "err", err.Error())
		return nil, bridgeError("send", err)
	}
	n.log.Info("sent", "conversation", conv, "source", source, "how", how, "pictures", len(pics))
	out := map[string]any{"sent": true}
	if how == "steer" || how == "queue" {
		out["how"] = how
	}
	return out, nil
}

// restoreTaken puts a queue row back when the send that took it did not go out.
func (n *Node) restoreTaken(conv string, taken *queue.Item) {
	if taken == nil {
		return
	}
	if err := n.Queue.Requeue(conv, *taken); err != nil {
		n.log.Error("queue requeue", "err", err.Error())
		return
	}
	n.emitQueue(conv)
}

// sendLine lets whatever types into one conversation (a direct send, a queue
// dispatch, the automatic 继续) go one at a time; the runtime hands the slot
// to blocked senders in the order they blocked.
type sendLine struct {
	slot chan struct{} // holds a token while a send is in flight
	refs int           // senders holding or waiting for the slot; guarded by n.mu
}

// lineUp waits until no earlier send to conv is in flight. It returns the
// function that lets the next one go, and whether another send held the line
// when this one came (so this one waited for it).
func (n *Node) lineUp(ctx context.Context, conv string) (func(), bool, error) {
	n.mu.Lock()
	l := n.sendLines[conv]
	if l == nil {
		l = &sendLine{slot: make(chan struct{}, 1)}
		n.sendLines[conv] = l
	}
	l.refs++
	n.mu.Unlock()
	leave := func() {
		n.mu.Lock()
		if l.refs--; l.refs == 0 {
			delete(n.sendLines, conv)
		}
		n.mu.Unlock()
	}
	done := func() { <-l.slot; leave() }
	select {
	case l.slot <- struct{}{}:
		return done, false, nil
	default:
	}
	select {
	case l.slot <- struct{}{}:
		return done, true, nil
	case <-ctx.Done():
		leave()
		return nil, true, ctx.Err()
	}
}

// lineUpUntil is lineUp. A zero until adds no deadline. Otherwise a send
// that has not taken the slot by until waits no longer. A slot that is free
// is taken even when until has already passed.
func (n *Node) lineUpUntil(ctx context.Context, conv string, until time.Time) (func(), bool, error) {
	if until.IsZero() {
		return n.lineUp(ctx, conv)
	}
	wait, cancel := context.WithDeadline(ctx, until)
	defer cancel()
	return n.lineUp(wait, conv)
}

// enqueue adds a client's message to conv's queue and answers its position;
// kick tries a dispatch at once (the conversation is idle and others were
// already waiting).
func (n *Node) enqueue(conv, text, model, effort, source, share string, fast *bool, attachments []string, kick bool) (any, error) {
	it, pos, err := n.Queue.EnqueueAttached("", conv, text, source, model, effort, share, fast, attachments, n.now())
	if errors.Is(err, queue.ErrBadConv) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "invalid conversation id")
	}
	if err != nil {
		n.log.Error("queue enqueue", "err", err.Error())
		return nil, protocol.NewError(protocol.CodeInternal, "queue unavailable")
	}
	n.log.Info("queued", "conversation", conv, "item", it.ID, "position", pos, "source", source)
	n.emitQueue(conv)
	if kick {
		go n.tryDispatch(conv, "send")
	}
	return map[string]any{"queued": true, "item_id": it.ID, "position": pos}, nil
}

// afterStop decides what a finished turn means for the queue and returns the
// hook reply. A completed turn lets a held queue go on (releaseCompleted);
// one that stopped with error or aborted holds it. With the bridge up the
// head is sent through it; without it the head rides on the stop hook's
// followup_message.
func (n *Node) afterStop(r hooks.Result) json.RawMessage {
	n.turnEnded(r.Conversation, r.Generation)
	if n.owned(r.Conversation) {
		return emptyReply
	}
	switch r.StopStatus {
	case "completed":
		n.mu.Lock()
		n.newTurnLocked(r.Conversation)
		n.mu.Unlock()
		n.releaseCompleted(r.Conversation, r.Generation)
		n.originTurnEnded(hostCursor, r.Conversation, false)
		if !n.sidebarLive() { // else Cursor's blue dot says when it is done
			n.convPush(webpush.KindDone, hostCursor, r.Conversation, "")
		}
	case "error", "aborted":
		n.cp.invalidate(hostCursor, r.Conversation)
		n.setStopHold(r.Conversation, r.StopStatus, r.Generation, n.now())
		n.originTurnEnded(hostCursor, r.Conversation, true)
	}
	if r.StopStatus != "completed" || n.Queue.Len(r.Conversation) == 0 {
		return emptyReply
	}
	if n.sender() != nil {
		go func() {
			time.Sleep(n.dispatchSettle) // let the UI settle into its idle state
			n.tryDispatch(r.Conversation, "stop")
		}()
		return emptyReply
	}
	if r.LoopCount >= followupLoopLimit {
		n.log.Info("queue held: stop loop limit reached", "conversation", r.Conversation)
		return emptyReply
	}
	n.dispatchMu.Lock()
	defer n.dispatchMu.Unlock()
	if !n.mayDispatch(r.Conversation) || !n.cursorHead(r.Conversation) {
		return emptyReply
	}
	if q := n.Queue.List(r.Conversation); len(q) > 0 && (q[0].Model != "" || q[0].Effort != "" || q[0].Fast != nil || len(q[0].Attachments) > 0) {
		n.log.Info("queue held: the head names a model or carries pictures, which needs the bridge", "conversation", r.Conversation, "item", q[0].ID)
		return emptyReply
	}
	it, ok, err := n.Queue.Pop(r.Conversation)
	if err != nil || !ok {
		return emptyReply
	}
	n.markDispatched(r.Conversation, r.Generation)
	reply, err := json.Marshal(map[string]string{"followup_message": it.Text})
	if err != nil {
		_ = n.Queue.Requeue(r.Conversation, it)
		n.clearDispatched(r.Conversation)
		return emptyReply
	}
	n.log.Info("queue dispatched", "conversation", r.Conversation, "item", it.ID, "via", "followup")
	n.emitQueue(r.Conversation)
	n.EmitData(protocol.EventConversation, r.Conversation, queueEventData("sent", it, map[string]string{"via": "followup"}))
	return reply
}

// ObserveUI takes the adapter's view of a conversation: generating or idle.
// Idle releases the next queued message unless the queue is held; after a
// turn ends, only once idleGrace has passed (observeTurn, observeIdle).
func (n *Node) ObserveUI(conv string, generating bool) {
	if conv == "" {
		return
	}
	n.observeTurn(conv, generating, "")
	n.observeIdle(conv, generating, generating)
}

// observeTurn applies one window report about conv to what the node has seen
// of its turns: running (the window shows it generating, or its composer
// status says it runs) or idle, with end what its composer status says about
// how the turn ended (adapters.TurnStopped / TurnCompleted, "" for neither).
//
// Once a report has shown it running, the first idle report that shows how
// that turn ended decides it, from any window: stopped holds the queue,
// completed lets it go. Idle reports without such a status leave it open.
// A conversation the node has not seen running since it last decided one
// (a new one, one it decided already, or one from before a restart) is not
// decided by the status it shows. The first idle report after running starts
// the grace for a stop hook that says the turn was stopped by hand: idle
// reports leave the queue alone until it has passed, then its timer tries it.
// Once the node's own network recovery shows its conversation go from idle
// to running, that recovery has started and the network card no longer
// holds the queue: the card may stay in the conversation after Resume.
// A Molten conversation's queue is held and let go only by polling Molten,
// never by these reports.
func (n *Node) observeTurn(conv string, running bool, end string) {
	if running || end == adapters.TurnStopped {
		n.cp.invalidate(hostCursor, conv)
	}
	owned := n.owned(conv)
	n.mu.Lock()
	t := n.turnLocked(conv)
	if running || t.running {
		n.ranLocked(conv)
	}
	if running {
		if !t.running {
			t.began = n.now()
			if st := n.dispatch[conv]; !owned && st != nil && st.recovery && !st.resumed {
				st.resumed, st.started = true, true
				h := n.holds[conv]
				h.network = false
				n.setHoldLocked(conv, h)
			}
		}
		t.running, t.open = true, true
		n.mu.Unlock()
		return
	}
	ended := t.running || n.generatingLocked(conv)
	t.running = false
	decided := ""
	if t.open && end != "" {
		t.open, decided = false, end
	}
	grace := 0
	if ended && n.idleGrace > 0 && !owned {
		t.grace++
		grace, t.until = t.grace, n.now().Add(n.idleGrace)
	}
	n.mu.Unlock()
	switch decided {
	case adapters.TurnStopped:
		if !owned {
			n.holdStop(conv, "stopped")
			n.originTurnEnded(hostCursor, conv, true)
		}
	case adapters.TurnCompleted:
		if !owned {
			n.releaseCompleted(conv, "")
			n.originTurnEnded(hostCursor, conv, false)
		}
		if !n.sidebarLive() {
			n.convPush(webpush.KindDone, hostCursor, conv, "")
		}
	}
	if grace > 0 {
		time.AfterFunc(n.idleGrace, func() { n.graceOver(conv, grace) })
	}
}

// observeIdle records a window's generating flag for conv; an idle report
// (running also counts a composer status that says the turn runs) tries the
// queue unless a grace is still running. A generating report shows the
// dispatched message's turn started, but not a recovery's until it has
// resumed: the reports after Try again can still be the turn that broke off.
func (n *Node) observeIdle(conv string, generating, running bool) {
	n.mu.Lock()
	n.uiGenerating[conv] = generating
	if st := n.dispatch[conv]; st != nil && generating && (!st.recovery || st.resumed) {
		st.started = true
	}
	t := n.turns[conv]
	inGrace := t != nil && n.now().Before(t.until)
	n.mu.Unlock()
	if running || inGrace || n.Queue.Len(conv) == 0 {
		return
	}
	go n.tryDispatch(conv, "idle")
}

// graceOver tries conv's queue when grace has run out, unless a later grace
// has started meanwhile; never after Close.
func (n *Node) graceOver(conv string, grace int) {
	if n.ctx.Err() != nil {
		return
	}
	n.mu.Lock()
	t := n.turns[conv]
	latest := t != nil && t.grace == grace
	n.mu.Unlock()
	if latest {
		n.tryDispatch(conv, "idle")
	}
}

// forgetUI drops the adapter's view of a conversation that is no longer on
// screen; hook state takes over again.
func (n *Node) forgetUI(conv string) {
	n.mu.Lock()
	delete(n.uiGenerating, conv)
	n.mu.Unlock()
}

// tryDispatch sends the head of a conversation's queue through the bridge
// when the conversation is idle, its queue is not held and no earlier
// dispatch (or network recovery) is still pending. It takes the same line as
// conversation.send and the automatic 继续, so nothing else is typed into the
// conversation from popping the head to the end of its send. While a quota
// or billing card is shown in any window only a client's send (trigger
// "send") does: one message per send. A head the bridge did not answer for
// in time may have gone out, so it is not put back: the clients are told and
// the queue waits for a person.
func (n *Node) tryDispatch(conv, trigger string) {
	if n.owned(conv) {
		n.retagMoltenQueue(conv)
		return
	}
	// most triggers find nothing to send; they need not wait in line for that
	if n.ctx.Err() != nil || !n.dispatchable(conv) {
		return
	}
	done, _, err := n.lineUp(n.ctx, conv)
	if err != nil {
		return
	}
	defer done()
	n.dispatchMu.Lock()
	defer n.dispatchMu.Unlock()
	if n.ctx.Err() != nil || !n.dispatchable(conv) {
		return
	}
	if trigger != "send" && n.quotaOrBillingShown() {
		return
	}
	s := n.sender()
	if s == nil {
		return
	}
	it, ok, err := n.Queue.Pop(conv)
	if err != nil || !ok {
		return
	}
	pics, perr := n.queuedPictures(hostCursor, it)
	if perr != nil {
		n.log.Warn("queue item dropped: an attached picture is gone", "conversation", conv, "item", it.ID)
		n.emitQueue(conv)
		n.EmitData(protocol.EventConversation, conv, queueEventData("failed", it, map[string]string{"reason": "attachment_gone", "via": "bridge"}))
		go n.tryDispatch(conv, "idle")
		return
	}
	images := bridgeImages(pics)
	n.beginBusy()
	defer n.endBusy()
	at := n.now()
	n.markDispatched(conv, "")
	n.emitQueue(conv)
	ctx, cancel := context.WithTimeout(n.ctx, 30*time.Second)
	defer cancel()
	err = n.bridgeTurn(ctx, s, conv, it.Text, it.Model, it.Effort, it.Fast, images)
	if err != nil {
		n.clearDispatched(conv)
		if errors.Is(err, errSendUnanswered) {
			n.log.Warn("queue dispatch unanswered: not sent again", "conversation", conv, "item", it.ID, "trigger", trigger)
			n.setStopHold(conv, "uncertain", "", at)
			n.EmitData(protocol.EventConversation, conv, queueEventData("failed", it, map[string]string{"reason": "uncertain", "via": "bridge"}))
			return
		}
		if len(images) > 0 && (errors.Is(err, errAttachUnsupported) || bridgeRefused(err) && strings.Contains(err.Error(), "picture")) {
			// no window here takes the pictures: trying again cannot help either
			n.log.Warn("queue item dropped: its pictures were refused", "conversation", conv, "item", it.ID)
			n.emitQueue(conv)
			n.EmitData(protocol.EventConversation, conv, queueEventData("failed", it, map[string]string{"reason": "attachment_unsupported", "via": "bridge"}))
			go n.tryDispatch(conv, "idle")
			return
		}
		if (it.Model != "" || it.Effort != "" || it.Fast != nil) && bridgeRefused(err) {
			// trying again cannot help, and it would hold the rest of the queue
			n.log.Warn("queue item dropped: its model or effort was refused", "conversation", conv, "item", it.ID, "err", err.Error())
			n.emitQueue(conv)
			n.EmitData(protocol.EventConversation, conv, queueEventData("failed", it, map[string]string{"reason": "model_refused", "via": "bridge"}))
			go n.tryDispatch(conv, "idle")
			return
		}
		n.mu.Lock()
		if n.dispatchFailures == nil {
			n.dispatchFailures = map[string]string{}
		}
		failure := it.ID + ":" + err.Error()
		fresh := n.dispatchFailures[conv] != failure
		n.dispatchFailures[conv] = failure
		n.mu.Unlock()
		if fresh {
			n.log.Warn("queue dispatch failed", "conversation", conv, "item", it.ID, "err", err.Error())
		}
		_ = n.Queue.Requeue(conv, it)
		n.emitQueue(conv)
		return
	}
	n.mu.Lock()
	delete(n.dispatchFailures, conv)
	n.mu.Unlock()
	n.log.Info("queue dispatched", "conversation", conv, "item", it.ID, "via", "bridge", "trigger", trigger)
	n.EmitData(protocol.EventConversation, conv, queueEventData("sent", it, map[string]string{"via": "bridge"}))
}

// bridgeTurn starts a turn of conv with text through the bridge: the
// window's own send, or the one that takes Fast and pictures when the
// message has either.
func (n *Node) bridgeTurn(ctx context.Context, s Sender, conv, text, model, effort string, fast *bool, images []bridgeImage) error {
	if fast != nil || len(images) > 0 {
		return n.br.sendTurn(ctx, conv, text, model, effort, fast, images)
	}
	return s.Send(ctx, conv, text, model, effort)
}

// A message queued behind a turn only the script has seen (an agent out of
// sight, no hook to tell of its end) tries again every busyPoll, for at most
// busyPollFor; one poller per conversation.
const (
	busyPoll    = 15 * time.Second
	busyPollFor = 30 * time.Minute
)

func (n *Node) pollBusy(conv string) {
	n.mu.Lock()
	if n.busyPolls[conv] {
		n.mu.Unlock()
		return
	}
	if n.busyPolls == nil {
		n.busyPolls = map[string]bool{}
	}
	n.busyPolls[conv] = true
	n.mu.Unlock()
	defer func() {
		n.mu.Lock()
		delete(n.busyPolls, conv)
		n.mu.Unlock()
	}()
	until := time.Now().Add(busyPollFor)
	for time.Now().Before(until) && n.Queue.Len(conv) > 0 {
		select {
		case <-n.ctx.Done():
			return
		case <-time.After(busyPoll):
		}
		n.tryDispatch(conv, "idle")
	}
}

// dispatchable reports whether conv's queue has a head the idle or stop
// trigger may send now.
func (n *Node) dispatchable(conv string) bool {
	return n.Queue.Len(conv) > 0 && n.cursorHead(conv) && !n.Generating(conv) && !n.cursorAsking(conv) && !n.cursorHasQueued(conv) && !n.held(conv) && n.mayDispatch(conv)
}

func (n *Node) mayDispatch(conv string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	st := n.dispatch[conv]
	return st == nil || st.started || n.now().Sub(st.at) > awaitTurn
}

// markDispatched records a client message going into conv; it starts a new
// turn, so the automatic recovery budget starts over, and so does the count
// of automatic attempts in a row.
func (n *Node) markDispatched(conv, generation string) {
	n.mu.Lock()
	n.dispatch[conv] = &dispatchState{at: n.now(), generation: generation}
	n.newTurnLocked(conv)
	n.ranLocked(conv)
	n.ar.reset(conv)
	n.mu.Unlock()
}

// reserveDispatch takes conv's dispatch slot and does not start a turn.
// acceptDispatch records the turn once the send has been accepted, so a
// refusal can drop the slot and leave the conversation as it was.
func (n *Node) reserveDispatch(conv, generation string) *dispatchState {
	st := &dispatchState{at: n.now(), generation: generation}
	n.mu.Lock()
	n.dispatch[conv] = st
	n.mu.Unlock()
	return st
}

// renewDispatch starts the wait of the reserved slot st over. A slot whose
// turn has been seen meanwhile, or that is no longer conv's (it is gone, or
// another send or a recovery has taken its place), is left as it is.
func (n *Node) renewDispatch(conv string, st *dispatchState) {
	n.mu.Lock()
	if st != nil && n.dispatch[conv] == st && !st.started {
		st.at = n.now()
	}
	n.mu.Unlock()
}

// dropDispatch gives the reserved slot st back while it is still conv's.
func (n *Node) dropDispatch(conv string, st *dispatchState) {
	n.mu.Lock()
	if st != nil && n.dispatch[conv] == st {
		delete(n.dispatch, conv)
	}
	n.mu.Unlock()
}

func (n *Node) acceptDispatch(conv string) {
	n.mu.Lock()
	n.newTurnLocked(conv)
	n.ranLocked(conv)
	n.ar.reset(conv)
	n.mu.Unlock()
}

func (n *Node) clearDispatched(conv string) {
	n.mu.Lock()
	delete(n.dispatch, conv)
	n.mu.Unlock()
}

// markRecovering records a network recovery (Resume, Try again or 继续)
// going into conv. Like a dispatched message it makes the queue wait until
// the turn it resumes has been seen running or ending (a window: going from
// idle to running after the mark), so the head never races it; the recovery
// belongs to the interrupted turn, which keeps its recovery budget.
func (n *Node) markRecovering(conv string) {
	n.cp.invalidate(hostCursor, conv)
	if conv == "" {
		return
	}
	n.mu.Lock()
	n.dispatch[conv] = &dispatchState{at: n.now(), recovery: true}
	n.mu.Unlock()
}

// turnStarted / turnEnded feed hook signals into the dispatch state: any
// sign of the dispatched message's own turn releases the next one. Any stop
// after a recovery ends the resumed turn (or the interrupted one, whose
// error status then holds the queue by itself).
func (n *Node) turnStarted(conv string) {
	n.cp.invalidate(hostCursor, conv)
	n.mu.Lock()
	if st := n.dispatch[conv]; st != nil {
		st.started = true
	}
	n.mu.Unlock()
}

func (n *Node) turnEnded(conv, generation string) {
	n.mu.Lock()
	if st := n.dispatch[conv]; st != nil && (st.recovery || (st.generation != "" && generation != "" && generation != st.generation)) {
		st.started = true
	}
	n.mu.Unlock()
}

type queueEntry struct {
	ItemID     string `json:"item_id"`
	Preview    string `json:"preview"`
	Text       string `json:"text,omitempty"`
	EnqueuedAt int64  `json:"enqueued_at"`
	Model      string `json:"model,omitempty"`
	Share      string `json:"share,omitempty"`
}

func entries(items []queue.Item) []queueEntry {
	return entriesOf(items, "")
}

// entriesOf is the wire shape of a queue: preview on every row, and Text
// only on the item named by fullItem (queue.list {full_item}).
func entriesOf(items []queue.Item, fullItem string) []queueEntry {
	out := make([]queueEntry, 0, len(items))
	for _, it := range items {
		e := queueEntry{ItemID: it.ID, Preview: it.Preview(), EnqueuedAt: it.EnqueuedAt, Model: it.Model, Share: it.Share}
		if fullItem != "" && it.ID == fullItem {
			e.Text = it.Text
		}
		out = append(out, e)
	}
	return out
}

func queueEventData(action string, it queue.Item, extra map[string]string) map[string]string {
	m := map[string]string{"type": "queue", "action": action, "item_id": it.ID}
	if it.Share != "" {
		m["share"] = it.Share
	}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

func (n *Node) emitQueue(conv string) {
	if n.Queue.Len(conv) > 0 {
		n.cp.invalidate(n.queuePushHost(conv), conv)
	}
	if n.cursorHasQueued(conv) {
		n.cp.invalidate(hostCursor, conv)
	}
	v := n.queueView(conv)
	n.rememberQueueFace(conv, queueFaceKey(v.State))
	n.EmitData(protocol.EventQueueChanged, conv, v)
}

func (n *Node) queueArgs(args json.RawMessage) (conv, item string, position int, err error) {
	var a struct {
		ID           string `json:"id"`
		Conversation string `json:"conversation"`
		ItemID       string `json:"item_id"`
		Position     int    `json:"position"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return "", "", 0, err
	}
	conv = a.ID
	if conv == "" {
		conv = a.Conversation
	}
	if conv == "" {
		return "", "", 0, protocol.NewError(protocol.CodeBadRequest, "id required")
	}
	return conv, a.ItemID, a.Position, nil
}

func (n *Node) queueResult(conv string, items []queue.Item, err error, withCursor bool) (any, error) {
	if errors.Is(err, queue.ErrNoItem) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "no such queue item")
	}
	if errors.Is(err, queue.ErrBadText) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "text must be non-empty, at most 64 KiB")
	}
	if err != nil {
		n.log.Error("queue update", "err", err.Error())
		return nil, protocol.NewError(protocol.CodeInternal, "queue unavailable")
	}
	n.emitQueue(conv)
	return n.queueReply(conv, withCursor), nil
}

// queueWantsCursor is true when the caller asked for Cursor's own rows
// beside tether's. Older pages and CLIs omit it and still get the array.
func queueWantsCursor(args json.RawMessage) bool {
	var a struct {
		WithCursor bool `json:"with_cursor"`
	}
	_ = json.Unmarshal(args, &a)
	return a.WithCursor
}

func (n *Node) queueReply(conv string, withCursor bool) any {
	return n.queueReplyOf(conv, withCursor, "")
}

func (n *Node) queueReplyOf(conv string, withCursor bool, fullItem string) any {
	if withCursor {
		return n.queueViewOf(conv, fullItem)
	}
	return entriesOf(n.Queue.List(conv), fullItem)
}

func queueFullItem(args json.RawMessage) string {
	var a struct {
		FullItem string `json:"full_item"`
	}
	_ = json.Unmarshal(args, &a)
	return a.FullItem
}

func (n *Node) queueList(ctx context.Context, caller Caller, args json.RawMessage) (any, error) {
	conv, _, _, err := n.queueArgs(args)
	if err != nil {
		return nil, err
	}
	full := queueFullItem(args)
	if full != "" {
		if !validConv(conv) {
			return nil, protocol.NewError(protocol.CodeBadRequest, "invalid conversation id")
		}
		if !queuedID.MatchString(full) {
			return nil, protocol.NewError(protocol.CodeBadRequest, "no such queue item")
		}
	}
	if queueWantsCodex(args) {
		return n.codexQueueList(ctx, caller, conv, full)
	}
	return n.queueReplyOf(conv, queueWantsCursor(args), full), nil
}

func (n *Node) queuePrioritize(ctx context.Context, caller Caller, args json.RawMessage) (any, error) {
	conv, item, _, err := n.queueArgs(args)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(item, codexQueuePrefix) && queueWantsCodex(args) {
		return n.codexQueueChange(ctx, caller, conv, codex.QueueRequest{ID: item, Action: "move", Position: 1})
	}
	if err := n.refuseMoltenComputerEdit(ctx, conv, item); err != nil {
		return nil, err
	}
	if n.cursorQueuedWindow(conv, item) != nil {
		return nil, protocol.NewError(protocol.CodeBadRequest, "queued in Cursor on the computer: only delete")
	}
	items, err := n.Queue.Prioritize(conv, item)
	return n.queueResult(conv, items, err, queueWantsCursor(args))
}

func (n *Node) queueMove(ctx context.Context, caller Caller, args json.RawMessage) (any, error) {
	conv, item, pos, err := n.queueArgs(args)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(item, codexQueuePrefix) && queueWantsCodex(args) {
		return n.codexQueueChange(ctx, caller, conv, codex.QueueRequest{ID: item, Action: "move", Position: pos})
	}
	if err := n.refuseMoltenComputerEdit(ctx, conv, item); err != nil {
		return nil, err
	}
	if n.cursorQueuedWindow(conv, item) != nil {
		return nil, protocol.NewError(protocol.CodeBadRequest, "queued in Cursor on the computer: only delete")
	}
	items, err := n.Queue.Move(conv, item, pos)
	return n.queueResult(conv, items, err, queueWantsCursor(args))
}

func (n *Node) queueCancel(ctx context.Context, caller Caller, args json.RawMessage) (any, error) {
	conv, item, _, err := n.queueArgs(args)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(item, codexQueuePrefix) && queueWantsCodex(args) {
		return n.codexQueueChange(ctx, caller, conv, codex.QueueRequest{ID: item, Action: "cancel"})
	}
	if skip, queued, err := n.moltenComputerItem(ctx, conv, item); err != nil {
		return nil, err
	} else if !skip {
		if !queued {
			return nil, protocol.NewError(protocol.CodeBadRequest, "no such queue item")
		}
		res, err := n.cancelMoltenTurn(ctx, conv, item)
		if err == nil && queueWantsCursor(args) {
			return n.queueView(conv), nil
		}
		return res, err
	}
	if w := n.cursorQueuedWindow(conv, item); w != nil {
		if !validConv(conv) || !queuedID.MatchString(item) {
			return nil, protocol.NewError(protocol.CodeBadRequest, "no such queue item")
		}
		return n.cancelCursorQueued(ctx, conv, item, w, queueWantsCursor(args))
	}
	items, err := n.Queue.Cancel(conv, item)
	return n.queueResult(conv, items, err, queueWantsCursor(args))
}

func (n *Node) queueEdit(ctx context.Context, caller Caller, args json.RawMessage) (any, error) {
	conv, item, _, err := n.queueArgs(args)
	if err != nil {
		return nil, err
	}
	if !validConv(conv) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "invalid conversation id")
	}
	if !queuedID.MatchString(item) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "no such queue item")
	}
	var a struct {
		Text     string  `json:"text"`
		Expected *string `json:"expected_text"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if strings.TrimSpace(a.Text) == "" || strings.ContainsRune(a.Text, 0) || len(a.Text) > queue.MaxText || !utf8.ValidString(a.Text) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "text must be non-empty, at most 64 KiB")
	}
	if strings.HasPrefix(item, codexQueuePrefix) && queueWantsCodex(args) {
		if a.Expected == nil {
			return nil, protocol.NewError(protocol.CodeBadRequest, "queue message changed during edit")
		}
		return n.codexQueueChange(ctx, caller, conv, codex.QueueRequest{ID: item, Action: "edit", Text: a.Text, Expected: *a.Expected})
	}
	if err := n.refuseMoltenComputerEdit(ctx, conv, item); err != nil {
		return nil, err
	}
	if n.cursorQueuedWindow(conv, item) != nil {
		return nil, protocol.NewError(protocol.CodeBadRequest, "queued in Cursor on the computer: only delete")
	}
	items, err := n.Queue.EditIfCurrent(conv, item, a.Text, a.Expected)
	if errors.Is(err, queue.ErrEditConflict) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "queue message changed during edit")
	}
	return n.queueResult(conv, items, err, queueWantsCursor(args))
}

// queueResume releases a stop hold and tries the head now. It does not
// answer a question or an approval.
func (n *Node) queueResume(_ context.Context, _ Caller, args json.RawMessage) (any, error) {
	conv, _, _, err := n.queueArgs(args)
	if err != nil {
		return nil, err
	}
	if !validConv(conv) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "invalid conversation id")
	}
	n.resumeQueue(conv)
	return n.queueReply(conv, queueWantsCursor(args)), nil
}

// frontConversation requires a focused window for an implicit mutation.
// With no bridge, the historical fallback still supports hook-only queueing.
func (n *Node) frontConversation(ctx context.Context) (string, *bridgeConn, error) {
	if n.br.Connected() {
		c := n.br.focused()
		if c == nil {
			return "", nil, protocol.NewError(protocol.CodeUnavailable, "no Cursor window has unambiguous focus; give a conversation id or focus its window")
		}
		if id := c.snapshot().Active; id != "" {
			return id, c, nil
		}
		return "", nil, protocol.NewError(protocol.CodeUnavailable, "the focused Cursor window has no conversation")
	}
	id, _ := n.activeConversation(ctx)
	return id, nil, nil
}

// activeConversation is the conversation in front: from the bridge when it
// reports one, else the most recently updated conversation in state.vscdb.
func (n *Node) activeConversation(ctx context.Context) (id, source string) {
	n.mu.Lock()
	active := n.uiActive
	n.mu.Unlock()
	if active != "" {
		return active, "bridge"
	}
	if id := n.latestConversation(ctx); id != "" {
		return id, "db-latest"
	}
	return "", ""
}

func validConv(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for i, r := range id {
		ok := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || (i > 0 && (r == '-' || r == '_'))
		if !ok {
			return false
		}
	}
	return true
}
