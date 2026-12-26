package node

// Molten auto-resume. A failed turn is classified from the settled snapshot.
// A retriable failure uses the same waits as a legacy stop. A Free-plan
// failure does not send on a clock: every freeWatch the node reads the plan
// Cursor stored and, for a Molten conversation, the model catalog. A send
// waits until that plan leaves free after it was free, or the conversation's
// model returns to the catalog after it was missing. When neither signal
// shows the drop, one 继续 goes out per freeFallback. Title and detail stay
// in memory for that classification and are not logged or sent to clients.

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc"
)

const (
	defaultFreeWatch    = 60 * time.Second
	defaultFreeFallback = 15 * time.Minute
	moltenFireAgain     = 50 * time.Millisecond

	moltenLaneNormal = "normal"
	moltenLaneSlow   = "slow"
	moltenLaneNotify = "notify"
	moltenLaneSkip   = "skip"
)

// freePlanText is the temporary Free-plan failure. It is matched against
// server text in memory and the text is not logged.
var freePlanText = regexp.MustCompile(`(?i)\bon free\b|free includes`)

func freePlanDetail(s string) bool {
	return s != "" && freePlanText.MatchString(s)
}

// freeSample is one look at the plan and, when asked, the model catalog.
// planOK is false when the plan was not read. catOK is false when the
// catalog was not read or the conversation names no model.
type freeSample struct {
	plan   string
	planOK bool
	model  string
	inCat  bool
	catOK  bool
}

// freeWatch is the drop seen so far for one Free-plan failure.
type freeWatch struct {
	sawDown   bool
	modelDown bool
	started   time.Time
	lastTry   time.Time
}

func (w *freeWatch) note(s freeSample) {
	if w == nil {
		return
	}
	if s.planOK && strings.EqualFold(s.plan, "free") {
		w.sawDown = true
	}
	if s.catOK && !s.inCat {
		w.sawDown = true
		w.modelDown = true
	}
}

func (w *freeWatch) recovered(s freeSample) (bool, string) {
	if w == nil || !w.sawDown {
		return false, ""
	}
	planUp := s.planOK && s.plan != "" && !strings.EqualFold(s.plan, "free")
	modelUp := w.modelDown && s.catOK && s.inCat
	switch {
	case planUp && modelUp:
		return true, "plan+catalog"
	case planUp:
		return true, "plan"
	case modelUp:
		return true, "catalog"
	}
	return false, ""
}

func (w *freeWatch) fallbackDue(now time.Time, every time.Duration) bool {
	if w == nil || w.sawDown || every <= 0 {
		return false
	}
	from := w.started
	if !w.lastTry.IsZero() {
		from = w.lastTry
	}
	return !from.IsZero() && now.Sub(from) >= every
}

func (a *autoResume) laneWait(billing bool, attempts int) time.Duration {
	slow := a.slow
	if slow <= 0 {
		slow = defaultArSlow
	}
	if billing || attempts >= len(a.waits) {
		return slow
	}
	return a.waits[attempts]
}

func (a *autoResume) freeWatchDur() time.Duration {
	if a.freeWatch > 0 {
		return a.freeWatch
	}
	return defaultFreeWatch
}

func (a *autoResume) freeFallbackDur() time.Duration {
	if a.freeFallback > 0 {
		return a.freeFallback
	}
	return defaultFreeFallback
}

// readPlan is the membership Cursor last stored. A maintenance hold, a
// missing row, or a read error is unknown: the database is not opened
// while a hold lasts. The plan value is not a secret; tokens are not read.
func (n *Node) readPlan(ctx context.Context) (string, bool) {
	if n.historyHeld() {
		return "", false
	}
	n.ar.mu.Lock()
	fn := n.ar.planRead
	n.ar.mu.Unlock()
	if fn != nil {
		return fn(ctx)
	}
	d := n.accounts().Desktop
	if d == nil {
		return "", false
	}
	p, err := d.Plan(ctx)
	if err != nil || strings.TrimSpace(p) == "" {
		return "", false
	}
	return strings.TrimSpace(p), true
}

