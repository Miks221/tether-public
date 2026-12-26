package node

// Automatic recovery of Cursor conversations that stop, while the switch is
// on (policy.go). A conversation stands on a stop when a window shows a card
// of class network, stopped or billing for it (the agent in front), or the
// window's script lists it as stopped (any loaded agent, stops.go). After a
// wait (arWaits before the first attempts in a row, then arSlow between the
// later ones) and a look that it still stands on the same stop, the node
// presses the card's Resume or Try again, else asks the script to resume the
// conversation the way Cursor's own button does, else sends 继续 through the
// conversation's send line. A conversation that failed before any output
// has its message back in the input box: only Try again on its card helps,
// so without one the clients are told, with the error's short reason and
// the draft that was put back, and nothing is sent. A turn a hook blocked
// is told the hook's sentence and nothing is sent. Billing cards get
// 继续 only, in the slow lane, at most arBilling times; their buttons are
// never pressed. Errors about the plan, the account or an unpaid invoice
// (the adapter's quota kinds, and a bill the words name) are told to the
// client and left to a person, as quota cards are. A stop whose detail is
// the temporary Free plan is not one of those: nothing is sent until the
// plan Cursor stored leaves free, or, when that plan never reads as free,
// once the fallback interval has passed. That lane uses
// auto_resume_limit, not arBilling, and arContinues does not apply.
// Molten conversations are handled in autoresume_molten.go.
//
// Never for a conversation the node has not seen run in the last arSeenRun,
// a subagent, one that runs, waits on a question or approval, or has a task
// running in the background. A stop by hand is told and never resumed.
// Per conversation at most policy.auto_resume_limit attempts in
// a row, of which at most arContinues 继续 in a row; progress (more messages
// than the attempt itself can add), a person's send or continue, or the
// stop being over (a window has the conversation loaded and reports no stop
// of it) starts the count again. Per computer at most
// policy.auto_resume_hourly automatic actions an hour. Questions left
// unanswered for a positive question_wait are skipped, once each.

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/webpush"
)

const (
	arSeenRun     = 2 * time.Hour // the node acts only for a conversation it saw run this recently
	arContinues   = 3             // 继续 texts in a row
	arBilling     = 3             // attempts on a billing card, slow lane only
	arResumeWait  = 20 * time.Second
	arStopPrefix  = "stop:" // card_id of a stop no card shows
	reasonAutoCap = "auto-limit"
	reasonPutBack = "put-back"
	reasonHook    = "hook"
	reasonHand    = "hand"    // stopped by hand: told, never resumed
	reasonAccount = "account" // a plan, quota or unpaid-invoice stop: told, never resumed
	reasonPlan    = "plan"    // continued because the plan left free or the model came back
	actionSkip    = "skip"
)

// accountBill is an unpaid invoice or a payment failure named in the short
// detail Cursor keeps. It is a billing notice even when the error kind is not
// one of the plan kinds.
var accountBill = regexp.MustCompile(`(?i)unpaid invoice|pay your invoice|payment failed|update your payment method|autopay|card (was )?declined`)

var (
	defaultArWaits = []time.Duration{10 * time.Second, 30 * time.Second, 90 * time.Second}
	defaultArSlow  = 5 * time.Minute
)

// autoResume is the switch and what it is doing.
type autoResume struct {
	mu           sync.Mutex
	on           bool
	wait         time.Duration // question wait; 0: never skip
	tracks       map[string]*resumeTrack
	actions      []time.Time            // automatic actions of the last 24 hours, oldest first
	asks         map[string]*time.Timer // question skips waiting, by askKey
	skipped      map[string]time.Time   // questions skipped (or given up), by askKey
	held         map[string]time.Time   // when the hourly cap last held a conversation (one log line an hour)
	logged       map[string]string      // the stop last logged per conversation
	notified     map[string]string      // the tell last sent per conversation, so a stop is said once
	waits        []time.Duration
	slow         time.Duration
	freeWatch    time.Duration // how often a Free-plan stop is looked at again
	freeFallback time.Duration // send interval when the drop was never seen
	planRead     func(context.Context) (string, bool)
	molten       map[string]*moltenTrack
	moltenTold   map[string]string
}

// resumeTrack is one conversation's stop and the attempts on it.
type resumeTrack struct {
	steps     int    // messages of the stop worked on; -1: a card the script does not report
	card      string // the card that showed it, "" for a reported stop
	billing   bool
	attempts  int // automatic attempts in a row
	continues int // of them, 继续 in a row
	acted     int // messages when the last attempt went out; -1: none yet
	allowance int // messages that attempt may add by itself
	wait      time.Duration
	timer     *time.Timer
	gen       int // numbers the timers; only the latest acts
	busy      bool
	limited   bool // the limit was reached and the clients told
	told      bool // the clients were told of a stop left to them
	seen      time.Time
	free      bool       // the stop's detail is the temporary Free plan
	freeHeld  bool       // a Free-plan 继续 already went out for this stop
	watch     *freeWatch // the plan samples for a Free-plan stop
}

