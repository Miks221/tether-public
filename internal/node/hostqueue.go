package node

// The send queue of Codex, Kiro, DSH and Antigravity conversations. A message sent to one
// of them while it is in a turn waits in the store Cursor's queue uses
// (internal/queue, the item records its host), and goes out through that
// app's own send path when the app reports the turn ended: one item per
// turn end, after hostSettle. A turn stopped by hand or failed holds the
// queue (the store's .hold marker, as Cursor's stop hold); a client's next
// send to the conversation, or a later turn that ends normally, lets it go.
// From the moment an app's own state says a turn ended until the node has
// judged how (hostEnd, codexEnd, kiroJudgeEnd, kiroPromptEnded), nothing
// releases that queue: the end is marked (hostQueue.ending) when it is seen,
// atomically with the app's flag, and a client's send in that window makes
// the end not hold. A stop made through tether (*.interrupt) holds at once
// and decides the next end itself (hostInterrupted).
// A delivery that got no answer in time is not sent again and not put back.
// The node never sends to an app while that app is in a turn: every release
// needs a positive reading that the conversation is idle (hostReading), so a
// queue whose app is unreachable waits, and after a restart the sweep
// releases a queue that is not held once such a reading comes. Holds,
// queue.* and queue.changed are Cursor's (hold.go, send.go); what is
// Cursor-only (cards, the patch bridge, hooks, window focus) stays there.

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Miks221/tether-public/internal/codex"
	"github.com/Miks221/tether-public/internal/kiro"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/queue"
	"github.com/Miks221/tether-public/internal/webpush"
)

const (
	hostCodex       = "codex"
	hostKiro        = "kiro"
	hostDSH         = "dsh"
	hostAntigravity = "antigravity"

	defaultHostSettle = time.Second     // after a turn ends, before its queue is tried
	hostRetry         = time.Minute     // after a failed delivery, before a sweep tries that queue again
	hostDeliverBudget = codexSendBudget // one release: the reading and the delivery
)

// hostSweepEvery is the wait between looks at every queue that is not held.
var hostSweepEvery = 5 * time.Second

// queueNudgeAfter is how long a held or waiting queue may sit, with someone
// to tell, before one push. A turn that is still generating does not count.
var queueNudgeAfter = 2 * time.Minute

// hostReading is what a host says about a conversation right now.
type hostReading int

const (
	readingUnknown hostReading = iota // no reading: the app is unreachable, or its records cannot be read
	readingBusy                       // in a turn, waiting on a question or approval in one, or a delivery is in flight
	readingIdle
)

var (
	// errHostBusy: the app turned out to be in a turn at delivery; the item
	// goes back to the head.
	errHostBusy = errors.New("the conversation is in a turn")
	// errHostUncertain: the app did not answer in time and the message may
	// have gone out.
	errHostUncertain = errors.New("the app did not answer in time")
	errCodexQueued   = errors.New("accepted into the Codex desktop queue")
)

// queueHost is one app's side of the queue.
type queueHost struct {
	name    string // queue.Item.Host
	via     string // the channel named in queue events
	read    func(n *Node, ctx context.Context, conv string) hostReading
	deliver func(n *Node, ctx context.Context, conv string, it queue.Item) error
	stopped func(reason string) bool // the reason the app gave for a turn's end means it was stopped by hand or failed
}

// queueHosts is set in init: the delivery code leads back to it.
var queueHosts map[string]*queueHost

func init() {
	queueHosts = map[string]*queueHost{
		hostCodex: {name: hostCodex, via: "codex-ipc", read: (*Node).codexReading, deliver: (*Node).codexQueueDeliver,
			stopped: func(r string) bool { return r == "aborted" || r == "error" }},
		hostKiro: {name: hostKiro, via: "kiro-agent", read: (*Node).kiroReading, deliver: (*Node).kiroQueueDeliver,
			stopped: func(r string) bool { return r == "cancelled" || r == "error" || r == "refusal" }},
		hostDSH: {name: hostDSH, via: "dsh-bridge", read: (*Node).dshReading, deliver: (*Node).dshQueueDeliver,
			stopped: func(r string) bool { return r == "aborted" || r == "interrupted" || r == "error" || r == "blocked" }},
		hostAntigravity: {name: hostAntigravity, via: "antigravity-hub", read: (*Node).agReading, deliver: (*Node).agQueueDeliver,
			stopped: func(r string) bool { return r == "user_canceled" || r == "interrupted" || r == "error" }},
		hostCursorMolten: {name: hostCursorMolten, via: "molten-daemon", read: (*Node).moltenReading, deliver: (*Node).moltenQueueDeliver,
			stopped: func(r string) bool { return r == "interrupted" || r == "failed" }},
	}
}

// hostQueue is the node's bookkeeping for these queues.
type hostQueue struct {
	settle time.Duration

	// judgeMu: a turn end's judgement (from marking it judged back to its
	// hold) and a client's send (from its mark to its release) take turns,
	// so a send never ends up behind a hold of an earlier stop.
	judgeMu   sync.Mutex
	handbacks map[string]bool

	mu        sync.Mutex
	awaiting  map[string]time.Time // conversations a delivery went into, until its turn shows
	trying    map[string]bool      // conversations a sweep's try runs for
	failures  map[string]string    // last failed item and reason, for warning deduplication
	retryAt   map[string]time.Time // after a failed delivery, sweeps leave the queue alone until then
	kiroEnds  map[string]string    // Kiro: the last turn whose end decided the queue
	ending    map[string]*openEnd  // turn ends an app reported that are not judged yet
	began     map[string]time.Time // when an app last reported a turn of the conversation running
	stopMarks map[string]stopMark  // a stop made through tether, for the next end
	owed      map[string]int       // Kiro: window ends seen while tether's prompt ran; its return judges them
	rpcEnded  map[string]bool      // Kiro: the prompt's return judged the turn; the window's end of it is the same end
	ends      uint64               // turn ends judged so far, of every conversation
	lastEnd   map[string]uint64    // ends when a turn end of the conversation was last judged
	faceKey   map[string]string    // last queue face told to clients, "h:…" or "w:…"
	faceTold  map[string]bool      // the 2-minute push for the current face has gone
	wait      map[string]queueWait // when the current waiting face started
	closed    bool
	runs      sync.WaitGroup // tries and settle waits; Close waits for them
}

// queueWait is when a conversation's queue started waiting on ask, a turn
// or an unreachable Molten, for the face's since and the one push.
type queueWait struct {
	kind string
	at   time.Time
}