// freeSample reads the plan and, when catalog is set, whether conv's model
// is in the Molten catalog. A failed catalog read is not "absent".
func (n *Node) freeSample(conv string, catalog bool) freeSample {
	var s freeSample
	s.plan, s.planOK = n.readPlan(context.Background())
	if !catalog {
		return s
	}
	sess, ok := n.moltenSession(conv)
	if !ok || sess.modelID == "" {
		return s
	}
	s.model = sess.modelID
	cat, err := n.freshCatalog(context.Background())
	if err != nil {
		return s
	}
	s.catOK = true
	s.inCat = catalogModel(cat, sess.modelID) != nil
	return s
}

// freshCatalog is moltenCatalog without the short reuse. A recovery look
// has to see a model that left the list since the previous send.
func (n *Node) freshCatalog(ctx context.Context) ([]moltenModel, error) {
	cl, _ := n.moltenClient()
	b, _ := n.moltenBundle()
	if cl == nil || b == nil {
		return nil, errors.New("no catalog")
	}
	c := &n.mx.ctl
	c.mu.Lock()
	c.catalogAt = time.Time{}
	c.mu.Unlock()
	return n.moltenCatalog(ctx, cl, b)
}

func (n *Node) logFree(conv string, s freeSample, signal string) {
	n.log.Info("molten auto-resume",
		"conversation", conv, "lane", moltenLaneSlow, "plan", s.plan,
		"model_in_catalog", s.catOK && s.inCat, "signal", signal)
}

// freeStop reports a legacy stop whose detail is the temporary Free plan.
// A hand stop, a hook, or a message put back is not one.
func (n *Node) freeStop(conv string) bool {
	s, ok := n.stopOf(conv)
	if !ok || s.Error == nil || s.Error.PutBack {
		return false
	}
	if s.Shape == stopHand || byHand[s.AbortReason] {
		return false
	}
	kind, _ := n.errorKind(s.Error)
	if kind == "HOOKS_BLOCKED" {
		return false
	}
	return freePlanDetail(s.Error.Detail)
}

// arFireFree sends 继续 for a Free-plan stop only after the plan recovers
// or the fallback interval has passed with no drop in sight. Legacy windows
// have no model catalog.
func (n *Node) arFireFree(conv string, gen, steps int, card string, continues int, wait time.Duration) {
	a := n.ar
	defer func() {
		a.mu.Lock()
		if t := a.tracks[conv]; t != nil {
			t.busy = false
		}
		a.mu.Unlock()
	}()
	if n.ctx.Err() != nil {
		return
	}
	sample := n.freeSample(conv, false)
	a.mu.Lock()
	t := a.tracks[conv]
	if t == nil || t.gen != gen || !a.on || !t.free {
		a.mu.Unlock()
		return
	}
	if t.watch == nil {
		t.watch = &freeWatch{started: n.now()}
	}
	t.watch.note(sample)
	ok, signal := t.watch.recovered(sample)
	fallback := !ok && t.watch.fallbackDue(n.now(), a.freeFallbackDur())
	a.mu.Unlock()
	if !ok && !fallback {
		n.rearmLegacy(conv, gen)
		return
	}
	if signal == "" {
		signal = "fallback"
	}
	n.logFree(conv, sample, signal)
	plan := n.arDecide(conv, steps, card, continues)
	switch {
	case plan.gone:
		a.drop(conv)
		return
	case plan.tell != "":
		n.emitInterrupt(conv, interruptEvent{
			Type: eventInterrupt, Class: plan.class, Action: "notify", Reason: plan.tell,
			CardID: plan.card, Text: plan.text, Restore: plan.restore, quiet: plan.hand,
		})
		return
	case plan.act == "":
		n.rearmLegacy(conv, gen)
		return
	}
	at, took := n.takeAction(conv)
	if !took {
		n.rearmLegacy(conv, gen)
		return
	}
	if n.arContinue(conv, steps) == "" {
		n.ar.giveBack(at)
		n.rearmLegacy(conv, gen)
		return
	}
	a.mu.Lock()
	t = a.tracks[conv]
	if t == nil || t.gen != gen || !a.on {
		a.mu.Unlock()
		return
	}
	t.attempts++
	t.freeHeld = true
	if signal == "fallback" && t.watch != nil {
		t.watch.lastTry = n.now()
	}
	attempt := t.attempts
	limit := n.cfg.Policy.AutoResumeLimit
	if limit < 1 {
		limit = 1
	}
	limited := attempt >= limit
	if limited {
		t.limited = true
	}
	a.mu.Unlock()
	n.emitInterrupt(conv, interruptEvent{
		Type: eventInterrupt, Class: adapters.ClassStopped, Action: "continue", Auto: true, Reason: planReason(signal),
		CardID: plan.card, Attempt: attempt, WaitMS: wait.Milliseconds(),
	})
	if limited {
		n.arLimit(conv, plan.card, attempt)
	}
}