func newAutoResume() *autoResume {
	return &autoResume{
		wait: defaultQuestionWait, tracks: map[string]*resumeTrack{}, asks: map[string]*time.Timer{}, skipped: map[string]time.Time{},
		held: map[string]time.Time{}, logged: map[string]string{}, notified: map[string]string{}, waits: defaultArWaits, slow: defaultArSlow,
		freeWatch: defaultFreeWatch, freeFallback: defaultFreeFallback,
		molten: map[string]*moltenTrack{}, moltenTold: map[string]string{},
	}
}

func (n *Node) autoResumeOn() bool {
	n.ar.mu.Lock()
	defer n.ar.mu.Unlock()
	return n.ar.on
}

// recentLocked counts the automatic actions within d of now; those older
// than a day go. a.mu held.
func (a *autoResume) recentLocked(now time.Time, d time.Duration) int {
	i := 0
	for i < len(a.actions) && now.Sub(a.actions[i]) >= 24*time.Hour {
		i++
	}
	a.actions = a.actions[i:]
	count := 0
	for _, at := range a.actions {
		if now.Sub(at) < d {
			count++
		}
	}
	return count
}

// takeAction counts one automatic action, unless the hourly cap is reached;
// at is its time, for giveBack.
func (n *Node) takeAction(conv string) (at time.Time, ok bool) {
	a := n.ar
	now := n.now()
	a.mu.Lock()
	defer a.mu.Unlock()
	if count := a.recentLocked(now, time.Hour); count >= n.cfg.Policy.AutoResumeHourly {
		if at, ok := a.held[conv]; !ok || now.Sub(at) >= time.Hour {
			a.held[conv] = now
			n.log.Info("auto-resume held by the hourly cap", "conversation", conv, "actions", count)
		}
		return time.Time{}, false
	}
	a.actions = append(a.actions, now)
	return now, true
}

// giveBack uncounts an action takeAction counted at at that did not go out.
func (a *autoResume) giveBack(at time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := len(a.actions) - 1; i >= 0; i-- {
		if a.actions[i].Equal(at) {
			a.actions = slices.Delete(a.actions, i, i+1)
			return
		}
	}
}

// ranLocked records that conv was seen running, or sent to, now. n.mu held.
func (n *Node) ranLocked(conv string) {
	now := n.now()
	n.ranAt[conv] = now
	if len(n.ranAt) > 512 {
		for c, at := range n.ranAt {
			if now.Sub(at) >= arSeenRun {
				delete(n.ranAt, c)
			}
		}
	}
}

func (n *Node) ranRecently(conv string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	at, ok := n.ranAt[conv]
	return ok && n.now().Sub(at) < arSeenRun
}

// stopSignal is one look at a conversation's stop.
type stopSignal struct {
	steps      int    // -1: unknown
	card       string // the card showing it, "" for one the script reports
	billing    bool
	background bool // a task or subagent of it still runs
}

// arObserve takes the windows' stopped lists: each stop is logged once, and
// with the switch on looked at; a stop that is over ends its track.
func (n *Node) arObserve() {
	n.mu.Lock()
	stops, said := n.stopsLocked()
	loaded := map[string]bool{}
	for _, w := range n.windowRuns {
		for conv := range w.statuses {
			loaded[conv] = true
		}
	}
	n.mu.Unlock()
	n.arLogStops(stops)
	if n.autoResumeOn() {
		for conv, s := range stops {
			n.arStop(conv, stopSignal{steps: s.Steps, background: s.Background})
		}
	}
	n.tellStops(stops)
	if !n.autoResumeOn() {
		return
	}
	if !said {
		return
	}
	a := n.ar
	a.mu.Lock()
	var over []string
	for conv, t := range a.tracks {
		_, stopped := stops[conv]
		switch {
		case stopped || t.busy || t.card != "":
		case loaded[conv] || n.now().Sub(t.seen) >= arSeenRun:
			over = append(over, conv)
		}
	}
	a.mu.Unlock()
	for _, conv := range over {
		if !n.Generating(conv) {
			n.ar.drop(conv)
		}
	}
}