// openEnd counts the ends of one conversation that wait to be judged; sent
// is set when a client sent to it meanwhile, so they do not hold. at is when
// the first of them was seen: a sweep that still finds it after
// queueNudgeAfter makes that wait visible instead of leaving it silent.
type openEnd struct {
	n    int
	sent bool
	at   time.Time
}

// stopMark is what a stop made through tether says about the next end.
type stopMark int

const (
	stopHold stopMark = iota + 1 // the turn was stopped by hand: its end holds the queue, whatever the app calls it
	stopSent                     // a client sent after the stop: its end lets the queue go
)

// maxHostMarks bounds the per-conversation maps that are not emptied by
// themselves.
const maxHostMarks = 4096

// inFlight reports a delivery the queue has handed to a host and not yet
// seen end, or a sweep that is trying one now. A queue that only has
// items waiting is idle: nothing is in the host yet.
func (q *hostQueue) inFlight() bool {
	if q == nil {
		return false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.awaiting) > 0 || len(q.trying) > 0
}

func newHostQueue() *hostQueue {
	return &hostQueue{
		handbacks: map[string]bool{},
		settle:    defaultHostSettle,
		awaiting:  map[string]time.Time{}, trying: map[string]bool{}, failures: map[string]string{},
		retryAt: map[string]time.Time{}, kiroEnds: map[string]string{}, ending: map[string]*openEnd{},
		began: map[string]time.Time{}, stopMarks: map[string]stopMark{}, owed: map[string]int{}, rpcEnded: map[string]bool{},
		lastEnd: map[string]uint64{}, faceKey: map[string]string{}, faceTold: map[string]bool{}, wait: map[string]queueWait{},
	}
}

// endSeenLocked marks an end of conv as seen and not judged; q.mu held.
func (q *hostQueue) endSeenLocked(conv string) {
	e := q.ending[conv]
	if e == nil {
		e = &openEnd{at: time.Now()}
		q.ending[conv] = e
	} else if e.at.IsZero() {
		e.at = time.Now()
	}
	e.n++
}

func (q *hostQueue) endSeen(conv string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.endSeenLocked(conv)
}

// endJudgedLocked takes n marks of conv off; q.mu held.
func (q *hostQueue) endJudgedLocked(conv string, n int) {
	if e := q.ending[conv]; e != nil {
		if e.n -= n; e.n <= 0 {
			delete(q.ending, conv)
		}
	}
}

func (q *hostQueue) endJudged(conv string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.endJudgedLocked(conv, 1)
}

// judging: an end of conv waits to be judged; nothing releases its queue.
func (q *hostQueue) judging(conv string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.ending[conv] != nil
}

// sentDuringEnd: a client sent to conv while an end of it waits.
func (q *hostQueue) sentDuringEnd(conv string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	e := q.ending[conv]
	return e != nil && e.sent
}

// beganLocked records that the app reported a turn of conv running at at:
// a stop through tether from before it no longer concerns the next end, nor
// does a Kiro prompt's return; q.mu held.
func (q *hostQueue) beganLocked(conv string, at time.Time) {
	if len(q.began) >= maxHostMarks {
		clear(q.began)
	}
	q.began[conv] = at
	delete(q.stopMarks, conv)
	delete(q.rpcEnded, conv)
}

func (q *hostQueue) turnBegan(conv string, at time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.beganLocked(conv, at)
}

// goRun runs f unless the node is closing; false when it did not.
func (q *hostQueue) goRun(f func()) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return false
	}
	q.runs.Add(1)
	go func() {
		defer q.runs.Done()
		f()
	}()
	return true
}

func (q *hostQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	done := make(chan struct{})
	go func() { q.runs.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
	}
}

// mayDeliver applies the wait after a delivery: until its turn has shown (a
// busy reading, or an end seen after it) or awaitTurn has passed, the next
// item waits even if the conversation reads idle.
func (q *hostQueue) mayDeliver(conv string, r hostReading, edge, now time.Time) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	at, ok := q.awaiting[conv]
	if !ok {
		return true
	}
	if r == readingBusy || edge.After(at) || now.Sub(at) > awaitTurn {
		delete(q.awaiting, conv)
		return true
	}
	return false
}

// turnSeen: a turn of conv was seen ending, so a delivery recorded before it
// no longer waits for its turn to show, nor does one still being delivered
// (a Kiro turn can end before its start is answered; delivered). Before is
// the order of these calls, not the clock: the clock can read the same
// instant for a delivery and the end of its turn (on Windows it moves every
// 0.5 to 15.6 ms).
func (q *hostQueue) turnSeen(conv string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.awaiting, conv)
	if len(q.lastEnd) >= maxHostMarks {
		clear(q.lastEnd)
	}
	q.ends++
	q.lastEnd[conv] = q.ends
}

// endMark is the count of turn ends judged so far, taken when a delivery
// starts (delivered).
func (q *hostQueue) endMark() uint64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.ends
}

// awaitingTurn: a delivery went into conv and its turn has not shown yet
// (within awaitTurn), so a client's send is queued behind it rather than
// sent into the same moment.
func (q *hostQueue) awaitingTurn(conv string, now time.Time) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	at, ok := q.awaiting[conv]
	return ok && now.Sub(at) <= awaitTurn
}

// delivered records a delivery into conv that started at mark (endMark): the
// next item waits for its turn to show, unless an end of conv has been seen
// since (that turn already ended).
func (q *hostQueue) delivered(conv string, mark uint64, now time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.lastEnd[conv] <= mark {
		q.awaiting[conv] = now
	}
	delete(q.failures, conv)
	delete(q.retryAt, conv)
}

func sendSource(c Caller) string {
	if c.Remote {
		return c.Device
	}
	return "local"
}

// queueHostOf is the host of conv's queue head; nil when the queue is empty
// or the head is Cursor's.
func (n *Node) queueHostOf(conv string) *queueHost {
	q := n.Queue.List(conv)
	if len(q) == 0 {
		return nil
	}
	return queueHosts[q[0].Host]
}

// cursorHead: conv's queue is empty or its head is Cursor's; Cursor's
// dispatch leaves the other apps' items alone.
func (n *Node) cursorHead(conv string) bool {
	q := n.Queue.List(conv)
	return len(q) == 0 || q[0].Host == ""
}