func (n *Node) rearmLegacy(conv string, gen int) {
	a := n.ar
	a.mu.Lock()
	t := a.tracks[conv]
	if t == nil || t.gen != gen || !a.on || t.limited {
		a.mu.Unlock()
		return
	}
	if !n.arArmLocked(conv, t) {
		card, attempts := t.card, t.attempts
		a.mu.Unlock()
		n.arLimit(conv, card, attempts)
		return
	}
	a.mu.Unlock()
}

// moltenTrack is one Molten conversation's failed turn.
type moltenTrack struct {
	lane      string
	attempts  int
	updated   int64
	turn      string
	gen       int
	timer     *time.Timer
	busy      bool
	limited   bool
	expectRun bool
	wait      time.Duration
	watch     *freeWatch
}

func (a *autoResume) stopMoltenLocked(t *moltenTrack) {
	if t == nil {
		return
	}
	if t.timer != nil {
		t.timer.Stop()
		t.timer = nil
	}
	t.gen++
}

func (a *autoResume) dropMoltenLocked(id string) {
	t := a.molten[id]
	if t == nil {
		return
	}
	a.stopMoltenLocked(t)
	delete(a.molten, id)
}

func classifyMolten(st *rpc.TurnSettled, failed string) (lane, class, kind, action, code string, retryable bool) {
	if st != nil && st.Outcome != "" && failed != "" && st.Outcome != failed {
		return moltenLaneSkip, "", "", "", "", false
	}
	var te *rpc.TurnError
	if st != nil {
		te = st.Err
	}
	if te != nil {
		kind, action, code, retryable = te.Kind, te.Action, te.ConnectCode, te.Retryable
		if code == "resource_exhausted" && freePlanDetail(te.Title+"\n"+te.Detail) {
			return moltenLaneSlow, "", kind, action, code, retryable
		}
		if kind == "RetriableError" || retryable {
			return moltenLaneNormal, "", kind, action, code, retryable
		}
	}
	class = adapters.ClassStopped
	if action == "payment" || action == "upgrade" || code == "resource_exhausted" {
		class = adapters.ClassQuota
	}
	return moltenLaneNotify, class, kind, action, code, retryable
}

func (n *Node) noteRan(conv string) {
	if conv == "" {
		return
	}
	n.mu.Lock()
	n.ranLocked(conv)
	n.mu.Unlock()
}

func (n *Node) moltenSession(id string) (daemonSession, bool) {
	c := &n.mx.ctl
	c.mu.Lock()
	defer c.mu.Unlock()
	s, ok := c.sess[id]
	return s, ok && c.listed
}