// arLogStops logs each stop a window reports once, without any text: its
// shape, Cursor's status and abort reason, the error kind and code.
func (n *Node) arLogStops(stops map[string]StoppedConv) {
	a := n.ar
	a.mu.Lock()
	defer a.mu.Unlock()
	for conv := range a.logged {
		if _, ok := stops[conv]; !ok {
			delete(a.logged, conv)
		}
	}
	for conv, s := range stops {
		kind, code, quota := "", "", false
		if s.Error != nil {
			kind, quota = n.errorKind(s.Error)
			code = s.Error.Code
		}
		key := s.Shape + "|" + s.Status + "|" + kind + "|" + code
		if a.logged[conv] == key {
			continue
		}
		a.logged[conv] = key
		n.log.Info("cursor stop", "conversation", conv, "shape", s.Shape, "status", s.Status, "abort_reason", s.AbortReason,
			"kind", kind, "code", code, "quota", quota, "steps", s.Steps, "background", s.Background)
	}
}

// stopToTell is what tellStops says for s, when it says anything. Nothing
// when the node has not seen the conversation run, or noticePlan has no
// notice. The stopped-card path asks the same question.
func (n *Node) stopToTell(s StoppedConv) (arPlan, bool) {
	if !n.ranRecently(s.Conversation) {
		return arPlan{}, false
	}
	plan := n.noticePlan(s)
	if plan.tell == "" {
		return arPlan{}, false
	}
	return plan, true
}

// tellStops says a stop the owner should see, once, whether or not automatic
// resume is on. A stop that automatic resume will try itself is left to that.
// The track's told flag is set when one exists, so the later attempt does
// not say it again.
func (n *Node) tellStops(stops map[string]StoppedConv) {
	a := n.ar
	for conv, s := range stops {
		plan, ok := n.stopToTell(s)
		if !ok {
			continue
		}
		key := plan.tell + "|" + strconv.Itoa(s.Steps) + "|" + plan.text + "|" + plan.restore
		a.mu.Lock()
		if a.notified[conv] == key {
			if t := a.tracks[conv]; t != nil {
				t.told = true
			}
			a.mu.Unlock()
			continue
		}
		a.notified[conv] = key
		if t := a.tracks[conv]; t != nil {
			t.told = true
		}
		a.mu.Unlock()
		n.emitInterrupt(conv, interruptEvent{
			Type: eventInterrupt, Class: plan.class, Action: "notify", Reason: plan.tell,
			CardID: plan.card, Text: plan.text, Restore: plan.restore, quiet: plan.hand, pushRef: stopRef(plan.card, s.Steps),
		})
	}
	a.mu.Lock()
	for conv := range a.notified {
		if _, ok := stops[conv]; !ok {
			delete(a.notified, conv)
		}
	}
	a.mu.Unlock()
}

// stopRef tells one stop of a conversation from the next for pushes: a
// stop:<conv> card names only the conversation, and a window reload reports
// the same stop again.
func stopRef(card string, steps int) string {
	if !strings.HasPrefix(card, arStopPrefix) {
		return ""
	}
	return card + "#" + strconv.Itoa(steps)
}

// noticePlan is the card for a stop the owner is told about. Empty when
// automatic resume may still try the turn itself.
func (n *Node) noticePlan(s StoppedConv) arPlan {
	plan := arPlan{class: adapters.ClassStopped, card: arStopPrefix + s.Conversation}
	if s.Shape == stopHand || byHand[s.AbortReason] {
		plan.text, plan.hand = "已停止", true
		if s.Error != nil && s.Error.PutBack {
			plan.tell = reasonPutBack
			plan.restore = s.Error.Restored
			if s.Error.Detail != "" {
				plan.text = s.Error.Detail
			}
			return plan
		}
		plan.tell = reasonHand
		return plan
	}
	if s.Error == nil {
		return arPlan{}
	}
	kindName, quota := n.errorKind(s.Error)
	detail := s.Error.Detail
	if kindName == "HOOKS_BLOCKED" {
		plan.tell = reasonHook
		plan.text = detail
		if plan.text == "" {
			plan.text = "hooks 拦截了这次发送"
		}
		return plan
	}
	if freePlanDetail(detail) {
		if s.Error.PutBack {
			plan.tell = reasonPutBack
			plan.text = failureText(kindName, detail)
			plan.restore = s.Error.Restored
			return plan
		}
		return arPlan{}
	}
	if class := accountClass(detail, quota); class != "" {
		plan.class = class
		plan.text = failureText(kindName, detail)
		plan.restore = s.Error.Restored
		if s.Error.PutBack {
			plan.tell = reasonPutBack
		} else {
			plan.tell = reasonAccount
		}
		return plan
	}
	if s.Error.PutBack {
		plan.tell = reasonPutBack
		plan.text = failureText(kindName, detail)
		plan.restore = s.Error.Restored
		return plan
	}
	return arPlan{}
}