// hostEnqueue adds a client's message for host to conv's queue and answers
// its position, as conversation.send does; kick tries a release at once (the
// conversation is idle and others were already waiting).
func (n *Node) hostEnqueue(host, conv, text, model, effort, source, share string, fast *bool, attachments []string, kick bool) (any, error) {
	it, pos, err := n.Queue.EnqueueAttached(host, conv, text, source, model, effort, share, fast, attachments, n.now())
	if errors.Is(err, queue.ErrBadConv) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "invalid conversation id")
	}
	if err != nil {
		n.log.Error("queue enqueue", "err", err.Error())
		return nil, protocol.NewError(protocol.CodeInternal, "queue unavailable")
	}
	n.log.Info("queued", "conversation", conv, "host", host, "item", it.ID, "position", pos, "source", source)
	n.emitQueue(conv)
	if kick {
		n.hq.goRun(func() { n.hostTry(conv, "send", time.Time{}) })
	}
	return map[string]any{"queued": true, "item_id": it.ID, "position": pos}, nil
}

// hostTurnEnded applies the judgement of a turn end of conv that host
// reported; stopped when it was stopped by hand or failed. A stop made
// through tether since the turn began decides instead (stopMarks). Stopped
// holds the queue; a normal end lets a hold go that was set before this turn
// began (as releaseCompleted for Cursor) and, after the settle time,
// releases the head. Callers hold hq.judgeMu.
func (n *Node) hostTurnEnded(host, conv string, stopped bool) {
	n.hostTurnEndedAs(host, conv, stopped, "end")
}

func (n *Node) hostTurnEndedAs(host, conv string, stopped bool, trigger string) {
	n.hostTurnEndedWord(host, conv, stopped, "stopped", trigger)
}

// hostTurnEndedWord is hostTurnEndedAs with the stop word the page shows.
// An empty word is stopped. A word outside the five the page knows becomes
// stopped in setStopHold.
func (n *Node) hostTurnEndedWord(host, conv string, stopped bool, word, trigger string) {
	at := n.now()
	n.hq.turnSeen(conv)
	n.hq.mu.Lock()
	switch n.hq.stopMarks[conv] {
	case stopHold:
		stopped = true
	case stopSent:
		stopped = false
	}
	delete(n.hq.stopMarks, conv)
	n.hq.mu.Unlock()
	if stopped {
		pushHost := host
		if host == hostCursorMolten {
			pushHost = hostCursor
		}
		n.cp.invalidate(pushHost, conv)
	}
	if host == hostCursorMolten {
		n.originTurnEnded(hostCursor, conv, stopped)
	} else {
		n.originTurnEnded(host, conv, stopped)
	}
	if h := n.queueHostOf(conv); h == nil || h.name != host {
		return
	}
	if stopped {
		if word == "" {
			word = "stopped"
		}
		n.setStopHold(conv, word, "", at)
		return
	}
	n.releaseEarlierStop(conv)
	n.hq.goRun(func() {
		if sleepCtx(n.ctx, n.hq.settle) {
			n.hostTry(conv, trigger, at)
		}
	})
}

// hostEnd judges a turn end of conv that was marked when host reported it
// (hq.endSeen), and takes the mark off once the queue is held or let go. A
// client's send while it waited makes it not hold.
func (n *Node) hostEnd(host, conv string, stopped bool) { n.hostEndAs(host, conv, stopped, "end") }

// hostEndWord is hostEnd with the stop word a failed or interrupted end
// carries. A completed end ignores the word.
func (n *Node) hostEndWord(host, conv string, stopped bool, word string) {
	n.hq.judgeMu.Lock()
	defer n.hq.judgeMu.Unlock()
	if n.hq.sentDuringEnd(conv) {
		stopped = false
	}
	n.hostTurnEndedWord(host, conv, stopped, word, "end")
	n.hq.endJudged(conv)
}

// hostEndAs is hostEnd for an end that releases with trigger: "end" for the
// end of a turn, "idle" for one the judge cannot pin to a turn (it keeps to
// the back-off after a failed delivery).
func (n *Node) hostEndAs(host, conv string, stopped bool, trigger string) {
	n.hq.judgeMu.Lock()
	defer n.hq.judgeMu.Unlock()
	if n.hq.sentDuringEnd(conv) {
		stopped = false
	}
	n.hostTurnEndedAs(host, conv, stopped, trigger)
	n.hq.endJudged(conv)
}

// clientSend is what a client's send to a Codex, Kiro or DSH conversation
// does to its queue before anything else: an end still waiting to be judged
// will not hold, a stop made through tether no longer decides the next end,
// and any hold goes.
func (n *Node) clientSend(conv string) {
	n.hq.judgeMu.Lock()
	defer n.hq.judgeMu.Unlock()
	n.clientSendLocked(conv)
}

func (n *Node) clientSendLocked(conv string) {
	n.hq.mu.Lock()
	if e := n.hq.ending[conv]; e != nil {
		e.sent = true
	}
	if _, ok := n.hq.stopMarks[conv]; ok {
		n.hq.stopMarks[conv] = stopSent
	}
	n.hq.mu.Unlock()
	n.release(conv)
}

// hostInterrupted: the app accepted a stop of conv's turn made through
// tether. The next end of that conversation is that turn's end, whatever
// the app calls it: it holds the queue unless a client sends first. While
// the turn runs (running) and items wait, the queue is held right away.
func (n *Node) hostInterrupted(conv string, running bool) {
	n.hq.judgeMu.Lock()
	defer n.hq.judgeMu.Unlock()
	n.hq.mu.Lock()
	if len(n.hq.stopMarks) >= maxHostMarks {
		clear(n.hq.stopMarks)
	}
	n.hq.stopMarks[conv] = stopHold
	n.hq.mu.Unlock()
	if running && n.queueHostOf(conv) != nil {
		n.setStopHold(conv, "interrupted", "", n.now())
	}
}

// releaseEarlierStop lets a stop hold go that was set before the turn that
// just ended normally began: one an earlier run of the node left, a stopped
// turn before this one, or a delivery that went unanswered and whose turn
// has now ended. A hold set during the turn (a stop through tether, or
// another report of the same stopped turn) stays.
func (n *Node) releaseEarlierStop(conv string) {
	n.hq.mu.Lock()
	began := n.hq.began[conv]
	n.hq.mu.Unlock()
	n.holdMu.Lock()
	n.mu.Lock()
	h, ok := n.holds[conv]
	if !ok || !h.stop || !h.stopAt.IsZero() && !h.stopAt.Before(began) {
		n.mu.Unlock()
		n.holdMu.Unlock()
		return
	}
	delete(n.holds, conv)
	n.mu.Unlock()
	if err := n.Queue.Unhold(conv); err != nil {
		n.log.Warn("stop hold not cleared", "conversation", conv, "err", err.Error())
	}
	n.holdMu.Unlock()
	if n.Queue.Len(conv) > 0 {
		n.publishQueueFace(conv)
	}
}