func (n *Node) moltenRunningKids(id string) int {
	sess, listed := n.moltenSessions()
	if !listed {
		return 0
	}
	return runningKids(sess, id)
}

// moltenFailed starts a classify for a failed Molten turn. It does not send.
func (n *Node) moltenFailed(id string, s daemonSession) {
	if s.hidden || !n.autoResumeOn() {
		return
	}
	a := n.ar
	a.mu.Lock()
	if a.molten == nil {
		a.molten = map[string]*moltenTrack{}
	}
	t := a.molten[id]
	if t == nil {
		t = &moltenTrack{}
		a.molten[id] = t
	}
	if t.limited {
		a.mu.Unlock()
		return
	}
	a.stopMoltenLocked(t)
	t.updated = s.updated
	t.expectRun = false
	gen := t.gen
	a.mu.Unlock()
	go n.moltenClassify(id, gen)
}

// moltenRecovered drops the track. A completed or unrecognized end resets
// the attempt count.
func (n *Node) moltenRecovered(id string) {
	n.ar.drop(id)
}

// moltenSawRun keeps a track whose 继续 just started the turn, and drops
// one a person started.
func (n *Node) moltenSawRun(id string) {
	a := n.ar
	a.mu.Lock()
	defer a.mu.Unlock()
	t := a.molten[id]
	if t == nil {
		return
	}
	if t.expectRun {
		t.expectRun = false
		return
	}
	a.dropMoltenLocked(id)
}

func (n *Node) moltenClassify(id string, gen int) {
	if n.ctx.Err() != nil {
		return
	}
	b, _ := n.moltenBundle()
	failed := ""
	if b != nil {
		failed = b.Enums.OutcomeFailed
	}
	st := n.readMoltenSettled(id)
	lane, class, kind, action, code, retryable := classifyMolten(st, failed)
	a := n.ar
	a.mu.Lock()
	t := a.molten[id]
	if t == nil || t.gen != gen || !a.on {
		a.mu.Unlock()
		return
	}
	if st != nil {
		t.turn = st.Turn
	}
	t.lane = lane
	if lane != moltenLaneSlow {
		t.watch = nil
	}
	a.mu.Unlock()
	n.log.Info("molten auto-resume", "conversation", id, "kind", kind, "action", action, "connect_code", code, "retryable", retryable, "lane", lane)
	switch lane {
	case moltenLaneSkip:
		return
	case moltenLaneNotify:
		n.moltenNotify(id, gen, class, kind, action, code)
		return
	case moltenLaneSlow:
		sample := n.freeSample(id, true)
		a.mu.Lock()
		t = a.molten[id]
		if t == nil || t.gen != gen || !a.on {
			a.mu.Unlock()
			return
		}
		t.watch = &freeWatch{started: n.now()}
		t.watch.note(sample)
		a.mu.Unlock()
		n.logFree(id, sample, "watch")
		n.armMolten(id, gen, a.freeWatchDur())
		return
	default:
		n.armMolten(id, gen, n.moltenNormalWait(id, gen))
	}
}

func (n *Node) moltenNormalWait(id string, gen int) time.Duration {
	a := n.ar
	a.mu.Lock()
	defer a.mu.Unlock()
	t := a.molten[id]
	if t == nil || t.gen != gen {
		return a.freeWatchDur()
	}
	return a.laneWait(false, t.attempts)
}

func (n *Node) armMolten(id string, gen int, wait time.Duration) {
	if wait <= 0 {
		wait = time.Second
	}
	a := n.ar
	a.mu.Lock()
	defer a.mu.Unlock()
	t := a.molten[id]
	if t == nil || t.gen != gen || !a.on || t.limited {
		return
	}
	if t.timer != nil {
		t.timer.Stop()
	}
	t.gen++
	next := t.gen
	t.wait = wait
	t.timer = time.AfterFunc(wait, func() { n.moltenFire(id, next) })
}