// failureText is what a put-back card says happened. The short detail Cursor
// keeps wins; the kind names it when there is none.
func failureText(kind, detail string) string {
	label := kindLabel(kind)
	switch {
	case detail != "" && label != "" && detail != label:
		return label + "：" + detail
	case detail != "":
		return detail
	case label != "":
		return label
	default:
		return "没有具体原因"
	}
}

// kindLabel is the Chinese name of a Cursor error kind. Empty when the
// number is unknown or the detail itself is the whole reason.
func kindLabel(name string) string {
	switch name {
	case "NOT_LOGGED_IN", "AGENT_REQUIRES_LOGIN":
		return "未登录"
	case "AUTH_TOKEN_EXPIRED":
		return "登录已过期"
	case "AUTH_TOKEN_NOT_FOUND", "INVALID_AUTH_ID":
		return "登录态无效"
	case "BAD_API_KEY", "BAD_USER_API_KEY":
		return "API key 无效"
	case "UNAUTHORIZED", "NOT_HIGH_ENOUGH_PERMISSIONS":
		return "没有权限"
	case "HOOKS_BLOCKED":
		return "hooks 拦截"
	case "TIMEOUT", "EXTENSION_HOST_TIMEOUT":
		return "超时"
	case "NETWORK_ERROR":
		return "网络错误"
	case "RESOURCE_EXHAUSTED":
		return "资源用尽"
	case "INTERNAL":
		return "内部错误"
	case "BAD_REQUEST":
		return "请求无效"
	case "PROVIDER_ERROR", "OPENAI":
		return "模型服务报错"
	case "MODEL_BLOCKED", "MODEL_NO_LONGER_SUPPORTED", "BAD_MODEL_NAME":
		return "模型不可用"
	case "OUTDATED_CLIENT":
		return "客户端过旧"
	case "CONVERSATION_TOO_LONG":
		return "对话太长"
	case "ACCOUNT_CLOSED":
		return "账号已关闭"
	case "UNSUPPORTED_REGION":
		return "地区不支持"
	case "FREE_USER_RATE_LIMIT_EXCEEDED", "PRO_USER_RATE_LIMIT_EXCEEDED", "GENERIC_RATE_LIMIT_EXCEEDED", "RATE_LIMITED", "RATE_LIMITED_CHANGEABLE", "API_KEY_RATE_LIMIT":
		return "频率到了上限"
	case "FREE_USER_USAGE_LIMIT", "PRO_USER_USAGE_LIMIT":
		return "用量到了上限"
	case "USAGE_PRICING_REQUIRED", "USAGE_PRICING_REQUIRED_CHANGEABLE":
		return "需要付费"
	case "PRO_USER_ONLY":
		return "需要更高的方案"
	case "SUSPICIOUS_USAGE_BLOCKED":
		return "用量被暂停"
	case "MAX_MODE_REQUIRED":
		return "需要 Max 模式"
	case "PRICING_WARNING":
		return "计价提示"
	default:
		return ""
	}
}

// accountClass is billing when the detail names an unpaid invoice or a
// payment failure, quota when the kind is one of the plan kinds, and empty
// when the stop is neither.
func accountClass(detail string, quota bool) string {
	if accountBill.MatchString(detail) {
		return adapters.ClassBilling
	}
	if quota {
		return adapters.ClassQuota
	}
	return ""
}

// errorKind names a stop's error kind with the adapter of the windows' Cursor.
func (n *Node) errorKind(e *StopError) (string, bool) {
	if e == nil || e.Kind == nil {
		return "", false
	}
	for _, c := range n.br.list() {
		if a, ok := adapters.For(c.hello.Version); ok && a.ErrorKind != nil {
			if name, quota := a.ErrorKind(*e.Kind); name != "" {
				return name, quota
			}
		}
	}
	return "", false
}