// hostTry delivers the head of conv's queue through its host when the
// queue is not held, no turn end of it waits to be judged, the host reads
// the conversation idle and no earlier delivery is still waiting for its
// turn to show. edge is when the turn end that triggered it was seen (zero
// for a sweep or a client's send). It takes the conversation's send line
// (send.go), so nothing else is sent into the conversation from the reading
// to the end of the delivery. Hold and end mark are looked at again after
// the reading: an end is marked before the app's flag says idle and judged
// before the mark goes, so an idle reading with neither is past it. After a
// failed delivery only the end of a turn ("end") or a client's send ("send")
// tries before hostRetry has passed.
func (n *Node) hostTry(conv, trigger string, edge time.Time) {
	backedOff := func() bool {
		if trigger == "end" || trigger == "send" {
			return false
		}
		n.hq.mu.Lock()
		defer n.hq.mu.Unlock()
		return n.now().Before(n.hq.retryAt[conv])
	}
	if n.ctx.Err() != nil || n.queueHostOf(conv) == nil || n.held(conv) || n.hq.judging(conv) || backedOff() {
		return
	}
	done, _, err := n.lineUp(n.ctx, conv)
	if err != nil {
		return
	}
	defer done()
	h := n.queueHostOf(conv)
	if h == nil || n.held(conv) || backedOff() { // a delivery it waited behind may have failed
		return
	}
	ctx, cancel := context.WithTimeout(n.ctx, hostDeliverBudget)
	defer cancel()
	r := h.read(n, ctx, conv)
	if !n.hq.mayDeliver(conv, r, edge, n.now()) || r != readingIdle || n.hq.judging(conv) || n.held(conv) {
		return
	}
	it, ok, err := n.Queue.Pop(conv)
	if err != nil || !ok {
		return
	}
	n.beginBusy()
	defer n.endBusy()
	at, mark := n.now(), n.hq.endMark()
	n.emitQueue(conv)
	err = h.deliver(n, ctx, conv, it)
	if errors.Is(err, errCodexQueued) {
		n.hq.delivered(conv, mark, n.now())
		n.EmitData(protocol.EventConversation, conv, queueEventData("queued", it, map[string]string{"via": "codex-queue"}))
		return
	}
	if err == nil {
		n.hq.delivered(conv, mark, n.now())
		n.log.Info("queue dispatched", "conversation", conv, "item", it.ID, "via", h.via, "trigger", trigger)
		n.EmitData(protocol.EventConversation, conv, queueEventData("sent", it, map[string]string{"via": h.via}))
		return
	}
	switch deliveryFailure(err, it) {
	case "busy": // it waits for the next end, not the next sweep
		n.log.Info("queue head waits: the conversation is in a turn", "conversation", conv, "item", it.ID, "via", h.via)
		n.hq.mu.Lock()
		n.hq.retryAt[conv] = n.now().Add(hostRetry)
		n.hq.mu.Unlock()
		_ = n.Queue.Requeue(conv, it)
		n.emitQueue(conv)
	case "uncertain", "unconfirmed":
		why := deliveryFailure(err, it)
		n.log.Warn("queue dispatch unanswered: not sent again", "conversation", conv, "item", it.ID, "via", h.via, "trigger", trigger, "reason", why)
		n.setStopHold(conv, why, "", at)
		n.EmitData(protocol.EventConversation, conv, queueEventData("failed", it, map[string]string{"reason": why, "via": h.via}))
	case "not_found":
		n.log.Warn("queue dispatch failed", "conversation", conv, "item", it.ID, "via", h.via, "reason", "not_found")
		n.emitQueue(conv)
		n.EmitData(protocol.EventConversation, conv, queueEventData("failed", it, map[string]string{"reason": "not_found", "via": h.via}))
	case "model_refused", "attachment_gone", "attachment_unsupported":
		why := deliveryFailure(err, it)
		n.log.Warn("queue item dropped", "conversation", conv, "item", it.ID, "via", h.via, "reason", why)
		n.emitQueue(conv)
		n.EmitData(protocol.EventConversation, conv, queueEventData("failed", it, map[string]string{"reason": why, "via": h.via}))
		n.hq.goRun(func() { n.hostTry(conv, trigger, edge) }) // the next item, on the same occasion
	default:
		failure := it.ID + ":" + err.Error()
		n.hq.mu.Lock()
		fresh := n.hq.failures[conv] != failure
		n.hq.failures[conv] = failure
		n.hq.retryAt[conv] = n.now().Add(hostRetry)
		n.hq.mu.Unlock()
		if fresh {
			n.log.Warn("queue dispatch failed", "conversation", conv, "item", it.ID, "via", h.via, "err", err.Error())
		}
		_ = n.Queue.Requeue(conv, it)
		n.emitQueue(conv)
	}
}

// modelRefusals are how the apps' send paths say they refused a model or an
// effort (codexSettingsError, kiroSetModel, dshCheckModel); nothing was sent.
var modelRefusals = []string{"did not take the model", "unknown model", "unknown effort", "does not offer tether a choice of model"}

// deliveryFailure classifies a failed delivery: busy (back at the head),
// uncertain (may have gone out: not put back), model_refused,
// attachment_gone and attachment_unsupported (dropped) or other (back at
// the head).
func deliveryFailure(err error, it queue.Item) string {
	switch {
	case errors.Is(err, errHostBusy):
		return "busy"
	case errors.Is(err, errHostUncertain):
		return "uncertain"
	case errors.Is(err, errMoltenUnconfirmed):
		return "unconfirmed"
	case errors.Is(err, errMoltenNotFound):
		return "not_found"
	case errors.Is(err, errAttachmentGone):
		return "attachment_gone"
	case errors.Is(err, errAttachUnsupported):
		return "attachment_unsupported"
	}
	var pe *protocol.Error
	if !errors.As(err, &pe) {
		return "other"
	}
	if strings.Contains(pe.Message, "may have gone out") {
		return "uncertain"
	}
	if it.Model != "" || it.Effort != "" {
		for _, s := range modelRefusals {
			if strings.Contains(pe.Message, s) {
				return "model_refused"
			}
		}
	}
	return "other"
}

// watchHostQueues looks at every queue that is not held every hostSweepEvery:
// after a restart, after a turn too short for the app's own report, or once
// an app that was unreachable answers again, a positive reading releases
// it.
func (n *Node) watchHostQueues() {
	defer n.bg.Done()
	t := time.NewTicker(hostSweepEvery)
	defer t.Stop()
	for {
		select {
		case <-n.ctx.Done():
			return
		case <-t.C:
			n.hostSweep()
		}
	}
}