func (n *Node) moltenNotify(id string, gen int, class, kind, action, code string) {
	if class == "" {
		class = adapters.ClassStopped
	}
	reason := ""
	if class == adapters.ClassQuota {
		reason = reasonAccount
	}
	key := kind + "|" + action + "|" + code
	a := n.ar
	a.mu.Lock()
	t := a.molten[id]
	if t == nil || t.gen != gen {
		a.mu.Unlock()
		return
	}
	if a.moltenTold == nil {
		a.moltenTold = map[string]string{}
	}
	if a.moltenTold[id] == key {
		a.dropMoltenLocked(id)
		a.mu.Unlock()
		return
	}
	a.moltenTold[id] = key
	a.dropMoltenLocked(id)
	a.mu.Unlock()
	n.emitInterrupt(id, interruptEvent{
		Type: eventInterrupt, Class: class, Action: "notify", Reason: reason,
		CardID: arStopPrefix + id,
	})
}

// readMoltenSettled is the short attach that reads the settled snapshot.
// A stored event cursor would resume past it, so the request omits one.
func (n *Node) readMoltenSettled(id string) *rpc.TurnSettled {
	cl, _ := n.moltenClient()
	if cl == nil || n.ctx == nil || n.ctx.Err() != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(n.ctx, moltenCursorLearn)
	defer cancel()
	var got *rpc.TurnSettled
	_ = cl.Follow(rpc.WithSettledRead(rpc.WithCursorLearn(ctx)), id, func(ev rpc.TextEvent) bool {
		if ev.Settled != nil {
			got = ev.Settled
			cancel()
			return true
		}
		if ev.Ended || ev.Started || ev.Text != "" || ev.Boundary {
			cancel()
			return true
		}
		return true
	})
	return got
}

func (n *Node) moltenFire(id string, gen int) {
	if n.ctx.Err() != nil {
		return
	}
	a := n.ar
	a.mu.Lock()
	t := a.molten[id]
	if t == nil || !a.on || t.gen != gen || t.busy {
		retry := t != nil && t.busy && t.gen != gen && a.on
		a.mu.Unlock()
		if retry {
			time.AfterFunc(moltenFireAgain, func() { n.moltenFire(id, gen) })
		}
		return
	}
	t.timer = nil
	t.busy = true
	lane := t.lane
	wait := t.wait
	updated := t.updated
	turn := t.turn
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		if cur := a.molten[id]; cur == t {
			t.busy = false
		}
		a.mu.Unlock()
	}()

	signal := ""
	if lane == moltenLaneSlow {
		send, sig := n.freeTick(id, gen)
		if !send {
			n.armMolten(id, gen, a.freeWatchDur())
			return
		}
		signal = sig
	}
	if !n.moltenResumeStill(id, updated, turn) {
		n.moltenStale(id, gen, updated)
		return
	}
	at, took := n.takeAction(id)
	if !took {
		again := a.slow
		if again <= 0 {
			again = defaultArSlow
		}
		if lane == moltenLaneSlow {
			again = a.freeWatchDur()
		}
		n.armMolten(id, gen, again)
		return
	}
	if !n.setMoltenExpect(id, gen, true) {
		n.ar.giveBack(at)
		return
	}
	ctx, cancel := context.WithTimeout(n.ctx, 30*time.Second)
	_, err := n.moltenSend(ctx, id, continueText, "", "", nil)
	cancel()
	if n.ctx.Err() != nil {
		n.setMoltenExpect(id, gen, false)
		n.ar.giveBack(at)
		return
	}
	if err != nil && !errors.Is(err, errHostUncertain) {
		n.setMoltenExpect(id, gen, false)
		n.ar.giveBack(at)
		n.log.Warn("molten auto-resume send failed", "conversation", id, "err", clipASCII(err.Error(), 160))
		again := a.slow
		if again <= 0 {
			again = defaultArSlow
		}
		n.armMolten(id, gen, again)
		return
	}
	n.finishMoltenSend(id, gen, wait, signal)
}