// arStop takes one look at a stop of conv: a new stop (re)starts the wait
// for its next attempt, the same one is left to the attempt under way.
func (n *Node) arStop(conv string, s stopSignal) {
	if n.owned(conv) {
		return
	}
	if !n.ranRecently(conv) {
		return
	}
	free := n.freeStop(conv)
	a := n.ar
	a.mu.Lock()
	if !a.on {
		a.mu.Unlock()
		return
	}
	t := a.tracks[conv]
	if t == nil {
		t = &resumeTrack{steps: -2, acted: -1}
		a.tracks[conv] = t
	}
	t.seen = n.now()
	if s.billing {
		t.billing = true
	}
	t.free = free
	if s.background {
		a.stopTimerLocked(t)
		a.mu.Unlock()
		return
	}
	fresh := false
	if same := t.steps == s.steps && t.card == s.card; !same {
		if !free && t.acted >= 0 && s.steps >= 0 && s.steps > t.acted+t.allowance {
			t.attempts, t.continues, t.limited = 0, 0, false
		}
		t.steps, t.card, t.told = s.steps, s.card, false
		t.freeHeld = false
		a.stopTimerLocked(t)
		if free && !t.limited {
			t.watch = &freeWatch{started: n.now()}
			fresh = true
		}
	}
	if t.freeHeld || t.timer != nil || t.busy || t.limited {
		a.mu.Unlock()
		return
	}
	if fresh {
		a.mu.Unlock()
		sample := n.freeSample(conv, false)
		a.mu.Lock()
		t = a.tracks[conv]
		if t == nil || !a.on || t.limited || t.watch == nil || t.freeHeld {
			a.mu.Unlock()
			return
		}
		t.watch.note(sample)
		n.logFree(conv, sample, "watch")
	}
	if !n.arArmLocked(conv, t) {
		card, attempts := t.card, t.attempts
		a.mu.Unlock()
		n.arLimit(conv, card, attempts)
		return
	}
	a.mu.Unlock()
}

func (a *autoResume) stopTimerLocked(t *resumeTrack) {
	if t.timer != nil {
		t.timer.Stop()
		t.timer = nil
	}
	t.gen++
}

// arArmLocked starts the wait before conv's next attempt; false when the
// attempts in a row are used up, for the caller to tell the clients once
// a.mu is released. a.mu held.
func (n *Node) arArmLocked(conv string, t *resumeTrack) bool {
	a := n.ar
	limit := n.cfg.Policy.AutoResumeLimit
	if limit < 1 {
		limit = 1
	}
	if t.billing && !t.free {
		limit = min(limit, arBilling)
	}
	if t.attempts >= limit {
		t.limited = true
		return false
	}
	wait := a.laneWait(t.billing, t.attempts)
	if t.free {
		wait = a.freeWatchDur()
	}
	t.gen++
	gen := t.gen
	t.wait = wait
	t.timer = time.AfterFunc(wait, func() { n.arFire(conv, gen) })
	return true
}

// drop forgets conv's track and cancels its wait.
func (a *autoResume) drop(conv string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if t := a.tracks[conv]; t != nil {
		a.stopTimerLocked(t)
		delete(a.tracks, conv)
	}
	a.dropMoltenLocked(conv)
}

// arCancelAll ends every track and question skip: the switch went off.
func (n *Node) arCancelAll() {
	a := n.ar
	a.mu.Lock()
	defer a.mu.Unlock()
	for conv, t := range a.tracks {
		a.stopTimerLocked(t)
		delete(a.tracks, conv)
	}
	for id, t := range a.molten {
		a.stopMoltenLocked(t)
		delete(a.molten, id)
	}
	for key, tm := range a.asks {
		tm.Stop()
		delete(a.asks, key)
	}
}

// arLookAgain takes the stops the windows show now (the switch came on).
func (n *Node) arLookAgain() {
	for _, c := range n.br.list() {
		st := c.snapshot()
		for _, k := range st.Cards {
			if r := c.table.rule(k); r.Class == adapters.ClassNetwork || r.Class == adapters.ClassStopped || r.Class == adapters.ClassBilling {
				n.arCard(c, cardConversation(k, st.Active), k, r)
			}
		}
	}
	n.arObserve()
}

// arCard takes a card of class network, stopped or billing of conv.
func (n *Node) arCard(c *bridgeConn, conv string, k Card, rule adapters.Rule) {
	if !validConv(conv) || n.subagentInFront(c, conv) {
		return
	}
	s := stopSignal{steps: -1, card: k.ID, billing: rule.Class == adapters.ClassBilling}
	if stop, ok := n.stopOf(conv); ok {
		s.steps, s.card, s.background = stop.Steps, "", stop.Background
	}
	n.arStop(conv, s)
}

// subagentInFront: conv is the agent in front of window c, a subagent.
func (n *Node) subagentInFront(c *bridgeConn, conv string) bool {
	st := c.snapshot()
	return st.Active == conv && st.ActiveSubagent
}