func (n *Node) hostSweep() {
	live := map[string]bool{}
	for _, conv := range n.Queue.Conversations() {
		live[conv] = true
		n.unstickEnding(conv)
		if n.Queue.Len(conv) > 0 {
			n.publishQueueFace(conv)
			n.nudgeQueue(conv)
		}
		if n.queueHostOf(conv) == nil || n.held(conv) {
			continue
		}
		n.hq.mu.Lock()
		skip := n.hq.trying[conv] || n.now().Before(n.hq.retryAt[conv]) || n.hq.ending[conv] != nil
		if !skip {
			n.hq.trying[conv] = true
		}
		n.hq.mu.Unlock()
		if skip {
			continue
		}
		n.hq.goRun(func() {
			defer func() {
				n.hq.mu.Lock()
				delete(n.hq.trying, conv)
				n.hq.mu.Unlock()
			}()
			n.hostTry(conv, "sweep", time.Time{})
		})
	}
	n.forgetEmptyFaces(live)
}

// unstickEnding turns a turn-end mark that has sat for queueNudgeAfter into
// a visible hold. A mark a few milliseconds old is a judgement still running.
func (n *Node) unstickEnding(conv string) {
	if n.Queue.Len(conv) == 0 {
		return
	}
	n.hq.mu.Lock()
	e := n.hq.ending[conv]
	var at time.Time
	if e != nil {
		at = e.at
	}
	n.hq.mu.Unlock()
	if at.IsZero() || time.Since(at) < queueNudgeAfter {
		return
	}
	n.hq.mu.Lock()
	delete(n.hq.ending, conv)
	n.hq.mu.Unlock()
	if !n.held(conv) {
		n.setStopHold(conv, "uncertain", "", n.now())
	}
}

// queueFaceKey is the face clients were last told, empty when there is none.
func queueFaceKey(st *queueFace) string {
	if st == nil {
		return ""
	}
	if st.Held != "" {
		return "h:" + st.Held
	}
	if st.Waiting != "" {
		return "w:" + st.Waiting
	}
	return ""
}

func notableFace(key string) bool {
	return strings.HasPrefix(key, "h:") || key == "w:ask" || key == "w:unreachable" || key == "w:subagents"
}

// rememberQueueFace stores the face emitQueue just sent, so a later publish
// does not send it again. A new key may be pushed once more.
func (n *Node) rememberQueueFace(conv, key string) {
	if key == "" && n.Queue.Len(conv) == 0 && !n.held(conv) {
		n.dropQueueFace(conv)
		return
	}
	n.hq.mu.Lock()
	if n.hq.faceKey[conv] != key {
		n.hq.faceTold[conv] = false
	}
	n.hq.faceKey[conv] = key
	n.hq.mu.Unlock()
}

// publishQueueFace sends queue.changed when the face becomes or stops being
// a hold, a question or an unreachable Molten. A turn that is only generating
// is remembered and not sent on its own.
func (n *Node) publishQueueFace(conv string) {
	key := queueFaceKey(n.queueState(conv))
	if key == "" && n.Queue.Len(conv) == 0 && !n.held(conv) {
		n.hq.mu.Lock()
		prev := n.hq.faceKey[conv]
		n.hq.mu.Unlock()
		n.dropQueueFace(conv)
		if notableFace(prev) {
			n.emitQueue(conv)
		}
		return
	}
	n.hq.mu.Lock()
	prev := n.hq.faceKey[conv]
	if prev == key {
		n.hq.mu.Unlock()
		return
	}
	n.hq.faceKey[conv] = key
	n.hq.faceTold[conv] = false
	n.hq.mu.Unlock()
	if notableFace(key) || notableFace(prev) {
		n.emitQueue(conv)
	}
}

// dropQueueFace forgets a conversation whose queue is empty and not held.
// held is read before hq.mu: the two locks are not taken together.
func (n *Node) dropQueueFace(conv string) {
	if n.Queue.Len(conv) != 0 || n.held(conv) {
		return
	}
	n.hq.mu.Lock()
	delete(n.hq.faceKey, conv)
	delete(n.hq.faceTold, conv)
	delete(n.hq.wait, conv)
	n.hq.mu.Unlock()
}

// forgetEmptyFaces drops faces for conversations that no longer have a queue
// and are not held. live is the set hostSweep just walked.
func (n *Node) forgetEmptyFaces(live map[string]bool) {
	n.hq.mu.Lock()
	var stale []string
	seen := map[string]bool{}
	for conv := range n.hq.faceKey {
		if !live[conv] && !seen[conv] {
			seen[conv] = true
			stale = append(stale, conv)
		}
	}
	for conv := range n.hq.faceTold {
		if !live[conv] && !seen[conv] {
			seen[conv] = true
			stale = append(stale, conv)
		}
	}
	for conv := range n.hq.wait {
		if !live[conv] && !seen[conv] {
			seen[conv] = true
			stale = append(stale, conv)
		}
	}
	n.hq.mu.Unlock()
	for _, conv := range stale {
		n.dropQueueFace(conv)
	}
}

// clearQueueWait drops the clock of a waiting face so the next one starts now.
func (n *Node) clearQueueWait(conv string) {
	n.hq.mu.Lock()
	delete(n.hq.wait, conv)
	n.hq.mu.Unlock()
}

// waitSince is when conv started waiting for kind, kept until the kind changes.
func (n *Node) waitSince(conv, kind string) int64 {
	n.hq.mu.Lock()
	defer n.hq.mu.Unlock()
	w := n.hq.wait[conv]
	if w.kind != kind || w.at.IsZero() {
		w = queueWait{kind: kind, at: n.now()}
		n.hq.wait[conv] = w
	}
	return w.at.UnixMilli()
}

func (n *Node) waitingFace(conv, kind string) *queueFace {
	return &queueFace{Waiting: kind, Since: n.waitSince(conv, kind)}
}

// nudgeQueue pushes once per face when a held or waiting queue (not one that
// is only generating) has sat for queueNudgeAfter and a device can be pushed.
// While a card of the conversation is with the agent conversation that
// started it, the push waits for that card's fallback time.
func (n *Node) nudgeQueue(conv string) {
	if n.Queue.Len(conv) == 0 {
		return
	}
	st := n.queueState(conv)
	if st == nil || st.Waiting == "turn" || st.Since == 0 {
		return
	}
	if n.now().Sub(time.UnixMilli(st.Since)) < queueNudgeAfter || n.originAwaited(conv) {
		return
	}
	key := queueFaceKey(st)
	n.hq.mu.Lock()
	told := n.hq.faceTold[conv] && n.hq.faceKey[conv] == key
	n.hq.mu.Unlock()
	host := n.queuePushHost(conv)
	if told || !n.hasPushReader(host) {
		return
	}
	reason := st.Held
	if reason == "" {
		reason = st.Waiting
	}
	n.convPushAs(webpush.KindError, host, conv, "q"+strconv.FormatInt(st.Since, 10), reason)
	n.hq.mu.Lock()
	if n.hq.faceKey[conv] == key {
		n.hq.faceTold[conv] = true
	}
	n.hq.mu.Unlock()
}