func (n *Node) freeTick(id string, gen int) (bool, string) {
	sample := n.freeSample(id, true)
	a := n.ar
	a.mu.Lock()
	defer a.mu.Unlock()
	t := a.molten[id]
	if t == nil || t.gen != gen || !a.on {
		return false, ""
	}
	if t.watch == nil {
		t.watch = &freeWatch{started: n.now()}
	}
	t.watch.note(sample)
	if ok, signal := t.watch.recovered(sample); ok {
		n.logFree(id, sample, signal)
		return true, signal
	}
	if t.watch.fallbackDue(n.now(), a.freeFallbackDur()) {
		n.logFree(id, sample, "fallback")
		return true, "fallback"
	}
	return false, ""
}

func (n *Node) finishMoltenSend(id string, gen int, wait time.Duration, signal string) {
	a := n.ar
	a.mu.Lock()
	t := a.molten[id]
	if t == nil || t.gen != gen || !a.on {
		a.mu.Unlock()
		return
	}
	t.attempts++
	if signal == "fallback" && t.watch != nil {
		t.watch.lastTry = n.now()
	}
	attempt := t.attempts
	limit := n.cfg.Policy.AutoResumeLimit
	if limit < 1 {
		limit = 1
	}
	limited := attempt >= limit
	if limited {
		t.limited = true
	}
	a.mu.Unlock()
	n.emitInterrupt(id, interruptEvent{
		Type: eventInterrupt, Class: adapters.ClassStopped, Action: "continue", Auto: true, Reason: planReason(signal),
		CardID: arStopPrefix + id, Attempt: attempt, WaitMS: wait.Milliseconds(),
	})
	if limited {
		n.arLimit(id, arStopPrefix+id, attempt)
	}
}

// planReason marks a continue sent because the account came back; the
// 15-minute fallback and the other lanes carry no reason.
func planReason(signal string) string {
	switch signal {
	case "plan", "catalog", "plan+catalog":
		return reasonPlan
	}
	return ""
}

func (n *Node) setMoltenExpect(id string, gen int, on bool) bool {
	a := n.ar
	a.mu.Lock()
	defer a.mu.Unlock()
	t := a.molten[id]
	if t == nil || t.gen != gen || !a.on {
		return false
	}
	t.expectRun = on
	return true
}

func (n *Node) moltenResumeStill(id string, updated int64, turn string) bool {
	if !n.autoResumeOn() || !n.ranRecently(id) || !n.owned(id) {
		return false
	}
	if n.Queue.Len(id) > 0 || n.Generating(id) || n.cursorAsking(id) {
		return false
	}
	s, ok := n.moltenSession(id)
	if !ok || s.hidden || s.gen || s.ask || !s.idle || s.queued > 0 || n.moltenHasLive(id) {
		return false
	}
	if n.moltenRunningKids(id) > 0 {
		return false
	}
	b, _ := n.moltenBundle()
	if outcomeWord(b, s.outcome) != "failed" {
		return false
	}
	if s.updated != updated {
		return false
	}
	if turn != "" && s.turn != "" && turn != s.turn {
		return false
	}
	route, _ := n.moltenRoute(context.Background(), id)
	return route == routeMolten
}

func (n *Node) moltenStale(id string, gen int, updated int64) {
	s, ok := n.moltenSession(id)
	if !ok || s.hidden || s.gen || s.ask || !s.idle || s.updated == updated {
		return
	}
	b, _ := n.moltenBundle()
	if outcomeWord(b, s.outcome) != "failed" || n.moltenRunningKids(id) > 0 {
		return
	}
	a := n.ar
	a.mu.Lock()
	t := a.molten[id]
	if t == nil || t.gen != gen {
		a.mu.Unlock()
		return
	}
	a.mu.Unlock()
	n.moltenFailed(id, s)
}

func clipASCII(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