// arPlan is what an attempt does.
type arPlan struct {
	act     string // resume | continue | "" for nothing
	how     string // press (a card's button) | op (the script's resume) | text (继续)
	class   string // the class the clients see it under
	card    string // the card id, or stop:<conv>
	c       *bridgeConn
	label   string
	again   bool   // nothing now; look again after the wait
	tell    string // nothing; tell the clients once, with this reason
	text    string // the failure the clients are told, when tell is set
	restore string // the draft put back into Cursor's input, when there is one
	hand    bool   // with tell: someone stopped the turn
	limit   bool   // 继续 would be one too many in a row
	gone    bool   // the stop is over
}

// arDecide looks at conv now and picks the attempt: a native button or
// resume first, 继续 only where Cursor offers neither.
func (n *Node) arDecide(conv string, steps int, card string, continues int) arPlan {
	if n.owned(conv) {
		return arPlan{gone: true}
	}
	if n.Generating(conv) || n.cursorAsking(conv) {
		return arPlan{again: true}
	}
	if reportedEarly, early := n.stopOf(conv); early && (reportedEarly.Shape == stopHand || byHand[reportedEarly.AbortReason]) {
		return n.noticePlan(reportedEarly)
	}
	if _, _, _, ok := n.cardOfClass(conv, adapters.ClassApproval); ok {
		return arPlan{again: true}
	}
	stop, reported := n.stopOf(conv)
	if reported && stop.Background {
		return arPlan{again: true}
	}
	if steps >= 0 && (!reported || stop.Steps != steps) {
		return arPlan{gone: !reported, again: reported}
	}
	var (
		c    *bridgeConn
		k    Card
		rule adapters.Rule
		ok   bool
	)
	for _, class := range []string{adapters.ClassNetwork, adapters.ClassStopped, adapters.ClassBilling} {
		if c, k, rule, ok = n.cardOfClass(conv, class); ok {
			break
		}
	}
	if card != "" && (!ok || k.ID != card) {
		return arPlan{gone: true}
	}
	plan := arPlan{class: adapters.ClassStopped, card: arStopPrefix + conv}
	var kindName string
	var detail string
	if reported && stop.Error != nil {
		kindName, _ = n.errorKind(stop.Error)
		detail = stop.Error.Detail
		if kindName == "HOOKS_BLOCKED" {
			plan.tell = reasonHook
			if detail == "" {
				detail = "hooks 拦截了这次发送"
			}
			plan.text = detail
			return plan
		}
	}
	free := reported && stop.Error != nil && !stop.Error.PutBack && freePlanDetail(detail)
	if ok {
		plan.class, plan.card = rule.Class, k.ID
		if n.subagentInFront(c, conv) {
			return arPlan{gone: true}
		}
	}
	if reported && stop.Error != nil && plan.class != adapters.ClassBilling && !free {
		_, quota := n.errorKind(stop.Error)
		if class := accountClass(detail, quota); class != "" {
			if _, _, _, shown := n.cardOfClass(conv, class); shown {
				return arPlan{gone: true} // the card is already on the clients
			}
			plan.class = class
			plan.text = failureText(kindName, detail)
			plan.restore = stop.Error.Restored
			if stop.Error.PutBack {
				plan.tell = reasonPutBack
			} else {
				plan.tell = reasonAccount
			}
			return plan
		}
	}
	if ok && !free {
		if label := rule.AcceptLabel(k.Buttons); label != "" && rule.Class != adapters.ClassBilling {
			plan.act, plan.how, plan.c, plan.label = "resume", "press", c, label
			return plan
		}
	}
	if reported && stop.Error != nil && plan.class != adapters.ClassBilling && !free {
		if stop.Error.ResumeOnRetry || slices.Contains(stop.Error.Buttons, buttonBackgroundRetry) {
			if w := n.windowOfStop(conv); w != nil {
				plan.act, plan.how, plan.c = "resume", "op", w
				return plan
			}
		}
		if stop.Error.PutBack {
			plan.tell = reasonPutBack
			plan.text = failureText(kindName, detail)
			plan.restore = stop.Error.Restored
			return plan
		}
	}
	if !free && continues >= arContinues {
		plan.limit = true
		return plan
	}
	plan.act, plan.how = "continue", "text"
	return plan
}

// windowOfStop is the window whose script reports conv stopped.
func (n *Node) windowOfStop(conv string) *bridgeConn {
	n.mu.Lock()
	ids := map[int]bool{}
	for id, w := range n.windowRuns {
		if _, ok := w.stops[conv]; ok {
			ids[id] = true
		}
	}
	n.mu.Unlock()
	for _, c := range n.br.list() {
		if ids[c.id] {
			return c
		}
	}
	return nil
}