// hasPushReader is true when a push subscription can read Cursor conversations
// and has not muted error pushes. A page that is only watching already sees
// the queue line; the push waits until a subscription exists.
// queuePushHost is the host a queue nudge is sent as. Molten stays on the
// Cursor read grant: its pushes use hostCursor. Codex, Kiro, DSH and
// Antigravity use their own.
func (n *Node) queuePushHost(conv string) string {
	q := n.Queue.List(conv)
	if len(q) == 0 {
		return hostCursor
	}
	switch q[0].Host {
	case hostCodex, hostKiro, hostDSH, hostAntigravity:
		return q[0].Host
	default:
		return hostCursor
	}
}

func (n *Node) hasPushReader(host string) bool {
	action, ok := convReadAction[host]
	if n.cf == nil || !ok {
		return false
	}
	subs := n.cf.subs.All()
	if n.acct != nil {
		subs = n.pushTargets()
	}
	for _, sub := range subs {
		if sub.Muted(webpush.KindError) {
			continue
		}
		if n.rem == nil || n.deviceHas(sub.Device, action) {
			return true
		}
	}
	return false
}

// resumeQueue lets a stop hold go and tries the head now. A turn end still
// waiting to be judged does not hold again. A conversation Molten owns, or
// whose head is not Cursor's, goes through hostTry; Cursor's own head goes
// through the bridge dispatch.
func (n *Node) resumeQueue(conv string) {
	n.hq.judgeMu.Lock()
	n.hq.mu.Lock()
	hadEnd := n.hq.ending[conv] != nil
	if hadEnd || n.hq.stopMarks[conv] != 0 {
		n.hq.stopMarks[conv] = stopSent
	}
	delete(n.hq.ending, conv)
	n.hq.mu.Unlock()
	n.hq.judgeMu.Unlock()
	n.release(conv)
	n.publishQueueFace(conv)
	if n.Queue.Len(conv) == 0 {
		return
	}
	if n.owned(conv) || !n.cursorHead(conv) {
		n.hq.goRun(func() { n.hostTry(conv, "send", time.Time{}) })
		return
	}
	n.hq.goRun(func() { n.tryDispatch(conv, "send") })
}

// ---- Codex ----

// codexReading reads busy while the node still has the conversation as
// generating (h.gen), even once the rollout has its end line: codexEnd
// judges that end before it clears the flag.
func (n *Node) codexReading(ctx context.Context, conv string) hostReading {
	if n.codex.asking(conv) {
		return readingBusy
	}
	if _, in := n.codexFirst(conv); in {
		return readingBusy
	}
	n.codex.mu.Lock()
	gen := n.codex.gen[conv]
	n.codex.mu.Unlock()
	if gen {
		return readingBusy
	}
	r, err := n.codexReader()
	if err != nil {
		return readingUnknown
	}
	t, err := r.Thread(ctx, conv)
	if err != nil {
		return readingUnknown
	}
	st, err := r.State(t)
	switch {
	case err != nil:
		return readingUnknown
	case st.Generating:
		return readingBusy
	}
	return readingIdle
}

// codexEnd judges, once, the end of t's turn that the node had as
// generating and whose rollout now says it ended: the tick that sees it, or
// a send that comes first. It tells the clients, decides the queue, and
// only then clears the node's flag.
func (n *Node) codexEnd(r *codex.Reader, t codex.Thread) {
	h := n.codex
	n.hq.judgeMu.Lock()
	defer n.hq.judgeMu.Unlock()
	h.mu.Lock()
	open := h.gen[t.ID] && !h.inTether(t.ID)
	h.mu.Unlock()
	if !open {
		return
	}
	st, err := r.State(t)
	if err != nil || st.Generating {
		return
	}
	n.EmitData(protocol.EventConversation, t.ID, map[string]any{"type": "codex", "generating": false, "last_rowid": st.LastRow})
	switch st.Ended {
	case "error":
		n.hq.mu.Lock()
		stopped := n.hq.stopMarks[t.ID] != 0
		n.hq.mu.Unlock()
		if stopped {
			n.cancelCodexRetry(t.ID)
		}
		if !n.observeCodexFailure(t, st) {
			n.convPush(webpush.KindError, hostCodex, t.ID, "")
		}
	case "aborted":
	default:
		n.convPush(webpush.KindDone, hostCodex, t.ID, st.EndedTurn)
	}
	n.hostTurnEnded(hostCodex, t.ID, queueHosts[hostCodex].stopped(st.Ended))
	h.mu.Lock()
	delete(h.gen, t.ID)
	h.mu.Unlock()
}

// codexQueueDeliver sends a queued item the way codex.conversation.send
// does, in the shared delivery slot.
func (n *Node) codexQueueDeliver(ctx context.Context, conv string, it queue.Item) error {
	n.cancelCodexRetry(conv)
	pics, err := n.queuedPictures(hostCodex, it)
	if err != nil {
		return err
	}
	r, err := n.codexReader()
	if err != nil {
		return err
	}
	if _, in := n.codexFirst(conv); in {
		return errHostBusy
	}
	t, err := r.Thread(ctx, conv)
	if err != nil {
		return n.codexThreadError("codex queue", err)
	}
	select {
	case n.codex.send <- struct{}{}:
		n.beginBusy()
		defer func() {
			<-n.codex.send
			n.endBusy()
		}()
	case <-ctx.Done():
		return errHostBusy // another delivery held the slot all along
	}
	if st, err := r.State(t); err != nil {
		return n.codexThreadError("codex queue", err)
	} else if st.Generating {
		return errHostBusy
	}
	if pending, err := n.codexQueued(ctx, t); err != nil || pending {
		return errHostBusy
	}
	d, err := n.codexDeliver(ctx, t, it.Text, codex.TurnOptions{Model: it.Model, Effort: it.Effort, Images: picturePaths(pics), NoQueue: it.ID == "", Execution: n.codexExecution(it.Share)})
	if errors.Is(err, codex.ErrActiveWriter) {
		return errHostBusy
	}
	if err != nil {
		return err
	}
	if d.SubmissionID != "" {
		if d.SharedQueue {
			n.codex.markNativePending(t.ID, true)
		}
		n.EmitData(protocol.EventConversation, t.ID, map[string]string{"type": "codex", "action": "queued", "item_id": d.SubmissionID})
		return errCodexQueued // native Codex queue owns it; never requeue locally
	}
	n.log.Info("codex message sent", "conversation", t.ID, "text_bytes", len(it.Text), "item", it.ID, "pictures", len(pics))
	n.EmitData(protocol.EventConversation, t.ID, map[string]string{"type": "codex", "action": "sent", "turn_id": d.TurnID})
	return nil
}

// ---- Kiro ----

// claimed: a send or new conversation is starting in conversation id, or a
// turn tether started there runs on.
func (h *kiroHost) claimed(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sending[id]
}

// asking: the window has an approval or a question of conversation id open.
func (h *kiroHost) asking(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, a := range h.asks {
		if a.Session == id {
			return true
		}
	}
	return false
}

func (n *Node) kiroReading(_ context.Context, conv string) hostReading {
	r, err := n.kiroReader()
	if err != nil {
		return readingUnknown
	}
	s, err := r.Session(conv)
	if err != nil {
		return readingUnknown
	}
	if m, _, _ := n.kiroWindowFor(s.ID, s.Workspace); m == nil {
		return readingUnknown
	}
	if n.kiro.claimed(s.ID) || n.kiro.asking(s.ID) || n.kiroMidTurn(r, s.ID) {
		return readingBusy
	}
	return readingIdle
}

// kiroTurnEdge is a change of a conversation's status that setLiveLocked
// saw: a turn running (began) or a status that is not running any more.
type kiroTurnEdge struct {
	id    string
	began bool
}

// kiroTurnEdgesLocked takes the edges setLiveLocked recorded, under the
// kiro lock that changed the status, so an end is marked (hq.ending) before
// anyone can read the conversation idle. An end while tether's own prompt
// still runs there (the claim) is owed to that prompt's return, which
// judges it with the stop reason in hand; an end after that return is the
// same end and is not judged again. It returns the ends to judge from the
// turn record (kiroJudgeEnd).
func (n *Node) kiroTurnEdgesLocked() []string {
	h, q := n.kiro, n.hq
	edges := h.turnEdges
	h.turnEdges = nil
	if len(edges) == 0 {
		return nil
	}
	now := n.now()
	q.mu.Lock()
	defer q.mu.Unlock()
	var ends []string
	for _, e := range edges {
		switch {
		case e.began:
			q.beganLocked(e.id, now)
		case q.rpcEnded[e.id]:
		case h.sending[e.id]:
			q.endSeenLocked(e.id)
			q.owed[e.id]++
		default:
			q.endSeenLocked(e.id)
			ends = append(ends, e.id)
		}
	}
	return ends
}

// kiroQueueEnds judges the ends kiroTurnEdgesLocked or kiroUnclaimed marked,
// one mark each; a mark whose judge cannot run (the node is closing) comes
// off at once.
func (n *Node) kiroQueueEnds(ends []string) {
	for _, id := range ends {
		if !n.hq.goRun(func() { n.kiroJudgeEnd(id) }) {
			n.hq.endJudged(id)
		}
	}
}

// kiroUnclaimed lets go of a claim whose prompt never ran a turn: the load
// failed, the model was refused, the caller no longer wanted to send, or
// the window refused the prompt before the start was acknowledged. The
// window ends owed to the claim are then window ends like any other (the
// real end of a turn the owner ran, or status noise) and go to kiroJudgeEnd.
// Claim and debt go together under the kiro lock, so an end seen after this
// is not owed to anything.
func (n *Node) kiroUnclaimed(id string) {
	h := n.kiro
	h.mu.Lock()
	held := h.sending[id]
	delete(h.sending, id)
	end := h.endBusy
	n.hq.mu.Lock()
	owed := n.hq.owed[id]
	delete(n.hq.owed, id)
	n.hq.mu.Unlock()
	h.mu.Unlock()
	if held && end != nil {
		end()
	}
	h.runs.Done()
	ends := make([]string, owed)
	for i := range ends {
		ends[i] = id
	}
	n.kiroQueueEnds(ends)
}

// promptStart decides, under one lock, whether a tether prompt's failure
// came before kiroStartWith answered "sent" (refuse: the delivery failed,
// the caller deals with it and no turn ended) or after (ack: the turn ran,
// kiroPromptEnded judges its end).
type promptStart struct {
	mu      sync.Mutex
	acked   bool
	refused bool
}

// ack: kiroStartWith answers "sent"; false when the prompt has already
// failed, whose error the caller then gets instead.
func (s *promptStart) ack() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.refused {
		return false
	}
	s.acked = true
	return true
}

// refuse: the prompt failed; true when that came before "sent".
func (s *promptStart) refuse() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.acked {
		return false
	}
	s.refused = true
	return true
}

// kiroJudgeEnd judges a status end of conversation id that a window
// reported (marked when it was seen). Once the conversation reads idle, the
// last turn_end in messages.jsonl (which Kiro writes a moment after the
// status, so it waits up to kiroAutoLooks looks) says how it ended. A turn
// already decided is not decided again, and does not try the queue either
// (the sweep does). An end not written yet after the looks, or a record that
// does not name its turn, counts as ended normally, as a send would go out
// then too, but it is not pinned to a turn, so it keeps to the back-off after
// a failed delivery; a stop made through tether still holds.
// Not idle (waiting on the user mid-turn, working again, a send started in
// the meantime, no window) leaves nothing to judge. The queue stays still
// until the mark comes off.
func (n *Node) kiroJudgeEnd(id string) {
	judged := false
	defer func() {
		if !judged {
			n.hq.endJudged(id)
		}
	}()
	// An empty queue is still judged when a card is waiting to be delivered
	// again into this conversation. The queue itself is left alone.
	if h := n.queueHostOf(id); (h == nil || h.name != hostKiro) && !n.originRetryPending(hostKiro, id) {
		return
	}
	if !sleepCtx(n.ctx, n.hq.settle) || n.kiroReading(n.ctx, id) != readingIdle {
		return
	}
	r, err := n.kiroReader()
	if err != nil {
		return
	}
	var last kiro.LastTurn
	open := true
	for look := 0; ; look++ {
		if last, open, err = r.LastTurn(id); err != nil {
			return
		}
		if !open || look+1 >= kiroAutoLooks || !sleepCtx(n.ctx, kiroAutoSettle) {
			break
		}
	}
	if !open && last.ID != "" {
		n.hq.mu.Lock()
		seen := n.hq.kiroEnds[id] == last.ID
		if !seen {
			if len(n.hq.kiroEnds) >= maxKiroLive {
				clear(n.hq.kiroEnds)
			}
			n.hq.kiroEnds[id] = last.ID
		}
		n.hq.mu.Unlock()
		if seen {
			return
		}
		judged = true
		n.hostEnd(hostKiro, id, queueHosts[hostKiro].stopped(last.Stop))
		return
	}
	judged = true
	n.hostEndAs(hostKiro, id, queueHosts[hostKiro].stopped(""), "idle")
}