// arFire is the end of a wait: one attempt on conv, then the wait before
// the next while the stop stays.
func (n *Node) arFire(conv string, gen int) {
	if n.ctx.Err() != nil {
		return
	}
	a := n.ar
	a.mu.Lock()
	t := a.tracks[conv]
	if t == nil || t.gen != gen || !a.on || t.busy {
		a.mu.Unlock()
		return
	}
	t.timer, t.busy = nil, true
	steps, card, continues, wait, free := t.steps, t.card, t.continues, t.wait, t.free
	a.mu.Unlock()
	if free {
		n.arFireFree(conv, gen, steps, card, continues, wait)
		return
	}

	plan := n.arDecide(conv, steps, card, continues)
	done, capped := "", false
	if plan.act != "" {
		at, ok := n.takeAction(conv)
		if capped = !ok; ok {
			if done = n.arAct(conv, steps, plan); done == "" {
				n.ar.giveBack(at)
			}
		}
	}

	var after func()
	defer func() {
		if after != nil {
			after()
		}
	}()
	a.mu.Lock()
	defer a.mu.Unlock()
	t.busy = false
	if a.tracks[conv] != t || !a.on {
		return
	}
	switch {
	case plan.gone:
		a.stopTimerLocked(t)
		delete(a.tracks, conv)
		return
	case plan.tell != "":
		if !t.told {
			t.told = true
			text, restore := plan.text, plan.restore
			class, card, reason, hand := plan.class, plan.card, plan.tell, plan.hand
			after = func() {
				n.emitInterrupt(conv, interruptEvent{Type: eventInterrupt, Class: class, Action: "notify", Reason: reason, CardID: card, Text: text, Restore: restore, quiet: hand, pushRef: stopRef(card, steps)})
			}
		}
		return
	case plan.limit:
		t.limited = true
		attempts := t.attempts
		after = func() { n.arLimit(conv, plan.card, attempts) }
		return
	}
	if done != "" {
		t.attempts++
		t.acted, t.allowance = steps, 1
		if done == "continue" {
			t.continues++
			t.allowance = 2
		} else {
			t.continues = 0
		}
		ev := interruptEvent{Type: eventInterrupt, Class: plan.class, Action: done, Auto: true, CardID: plan.card, Attempt: t.attempts, WaitMS: wait.Milliseconds()}
		after = func() { n.emitInterrupt(conv, ev) }
	}
	if t.timer != nil || t.limited {
		return
	}
	if capped {
		t.gen++
		gen := t.gen
		t.timer = time.AfterFunc(a.slow, func() { n.arFire(conv, gen) })
		return
	}
	if !n.arArmLocked(conv, t) {
		card, attempts, told := t.card, t.attempts, after
		after = func() {
			if told != nil {
				told()
			}
			n.arLimit(conv, card, attempts)
		}
	}
}

// arAct carries out an attempt; it answers the action that went out (or
// may have), "" when nothing did.
func (n *Node) arAct(conv string, steps int, plan arPlan) string {
	switch plan.how {
	case "press":
		ctx, cancel := context.WithTimeout(n.ctx, bridgeCallTimeout)
		defer cancel()
		n.policyMu.Lock()
		err := n.clickCard(ctx, plan.c, plan.card, plan.label)
		n.policyMu.Unlock()
		if err != nil {
			n.log.Warn("auto-resume press failed", "conversation", conv, "card", plan.card, "err", err.Error())
			return ""
		}
		return "resume"
	case "op":
		n.markRecovering(conv)
		ctx, cancel := context.WithTimeout(n.ctx, arResumeWait)
		defer cancel()
		_, err := n.br.call(ctx, plan.c, "resume", map[string]string{"conversation": conv}, arResumeWait)
		var eb *errBridge
		switch {
		case err == nil, errors.Is(err, errBridgeTimeout), errors.As(err, &eb) && eb.reason == "failed: unconfirmed":
			return "resume"
		case bridgeUnsupported(err):
			n.clearDispatched(conv)
			return n.arContinue(conv, steps)
		}
		n.clearDispatched(conv)
		n.log.Info("auto-resume: the window did not resume", "conversation", conv, "err", err.Error())
		return ""
	}
	return n.arContinue(conv, steps)
}