// kiroPromptEnded: the prompt of a turn tether started in conversation id
// returned with stop, or failed (err) after its start was acknowledged (a
// failure before that is the delivery's: kiroUnclaimed). It runs before the
// claim goes, so the conversation has not read idle yet: the end is judged
// right here, a stop holds before anything can release, and the window's
// ends of the same turn (owed, or still to come: rpcEnded) are this one.
func (n *Node) kiroPromptEnded(id, stop string, err error) {
	if n.ctx.Err() != nil { // the node is stopping, which ended the prompt: settle, judge nothing
		n.hq.mu.Lock()
		n.hq.endJudgedLocked(id, n.hq.owed[id])
		delete(n.hq.owed, id)
		n.hq.mu.Unlock()
		return
	}
	stopped := err != nil || queueHosts[hostKiro].stopped(stop)
	n.hq.judgeMu.Lock()
	defer n.hq.judgeMu.Unlock()
	if n.hq.sentDuringEnd(id) {
		stopped = false
	}
	n.hostTurnEnded(hostKiro, id, stopped)
	n.hq.mu.Lock()
	n.hq.endJudgedLocked(id, n.hq.owed[id])
	delete(n.hq.owed, id)
	if len(n.hq.rpcEnded) >= maxHostMarks {
		clear(n.hq.rpcEnded)
	}
	n.hq.rpcEnded[id] = true
	n.hq.mu.Unlock()
}

// kiroQueueDeliver sends a queued item the way kiro.conversation.send does.
func (n *Node) kiroQueueDeliver(ctx context.Context, conv string, it queue.Item) error {
	r, err := n.kiroReader()
	if err != nil {
		return err
	}
	s, err := r.Session(conv)
	if err != nil {
		return n.kiroSessionError("kiro queue", err)
	}
	m, ep, _ := n.kiroWindowFor(s.ID, s.Workspace)
	if m == nil {
		return protocol.NewError(protocol.CodeUnavailable, "no Kiro window with tether's bridge has this conversation's project open")
	}
	files, err := n.queuedPictures(hostKiro, it)
	if err != nil {
		return err
	}
	if len(files) > 0 && !m.Image() {
		return errAttachUnsupported
	}
	pics, err := kiroPictures(files)
	if err != nil {
		if errors.Is(err, errAttachmentGone) {
			return err
		}
		return errAttachUnsupported // too large for an inline prompt: trying again cannot help
	}
	if n.kiroMidTurn(r, s.ID) || !n.kiro.claim(s.ID) {
		return errHostBusy
	}
	if _, err := n.kiroStart(ctx, m, ep, s.ID, it.Text, it.Model, pics); err != nil {
		return err
	}
	n.log.Info("kiro message sent", "conversation", s.ID, "text_bytes", len(it.Text), "item", it.ID, "pictures", len(pics))
	n.kiro.resetAuto(s.ID)
	return nil
}

// ---- DSH ----

// claimed: a send to conversation id is in flight.
func (h *dshHost) claimed(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sending[id]
}

// dshReading takes the node's flags when the bridge has reported the
// conversation since it connected, and reads it from the bridge otherwise.
func (n *Node) dshReading(ctx context.Context, conv string) hostReading {
	if n.dshBridge() == nil {
		return readingUnknown
	}
	n.dsh.mu.Lock()
	_, known := n.dsh.gen[conv]
	n.dsh.mu.Unlock()
	if !known {
		args, _ := json.Marshal(map[string]any{"id": conv, "limit": 1})
		if _, err := n.dshRead(ctx, Caller{}, args); err != nil {
			return readingUnknown
		}
	}
	if gen, asking := n.dsh.busy(conv); gen || asking || n.dsh.claimed(conv) {
		return readingBusy
	}
	return readingIdle
}

// dshQueueDeliver sends a queued item the way dsh.conversation.send does.
// The send has gone out once the bridge took the request: a timeout or a
// bridge that dropped after that leaves its fate unknown.
func (n *Node) dshQueueDeliver(ctx context.Context, conv string, it queue.Item) error {
	if err := n.dshReady(); err != nil {
		return err
	}
	files, err := n.queuedPictures(hostDSH, it)
	if err != nil {
		return err
	}
	if len(files) > 0 && !n.dshTakesPictures() {
		return errAttachUnsupported
	}
	model, effort, err := n.dshCheckModel(ctx, conv, it.Model, it.Effort)
	if err != nil {
		return err
	}
	if gen, asking := n.dsh.busy(conv); gen || asking || !n.dsh.claim(conv) {
		return errHostBusy
	}
	defer n.dsh.release(conv)
	b := n.dshBridge()
	if b == nil {
		return n.dshDownError()
	}
	req := map[string]any{"id": conv, "text": it.Text}
	if model != "" {
		req["model"] = model
	}
	if effort != "" {
		req["effort"] = effort
	}
	if len(files) > 0 {
		pics, err := dshPictures(files)
		if errors.Is(err, errAttachmentGone) {
			return err
		}
		if err != nil {
			return errAttachUnsupported
		}
		req["images"] = pics
	}
	turns := n.dsh.turnsOf(conv)
	if _, err := b.call(ctx, "send", req); err != nil {
		var eb *errBridge
		switch {
		case errors.Is(err, errBridgeTimeout), errors.As(err, &eb) && eb.reason == "disconnected":
			return errHostUncertain
		case errors.As(err, &eb) && eb.reason == "busy":
			return errHostBusy
		case errors.As(err, &eb) && eb.reason == "pictures_refused":
			return errAttachUnsupported
		case errors.As(err, &eb):
			return errors.New("DSH refused the send: " + eb.reason)
		}
		return errors.New("the DSH bridge did not take the send")
	}
	gen := n.dsh.markSent(conv, turns)
	n.log.Info("dsh message sent", "conversation", conv, "text_bytes", len(it.Text), "item", it.ID, "pictures", len(files))
	n.emitDSH([]dshNote{{conv: conv, data: map[string]any{"type": "dsh", "generating": gen, "action": "sent"}}})
	return nil
}