// arContinue types 继续 into conv through its send line, once nothing else
// is in it and conv still stands on the same stop. It answers "continue"
// when the text went out or may have.
func (n *Node) arContinue(conv string, steps int) string {
	done, _, err := n.lineUp(n.ctx, conv)
	if err != nil {
		return ""
	}
	defer done()
	still := func() bool {
		if n.Generating(conv) || n.cursorAsking(conv) {
			return false
		}
		s, ok := n.stopOf(conv)
		return steps < 0 || (ok && s.Steps == steps)
	}
	if !still() {
		return ""
	}
	ctx, cancel := context.WithTimeout(n.ctx, 30*time.Second)
	defer cancel()
	err = retryCreating(ctx, func() error {
		if !still() {
			return errRecoveryUnneeded
		}
		n.markRecovering(conv)
		err := n.br.Send(ctx, conv, continueText, "", "")
		if err != nil && !errors.Is(err, errSendUnanswered) {
			n.clearDispatched(conv)
		}
		return err
	}, 10, 2*time.Second)
	switch {
	case err == nil, errors.Is(err, errSendUnanswered):
		return "continue"
	case errors.Is(err, errRecoveryUnneeded), bridgeBusy(err):
		return ""
	}
	n.log.Warn("auto-resume continue failed", "conversation", conv, "err", err.Error())
	return ""
}

// arLimit tells the clients that conv's attempts in a row are used up, with
// the count, and pushes it where push is set up.
func (n *Node) arLimit(conv, card string, attempts int) {
	if card == "" {
		card = arStopPrefix + conv
	}
	class := adapters.ClassStopped
	if _, k, ok := n.cardShown(card); ok && k.Class != "" {
		class = k.Class
	}
	n.emitInterrupt(conv, interruptEvent{Type: eventInterrupt, Class: class, Action: "notify", Reason: reasonAutoCap, CardID: card, Attempt: attempts})
	n.convPushAs(webpush.KindError, hostCursor, conv, "limit", "limit")
}

// cardShown finds a card by id in any window.
func (n *Node) cardShown(id string) (*bridgeConn, Card, bool) {
	c, k, _, ok := n.cardOnScreen(id)
	return c, k, ok
}

// reset forgets conv's attempts: a person sent or continued.
func (a *autoResume) reset(conv string) {
	a.drop(conv)
}

// --- questions --------------------------------------------------------------

// arAskShown starts the wait before an unanswered question of a top-level
// conversation is skipped.
func (n *Node) arAskShown(q CursorAsk) {
	if q.Subagent {
		return
	}
	a := n.ar
	a.mu.Lock()
	defer a.mu.Unlock()
	key := askKey(q)
	if !a.on || a.wait <= 0 || a.asks[key] != nil {
		return
	}
	if _, done := a.skipped[key]; done {
		return
	}
	conv, call := q.Conversation, q.ToolCallID
	a.asks[key] = time.AfterFunc(a.wait, func() { n.arSkip(conv, call, key) })
}

// arAskGone cancels the wait of a question that is no longer waiting.
func (n *Node) arAskGone(q CursorAsk) {
	a := n.ar
	a.mu.Lock()
	defer a.mu.Unlock()
	key := askKey(q)
	if tm := a.asks[key]; tm != nil {
		tm.Stop()
		delete(a.asks, key)
	}
}

// arRescheduleAsks starts the waits again for every question waiting now:
// the switch came on or the wait changed.
func (n *Node) arRescheduleAsks() {
	a := n.ar
	a.mu.Lock()
	for key, tm := range a.asks {
		tm.Stop()
		delete(a.asks, key)
	}
	a.mu.Unlock()
	for _, c := range n.br.list() {
		for _, q := range c.snapshot().Asks {
			n.arAskShown(q)
		}
	}
}

// arSkip skips a question that has waited question_wait, through the same
// path a client's skip takes; once per question, never an approval.
func (n *Node) arSkip(conv, call, key string) {
	a := n.ar
	a.mu.Lock()
	tm := a.asks[key]
	delete(a.asks, key)
	if tm == nil || !a.on {
		a.mu.Unlock()
		return
	}
	now := n.now()
	a.skipped[key] = now
	for k, at := range a.skipped {
		if now.Sub(at) >= 24*time.Hour {
			delete(a.skipped, k)
		}
	}
	wait := a.wait
	a.mu.Unlock()
	waiting := slices.ContainsFunc(n.cursorAsks(conv), func(q CursorAsk) bool { return q.ToolCallID == call && !q.Subagent })
	if !waiting {
		return
	}
	at, ok := n.takeAction(conv)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(n.ctx, bridgeCallTimeout)
	defer cancel()
	args, _ := json.Marshal(map[string]any{"id": conv, "tool_call_id": call, "skip": true})
	if _, err := n.cursorAskRespond(ctx, Caller{Device: "auto-resume"}, args); err != nil {
		a.giveBack(at)
		n.log.Info("auto-resume: question not skipped", "conversation", conv, "err", err.Error())
		return
	}
	n.emitInterrupt(conv, interruptEvent{Type: eventInterrupt, Class: askClass, Action: actionSkip, Auto: true, CardID: askCardPrefix + call, WaitMS: wait.Milliseconds()})
}
