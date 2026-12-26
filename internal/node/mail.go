package node

// The node's side of the mailbox (node.toml [mail]). The node listens on
// nothing new: it long-polls the mailbox's watch endpoint with this
// computer's watch token. For held cloud mail it asks the owner through a
// tether-mail confirmation (only a qualified device sees and answers it;
// confirm.go) and tells the mailbox the owner's decision through the mark
// endpoint; marks are bound to the confirmation's id, queued in
// mail-wake.json before they are sent, and sent again until the mailbox
// answers each message. For new mail to a Kiro seat it sends a fixed
// prompt to the seat's conversation once that conversation is idle. The
// log and status name ids, seats and counts, never a subject or a body.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/confirm"
	"github.com/Miks221/tether-public/internal/fsutil"
	"github.com/Miks221/tether-public/internal/mail"
	"github.com/Miks221/tether-public/internal/protocol"
)

const (
	actionMailStatus = "mail.status"
	actionMailPause  = "mail.pause"
	actionMailResume = "mail.resume"

	mailWatchWait   = 50 * time.Second
	mailBackoffMin  = 2 * time.Second
	mailBackoffMax  = 60 * time.Second
	mailTick        = 30 * time.Second
	mailRewake      = 10 * time.Minute
	mailConfirmTTL  = 30 * time.Minute
	mailGrantTime   = time.Hour
	mailGrantMax    = 10
	mailPauseTime   = 24 * time.Hour
	mailMaxCovered  = 20
	maxMailDecided  = 4096
	maxMailGone     = 4096
	mailMarkTimeout = 15 * time.Second

	mailSubmitBackoffMin = 30 * time.Second
	mailSubmitBackoffMax = 30 * time.Minute
	maxMailSenders       = 400 // bytes of senders' names in a confirmation's summary
)

// Choices of a tether-mail confirmation.
const (
	mailChoiceWake   = "wake"
	mailChoiceThread = "thread1h"
	mailChoiceHold   = "hold"
	mailChoicePause  = "pause24h"
)

type mailItem struct {
	ID     string `json:"id"`
	Thread string `json:"thread"`
	From   string `json:"from"`
}

// mailReq is a confirmation the node submitted (or is submitting).
type mailReq struct {
	Seat      string     `json:"seat"`
	Intended  []string   `json:"intended,omitempty"` // the messages it was going to cover
	Items     []mailItem `json:"items,omitempty"`    // the messages the mailbox marked for it: what it covers
	Submitted bool       `json:"submitted"`
	Created   int64      `json:"created"`
	Left      []string   `json:"left,omitempty"` // covered messages the mailbox says are no longer held (or held by the owner)
}

type mailDecision struct {
	Outcome string `json:"outcome"` // released, held or cleared
	Req     string `json:"req"`
	At      int64  `json:"at"`
}

type mailGrant struct {
	Seat   string `json:"seat"`
	Thread string `json:"thread"`
	From   string `json:"from"`
	Req    string `json:"req"`
	Until  int64  `json:"until"`
	Left   int    `json:"left"`
}

type seatWake struct {
	Phase string   `json:"phase"` // idle, woken, rewoken
	At    int64    `json:"at"`
	IDs   []string `json:"ids,omitempty"`
}

type markOp struct {
	Action string   `json:"action"`
	Req    string   `json:"req"`
	IDs    []string `json:"ids"`
	First  int64    `json:"first"`
	Next   int64    `json:"next"`
	Tries  int      `json:"tries"`
}

// mailState is mail-wake.json (0600, written by the node only).
type mailState struct {
	Requests   map[string]*mailReq     `json:"requests"`
	Retired    map[string][]string     `json:"retired"` // request id → the messages its marks may be on, until its clear was answered
	Decided    map[string]mailDecision `json:"decided"`
	Grants     []mailGrant             `json:"grants"`
	PauseUntil int64                   `json:"pause_until"`
	Day        string                  `json:"day"`
	Wakes      map[string]int          `json:"wakes"`    // per seat, today
	Confirms   map[string]int          `json:"confirms"` // per seat, today
	Seats      map[string]*seatWake    `json:"seats"`
	MsgWakes   map[string]int          `json:"msg_wakes"`
	Queue      []markOp                `json:"queue"`
	Gone       map[string]int64        `json:"gone"`
	LastWake   map[string]int64        `json:"last_wake"`
	Backoff    map[string]submitWait   `json:"backoff"` // per seat, after a confirmation could not be made
	NoAsk      map[string]int64        `json:"no_ask"`  // messages whose confirmation the store refused as invalid
}

// submitWait: no confirmation for the seat before Until.
type submitWait struct {
	Until int64 `json:"until"`
	Tries int   `json:"tries"`
}

func newMailState() mailState {
	return mailState{Requests: map[string]*mailReq{}, Retired: map[string][]string{}, Decided: map[string]mailDecision{},
		Wakes: map[string]int{}, Confirms: map[string]int{}, Seats: map[string]*seatWake{}, MsgWakes: map[string]int{},
		Gone: map[string]int64{}, LastWake: map[string]int64{}, Backoff: map[string]submitWait{}, NoAsk: map[string]int64{}}
}

type mailNode struct {
	n      *Node
	cfg    config.NodeMail
	base   string
	client *http.Client
	prefix string // this node's confirmation ids start with it

	kickc  chan struct{}
	stepMu sync.Mutex // one step at a time

	mu         sync.Mutex
	st         mailState
	seats      mail.Seats
	seatsMod   time.Time
	view       *mail.WatchView
	conn       string // ok, unreachable, token_refused, no_token, protocol, starting
	lastPoll   time.Time
	recovering bool // the first look at the requests after a start
	stopped    bool // polling stopped (token refused or protocol unknown)

	// submit is the confirmation store's Submit (tests replace it).
	submit func(confirm.Input) (confirm.Request, bool, error)
}

func newMailNode(n *Node) *mailNode {
	m := &mailNode{
		n: n, cfg: n.cfg.Mail, base: n.cfg.Mail.MailBase(), kickc: make(chan struct{}, 1), st: newMailState(),
		conn: "starting", recovering: true, prefix: "mail." + nodeTag(n.rem.id.ID()) + ".",
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	m.client = &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	m.submit = n.cf.store.Submit
	if raw, err := os.ReadFile(n.cfg.MailWakePath()); err == nil {
		var st mailState
		if json.Unmarshal(raw, &st) == nil {
			def := newMailState()
			if st.Requests == nil {
				st.Requests = def.Requests
			}
			if st.Retired == nil {
				st.Retired = def.Retired
			}
			if st.Decided == nil {
				st.Decided = def.Decided
			}
			if st.Wakes == nil {
				st.Wakes = def.Wakes
			}
			if st.Confirms == nil {
				st.Confirms = def.Confirms
			}
			if st.Seats == nil {
				st.Seats = def.Seats
			}
			if st.MsgWakes == nil {
				st.MsgWakes = def.MsgWakes
			}
			if st.Gone == nil {
				st.Gone = def.Gone
			}
			if st.LastWake == nil {
				st.LastWake = def.LastWake
			}
			if st.Backoff == nil {
				st.Backoff = def.Backoff
			}
			if st.NoAsk == nil {
				st.NoAsk = def.NoAsk
			}
			m.st = st
		} else {
			n.log.Warn("mail: mail-wake.json unreadable; starting from the mailbox's view")
		}
	}
	return m
}

// nodeTag is a short piece of the node's id for its confirmation ids.
func nodeTag(id string) string {
	id = strings.TrimPrefix(id, "dev_")
	if len(id) > 8 {
		id = id[:8]
	}
	if id == "" {
		return "node"
	}
	return id
}

func (n *Node) registerMail() {
	n.HandleLocal(actionMailStatus, n.mailStatus)
	n.HandleLocal(actionMailPause, n.mailPause)
	n.HandleLocal(actionMailResume, n.mailResume)
	if !n.cfg.Mail.Enabled() {
		return
	}
	n.mail = newMailNode(n)
	n.cf.mailChanged = func(string) { n.mail.kick() }
	n.kiro.idleHook = func(string) { n.mail.kick() }
}

func (m *mailNode) kick() {
	select {
	case m.kickc <- struct{}{}:
	default:
	}
}

// save writes the state; called with m.mu held.
func (m *mailNode) saveLocked() {
	raw, err := json.Marshal(m.st)
	if err == nil {
		err = fsutil.WriteFileAtomic(m.n.cfg.MailWakePath(), raw, 0o600)
	}
	if err != nil {
		m.n.log.Error("mail: state not saved", "err", err.Error())
	}
}

// run polls the mailbox and steps the wakes and confirmations until ctx
// ends.
func (m *mailNode) run(ctx context.Context) {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		t := time.NewTicker(mailTick)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			case <-m.kickc:
			}
			m.step(ctx)
		}
	}()
	defer wg.Wait() // the step loop ends with ctx (once polling stopped, steps do nothing)
	backoff := mailBackoffMin
	cursor := ""
	for ctx.Err() == nil {
		token, err := m.token()
		if err != nil {
			m.setConn("no_token")
			if !sleepCtx(ctx, mailBackoffMax) {
				return
			}
			continue
		}
		view, err := m.watch(ctx, token, cursor)
		switch {
		case errors.Is(err, errMailUnauthorized):
			m.setConn("token_refused")
			m.stop()
			m.n.log.Warn("mail: the mailbox refused this computer's watch token; polling stopped")
			return
		case errors.Is(err, errMailProtocol):
			m.setConn("protocol")
			m.stop()
			m.n.log.Warn("mail: the mailbox speaks a newer protocol; update tether. Polling stopped")
			return
		case err != nil:
			if ctx.Err() != nil {
				return
			}
			m.setConn("unreachable")
			if !sleepCtx(ctx, backoff) {
				return
			}
			backoff = min(backoff*2, mailBackoffMax)
			continue
		}
		backoff = mailBackoffMin
		cursor = view.Cursor
		m.mu.Lock()
		m.view, m.conn, m.lastPoll = view, "ok", m.n.now()
		m.mu.Unlock()
		m.step(ctx)
	}
}

func (m *mailNode) setConn(s string) {
	m.mu.Lock()
	m.conn = s
	m.mu.Unlock()
}

func (m *mailNode) stop() {
	m.mu.Lock()
	m.stopped = true
	m.mu.Unlock()
}

func (m *mailNode) token() (string, error) {
	raw, err := os.ReadFile(m.n.cfg.MailWatchTokenPath())
	if err != nil {
		return "", err
	}
	t := strings.TrimSpace(string(raw))
	if !mail.ValidKey(mail.WatchPrefix, t) {
		return "", errors.New("mail: the watch token file does not hold a watch token")
	}
	return t, nil
}

var (
	errMailUnauthorized = errors.New("mail: unauthorized")
	errMailProtocol     = errors.New("mail: unknown protocol")
)

func (m *mailNode) watch(ctx context.Context, token, cursor string) (*mail.WatchView, error) {
	q := url.Values{"wait": {fmt.Sprint(int(mailWatchWait / time.Second))}}
	if cursor != "" {
		q.Set("cursor", cursor)
	}
	rctx, cancel := context.WithTimeout(ctx, mailWatchWait+25*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodGet, m.base+"/mail/v1/watch?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := m.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, errMailUnauthorized
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("mail: watch answered %d", resp.StatusCode)
	}
	var v mail.WatchView
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&v); err != nil {
		return nil, fmt.Errorf("mail: watch: %w", err)
	}
	if v.Protocol != mail.WatchProtocol {
		return nil, errMailProtocol
	}
	return &v, nil
}

// markCall sends one mark request and returns the per-message results.
func (m *mailNode) markCall(ctx context.Context, action, req string, ids []string) (map[string]string, error) {
	token, err := m.token()
	if err != nil {
		return nil, err
	}
	body, _ := json.Marshal(map[string]any{"action": action, "req": req, "ids": ids})
	rctx, cancel := context.WithTimeout(ctx, mailMarkTimeout)
	defer cancel()
	hreq, err := http.NewRequestWithContext(rctx, http.MethodPost, m.base+"/mail/v1/mark", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	hreq.Header.Set("Authorization", "Bearer "+token)
	hreq.Header.Set("Content-Type", "application/json")
	resp, err := m.client.Do(hreq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("mail: mark answered %d", resp.StatusCode)
	}
	var out struct {
		Results map[string]string `json:"results"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return nil, err
	}
	return out.Results, nil
}

// reloadSeats rereads seats.json when it changed.
func (m *mailNode) reloadSeatsLocked() {
	path := m.n.cfg.MailSeatsPath()
	fi, err := os.Stat(path)
	if err != nil {
		m.seats, m.seatsMod = mail.Seats{}, time.Time{}
		return
	}
	if fi.ModTime().Equal(m.seatsMod) {
		return
	}
	s, err := mail.LoadSeats(path)
	if err != nil {
		m.n.log.Warn("mail: seats.json unreadable", "err", err.Error())
		return
	}
	m.seats, m.seatsMod = s, fi.ModTime()
}

// step reconciles the marks, handles the owner's answers, asks about new
// held mail and wakes idle Kiro seats, from the last view.
func (m *mailNode) step(ctx context.Context) {
	m.stepMu.Lock()
	defer m.stepMu.Unlock()
	m.mu.Lock()
	m.reloadSeatsLocked()
	view, fresh, stopped := m.view, m.conn == "ok", m.stopped
	m.rollDayLocked()
	m.mu.Unlock()
	if view == nil || stopped {
		return // nothing seen yet, or the mailbox refused this computer: nothing to send it
	}
	m.flushQueue(ctx)
	m.processRequests(ctx, view)
	m.reconcile(ctx, view)
	m.applyGrants(view)
	m.flushQueue(ctx)
	now := m.n.now()
	// new confirmations and wakes only from a view the last poll got: not
	// from what was seen before the mailbox became unreachable
	if fresh && !m.paused(now) && m.cfg.Wake() == "confirm" {
		m.submitConfirms(ctx, view)
	}
	if fresh && !m.paused(now) {
		m.wakeSeats(ctx, view)
	}
	m.mu.Lock()
	m.pruneLocked(view)
	m.saveLocked()
	m.mu.Unlock()
}

func (m *mailNode) rollDayLocked() {
	day := m.n.now().Format("2006-01-02")
	if m.st.Day != day {
		m.st.Day, m.st.Wakes, m.st.Confirms = day, map[string]int{}, map[string]int{}
	}
}

func (m *mailNode) paused(now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return now.UnixMilli() < m.st.PauseUntil
}

// enqueueLocked queues a mark; the state is saved before it is sent.
func (m *mailNode) enqueueLocked(action, req string, ids []string) {
	if len(ids) == 0 {
		return
	}
	for _, op := range m.st.Queue {
		if op.Action == action && op.Req == req && slices.Equal(op.IDs, ids) {
			return
		}
	}
	now := m.n.now().UnixMilli()
	m.st.Queue = append(m.st.Queue, markOp{Action: action, Req: req, IDs: append([]string(nil), ids...), First: now, Next: now})
	m.saveLocked()
}

// queuedFor: a mark of id is queued.
func (m *mailNode) queuedForLocked(id string) bool {
	for _, op := range m.st.Queue {
		if slices.Contains(op.IDs, id) {
			return true
		}
	}
	return false
}

// queuedActionLocked: a mark of id with action is queued.
func (m *mailNode) queuedActionLocked(id, action string) bool {
	for _, op := range m.st.Queue {
		if op.Action == action && slices.Contains(op.IDs, id) {
			return true
		}
	}
	return false
}

// stripHeldLocked takes the messages the owner held out of a queued clear:
// a clear would put such a message back to unmarked before its hold lands.
// It returns the clear as it is now (no ids: it left the queue).
func (m *mailNode) stripHeldLocked(op markOp) markOp {
	keep := slices.DeleteFunc(slices.Clone(op.IDs), func(id string) bool {
		d, ok := m.st.Decided[id]
		return ok && d.Outcome == "held"
	})
	if len(keep) == len(op.IDs) {
		return op
	}
	if i := slices.IndexFunc(m.st.Queue, func(q markOp) bool {
		return q.Action == op.Action && q.Req == op.Req && slices.Equal(q.IDs, op.IDs)
	}); i >= 0 {
		if len(keep) == 0 {
			m.st.Queue = slices.Delete(m.st.Queue, i, i+1)
		} else {
			m.st.Queue[i].IDs = keep
		}
		m.saveLocked()
	}
	op.IDs = keep
	return op
}

// flushQueue sends the queued marks; each leaves the queue once the
// mailbox answered it, whatever the answer. Marks of one message go in the
// order they were queued: while an earlier one for it waits to be sent
// again, later ones for it wait too (a clear must not overtake a hold).
func (m *mailNode) flushQueue(ctx context.Context) {
	m.mu.Lock()
	ops := append([]markOp(nil), m.st.Queue...)
	m.mu.Unlock()
	now := m.n.now().UnixMilli()
	waiting := map[string]bool{} // messages with an earlier mark not sent yet
	hold := func(ids []string) {
		for _, id := range ids {
			waiting[id] = true
		}
	}
	for _, op := range ops {
		if op.Action == mail.ActionClear {
			m.mu.Lock()
			op = m.stripHeldLocked(op)
			m.mu.Unlock()
			if len(op.IDs) == 0 {
				continue
			}
		}
		if op.Next > now || slices.ContainsFunc(op.IDs, func(id string) bool { return waiting[id] }) {
			hold(op.IDs)
			continue
		}
		res, err := m.markCall(ctx, op.Action, op.Req, op.IDs)
		m.mu.Lock()
		i := slices.IndexFunc(m.st.Queue, func(q markOp) bool {
			return q.Action == op.Action && q.Req == op.Req && slices.Equal(q.IDs, op.IDs)
		})
		if i < 0 {
			m.mu.Unlock()
			continue
		}
		if err != nil {
			q := &m.st.Queue[i]
			q.Tries++
			q.Next = now + min(mailBackoffMin<<min(q.Tries, 5), mailBackoffMax).Milliseconds()
			m.mu.Unlock()
			hold(op.IDs)
			m.n.log.Warn("mail: a mark was not answered; it is sent again", "action", op.Action, "messages", len(op.IDs))
			continue
		}
		m.st.Queue = slices.Delete(m.st.Queue, i, i+1)
		// a refused outcome stays decided: reconcile sends it again only once
		// the mailbox shows the message unmarked or marked by that request
		for id, r := range res {
			if r == mail.MarkGone {
				m.st.Gone[id] = now
			}
		}
		if op.Action == mail.ActionClear {
			delete(m.st.Retired, op.Req) // its marks are cleared (or were never there)
		}
		m.saveLocked()
		m.mu.Unlock()
	}
}

// retireLocked: request id will never be submitted (or was lost); its
// marks are cleared, and the messages may be asked about again afterwards.
func (m *mailNode) retireLocked(id string, ids []string) {
	delete(m.st.Requests, id)
	if len(ids) == 0 {
		return
	}
	m.st.Retired[id] = append([]string(nil), ids...)
	m.enqueueLocked(mail.ActionClear, id, ids)
}

func (m *mailNode) own(req string) bool { return strings.HasPrefix(req, m.prefix) }

// seatView returns the view of seat.
func seatView(v *mail.WatchView, seat string) *mail.WatchSeat {
	for i := range v.Seats {
		if v.Seats[i].Seat == seat {
			return &v.Seats[i]
		}
	}
	return nil
}

// processRequests looks at every request the node submitted: answered,
// withdrawn or expired ones are carried out; pending ones whose messages
// all left are withdrawn. The state of a request comes from the store
// only.
func (m *mailNode) processRequests(ctx context.Context, view *mail.WatchView) {
	m.mu.Lock()
	recovered := m.recovering
	m.recovering = false
	ids := make([]string, 0, len(m.st.Requests))
	for id := range m.st.Requests {
		ids = append(ids, id)
	}
	m.mu.Unlock()
	sort.Strings(ids)
	for _, id := range ids {
		r, err := m.n.cf.store.Get(id)
		m.mu.Lock()
		q := m.st.Requests[id]
		if q == nil {
			m.mu.Unlock()
			continue
		}
		switch {
		case errors.Is(err, confirm.ErrNotFound):
			// never submitted, or the store lost it: retired
			m.retireLocked(id, append(itemIDs(q.Items), q.Intended...))
			m.mu.Unlock()
		case err != nil:
			m.mu.Unlock()
		case r.State == confirm.Pending:
			// in the store, so submitted (the node may have stopped before
			// writing that down)
			q.Submitted = true
			m.mu.Unlock()
			m.checkWithdraw(ctx, view, id)
		default:
			m.applyLocked(id, r, recovered)
			m.mu.Unlock()
		}
	}
}

func itemIDs(items []mailItem) []string {
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.ID
	}
	return out
}

// checkWithdraw: covered messages missing from the view are checked with
// the mailbox (the list may be cut short); when every covered message has
// left (or the owner held it elsewhere), the request is withdrawn.
func (m *mailNode) checkWithdraw(ctx context.Context, view *mail.WatchView, id string) {
	m.mu.Lock()
	q := m.st.Requests[id]
	if q == nil {
		m.mu.Unlock()
		return
	}
	sv := seatView(view, q.Seat)
	var absent []string
	for _, it := range q.Items {
		if slices.Contains(q.Left, it.ID) {
			continue
		}
		seen := false
		if sv != nil {
			seen = slices.ContainsFunc(sv.Held, func(h mail.WatchItem) bool { return h.ID == it.ID && h.OwnerReq == id })
		}
		if !seen {
			absent = append(absent, it.ID)
		}
	}
	m.mu.Unlock()
	if len(absent) > 0 {
		res, err := m.markCall(ctx, mail.ActionAwait, id, absent)
		if err != nil {
			return
		}
		m.mu.Lock()
		if q := m.st.Requests[id]; q != nil {
			for _, a := range absent {
				if r := res[a]; r == mail.MarkGone || r == mail.MarkRefused {
					q.Left = append(q.Left, a)
				}
			}
		}
		m.mu.Unlock()
	}
	m.mu.Lock()
	q = m.st.Requests[id]
	all := q != nil && len(q.Items) > 0 && len(q.Left) >= len(q.Items)
	m.mu.Unlock()
	if all {
		if _, err := m.n.cf.store.Withdraw(id); err == nil {
			m.n.log.Info("mail: confirmation withdrawn; its mail left", "id", id)
		}
	}
}

// applyLocked carries out a settled request: approved mail is released
// (only what the mailbox still has marked for it), held mail is held for
// the owner, and a withdrawn or expired request clears its marks.
func (m *mailNode) applyLocked(id string, r confirm.Request, recovered bool) {
	q := m.st.Requests[id]
	delete(m.st.Requests, id)
	var ids []string
	for _, it := range q.Items {
		if !slices.Contains(q.Left, it.ID) {
			ids = append(ids, it.ID)
		}
	}
	now := m.n.now().UnixMilli()
	choice := ""
	switch r.State {
	case confirm.Chosen:
		if r.Answer != nil {
			choice = r.Answer.Choice
		}
	case confirm.Approved, confirm.Edited:
		choice = mailChoiceWake
	case confirm.Rejected:
		choice = mailChoiceHold
	}
	decide := func(outcome string) {
		for _, x := range ids {
			m.st.Decided[x] = mailDecision{Outcome: outcome, Req: id, At: now}
		}
	}
	switch choice {
	case mailChoiceWake, mailChoiceThread:
		m.enqueueLocked(mail.ActionRelease, id, ids)
		decide("released")
		// no thread grant from an answer carried out after a restart, nor
		// while wakes are paused (a pause ends every grant)
		if choice == mailChoiceThread && !recovered && len(q.Items) > 0 && now >= m.st.PauseUntil {
			it := q.Items[0]
			m.st.Grants = append(m.st.Grants, mailGrant{Seat: q.Seat, Thread: it.Thread, From: it.From, Req: id,
				Until: r.Settled + mailGrantTime.Milliseconds(), Left: mailGrantMax})
		}
		m.n.log.Info("mail: the owner released held mail", "id", id, "seat", q.Seat, "messages", len(ids))
	case mailChoiceHold, mailChoicePause:
		m.enqueueLocked(mail.ActionHold, id, ids)
		decide("held")
		threads := map[string]bool{}
		for _, it := range q.Items {
			threads[it.Thread] = true
		}
		m.st.Grants = slices.DeleteFunc(m.st.Grants, func(g mailGrant) bool {
			return choice == mailChoicePause || g.Seat == q.Seat && threads[g.Thread]
		})
		if choice == mailChoicePause {
			m.st.PauseUntil = max(m.st.PauseUntil, r.Settled+mailPauseTime.Milliseconds())
		}
		m.n.log.Info("mail: the owner held mail", "id", id, "seat", q.Seat, "messages", len(ids), "pause", choice == mailChoicePause)
	default: // withdrawn, expired, or an answer that is none of the choices
		m.enqueueLocked(mail.ActionClear, id, ids)
		decide("cleared")
	}
	m.saveLocked()
}

// reconcile handles marks the node does not track (after its state file
// was lost) and mail whose recorded outcome the mailbox no longer shows
// (after the mailbox was restored from a backup).
func (m *mailNode) reconcile(ctx context.Context, view *mail.WatchView) {
	type found struct {
		seat  string
		items []mailItem
	}
	unknown := map[string]*found{}
	m.mu.Lock()
	for _, sv := range view.Seats {
		for _, h := range sv.Held {
			d, decided := m.st.Decided[h.ID]
			heldByOwner := decided && d.Outcome == "held"
			// a mark of this node's that no waiting request owns is cleared,
			// unless the owner held the message: the hold below replaces it,
			// so the message never stands unmarked on the way
			if h.OwnerReq != "" && m.own(h.OwnerReq) && !heldByOwner {
				if _, ok := m.st.Requests[h.OwnerReq]; !ok {
					if _, ok := m.st.Retired[h.OwnerReq]; ok {
						if !m.queuedForLocked(h.ID) {
							m.enqueueLocked(mail.ActionClear, h.OwnerReq, []string{h.ID})
						}
					} else {
						f := unknown[h.OwnerReq]
						if f == nil {
							f = &found{seat: sv.Seat}
							unknown[h.OwnerReq] = f
						}
						f.items = append(f.items, mailItem{ID: h.ID, Thread: h.Thread, From: h.From})
					}
				}
			}
			// an outcome the mailbox does not show yet is sent again. A hold
			// goes at once over any mark of this node's (the mailbox takes a
			// hold over a stale mark); a release waits until the message is
			// unmarked or marked by the request that decided it. Under
			// another node's mark neither is sent.
			switch {
			case heldByOwner && h.OwnerHold != 2 && (h.OwnerReq == "" || m.own(h.OwnerReq)) && !m.queuedActionLocked(h.ID, mail.ActionHold):
				m.enqueueLocked(mail.ActionHold, d.Req, []string{h.ID})
			case decided && d.Outcome == "released" && (h.OwnerReq == "" || h.OwnerReq == d.Req) && !m.queuedForLocked(h.ID):
				m.enqueueLocked(mail.ActionRelease, d.Req, []string{h.ID})
			}
		}
	}
	m.mu.Unlock()
	for req, f := range unknown {
		r, err := m.n.cf.store.Get(req)
		m.mu.Lock()
		switch {
		case errors.Is(err, confirm.ErrNotFound):
			m.retireLocked(req, itemIDs(f.items))
		case err != nil:
		default:
			m.st.Requests[req] = &mailReq{Seat: f.seat, Items: f.items, Submitted: true, Created: r.Created}
			if r.State != confirm.Pending {
				m.applyLocked(req, r, true)
			}
		}
		m.mu.Unlock()
	}
	// requests waiting in the store that no message refers to any more
	for _, r := range m.n.cf.store.List() {
		if r.Source != sourceMail || r.State != confirm.Pending || !m.own(r.ID) {
			continue
		}
		m.mu.Lock()
		_, tracked := m.st.Requests[r.ID]
		m.mu.Unlock()
		if tracked {
			continue
		}
		sv := seatView(view, r.Title)
		if sv == nil || sv.More || slices.ContainsFunc(sv.Held, func(h mail.WatchItem) bool { return h.OwnerReq == r.ID }) {
			continue
		}
		if _, err := m.n.cf.store.Withdraw(r.ID); err == nil {
			m.n.log.Info("mail: a confirmation no message refers to was withdrawn", "id", r.ID)
		}
	}
}

// applyGrants releases held mail in a thread the owner released for an
// hour, up to its count.
func (m *mailNode) applyGrants(view *mail.WatchView) {
	now := m.n.now().UnixMilli()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.st.Grants = slices.DeleteFunc(m.st.Grants, func(g mailGrant) bool { return g.Until <= now || g.Left <= 0 })
	if len(m.st.Grants) == 0 {
		return
	}
	covered := m.coveredLocked()
	for _, sv := range view.Seats {
		for _, h := range sv.Held {
			if h.OwnerHold != 0 || covered[h.ID] {
				continue
			}
			if _, done := m.st.Decided[h.ID]; done {
				continue
			}
			for i := range m.st.Grants {
				g := &m.st.Grants[i]
				if g.Seat == sv.Seat && g.Thread == h.Thread && g.From == h.From && g.Left > 0 && g.Until > now {
					m.enqueueLocked(mail.ActionRelease, g.Req, []string{h.ID})
					m.st.Decided[h.ID] = mailDecision{Outcome: "released", Req: g.Req, At: now}
					g.Left--
					break
				}
			}
		}
	}
}

// coveredLocked: the messages a request (pending or retired) covers.
func (m *mailNode) coveredLocked() map[string]bool {
	out := map[string]bool{}
	for _, q := range m.st.Requests {
		for _, x := range q.Intended {
			out[x] = true
		}
		for _, it := range q.Items {
			out[it.ID] = true
		}
	}
	for _, ids := range m.st.Retired {
		for _, x := range ids {
			out[x] = true
		}
	}
	return out
}

// deviceQualified: d is on the roster, not revoked, keeps a non-exportable
// key (relay pairing), and currently holds confirm.answer and confirm.read.
func (n *Node) deviceQualified(d *capability.Device) bool {
	if d == nil || d.KeyStorage != capability.KeyNonExportable {
		return false
	}
	return n.deviceHas(d.ID, capability.ConfirmAnswer) && n.deviceHas(d.ID, capability.ConfirmRead)
}

// qualifiedCount is how many devices may approve tether-mail / tether-auth
// at this moment. A revoke or a lost grant stops counting immediately.
func (n *Node) qualifiedCount() int {
	if n.rem == nil || n.rem.roster == nil {
		return 0
	}
	count := 0
	for _, d := range n.rem.roster.List() {
		if n.deviceQualified(d) {
			count++
		}
	}
	return count
}

// hasQualifiedDevice: a device that may answer tether-mail requests.
func (n *Node) hasQualifiedDevice() bool {
	return n.qualifiedCount() > 0
}

func (m *mailNode) newReqID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return m.prefix + hex.EncodeToString(b[:])
}

// submitConfirms asks the owner about held mail, one request per seat at a
// time: mark the messages as waiting on the owner (bound to the request's
// id), write down what was marked, then submit the request.
func (m *mailNode) submitConfirms(ctx context.Context, view *mail.WatchView) {
	if !m.n.hasQualifiedDevice() {
		return // tether mail status says why
	}
	for _, sv := range view.Seats {
		m.mu.Lock()
		busy := false
		for _, q := range m.st.Requests {
			busy = busy || q.Seat == sv.Seat
		}
		covered := m.coveredLocked()
		var cand []mail.WatchItem
		for _, h := range sv.Held {
			_, decided := m.st.Decided[h.ID]
			_, gone := m.st.Gone[h.ID]
			_, never := m.st.NoAsk[h.ID]
			if h.OwnerHold != 0 || h.Waiting || decided || gone || never || covered[h.ID] {
				continue
			}
			cand = append(cand, h)
		}
		over := m.st.Confirms[sv.Seat] >= m.cfg.Confirms()
		waitUntil := m.st.Backoff[sv.Seat].Until
		submit := m.submit
		m.mu.Unlock()
		if busy || len(cand) == 0 || over || m.n.now().UnixMilli() < waitUntil || m.n.cf.store.Pending() >= confirm.MaxPending {
			continue
		}
		if len(cand) > mailMaxCovered {
			cand = cand[:mailMaxCovered]
		}
		id := m.newReqID()
		var intended []string
		for _, h := range cand {
			intended = append(intended, h.ID)
		}
		m.mu.Lock()
		m.st.Requests[id] = &mailReq{Seat: sv.Seat, Intended: intended, Created: m.n.now().UnixMilli()}
		m.saveLocked()
		m.mu.Unlock()
		res, err := m.markCall(ctx, mail.ActionAwait, id, intended)
		m.mu.Lock()
		if err != nil {
			m.retireLocked(id, intended)
			m.backOffLocked(sv.Seat)
			m.mu.Unlock()
			continue
		}
		var items []mailItem
		var marked []mail.WatchItem
		for _, h := range cand {
			switch res[h.ID] {
			case mail.MarkMarked:
				items = append(items, mailItem{ID: h.ID, Thread: h.Thread, From: h.From})
				marked = append(marked, h)
			case mail.MarkGone:
				m.st.Gone[h.ID] = m.n.now().UnixMilli()
			}
		}
		if len(items) == 0 {
			m.retireLocked(id, intended)
			m.backOffLocked(sv.Seat)
			m.mu.Unlock()
			continue
		}
		q := m.st.Requests[id]
		q.Items, q.Intended = items, nil
		m.saveLocked() // what was marked is written down before the request goes out
		m.mu.Unlock()
		_, created, err := submit(mailConfirmInput(id, sv.Seat, marked))
		m.mu.Lock()
		if err != nil || !created {
			m.retireLocked(id, itemIDs(items))
			if errors.Is(err, confirm.ErrInvalid) {
				// asking again would be refused the same way: not these again
				now := m.n.now().UnixMilli()
				for _, it := range items {
					m.st.NoAsk[it.ID] = now
				}
			} else {
				m.backOffLocked(sv.Seat)
			}
			m.saveLocked()
			m.mu.Unlock()
			if err != nil && !errors.Is(err, confirm.ErrFull) {
				m.n.log.Warn("mail: confirmation not submitted", "seat", sv.Seat, "err", err.Error())
			}
			continue
		}
		q.Submitted = true
		m.st.Confirms[sv.Seat]++
		delete(m.st.Backoff, sv.Seat)
		m.saveLocked()
		m.mu.Unlock()
		m.n.log.Info("mail: asked the owner about held mail", "id", id, "seat", sv.Seat, "messages", len(items))
	}
}

// backOffLocked: the seat's next confirmation waits, twice as long after
// each failure in a row (30 seconds up to 30 minutes).
func (m *mailNode) backOffLocked(seat string) {
	b := m.st.Backoff[seat]
	b.Tries++
	d := min(mailSubmitBackoffMin<<min(b.Tries-1, 10), mailSubmitBackoffMax)
	b.Until = m.n.now().Add(d).UnixMilli()
	m.st.Backoff[seat] = b
	m.saveLocked()
}

// mailConfirmInput is the request the owner sees: the seat's name as the
// title; the senders' names, the count and each subject marked as the
// sender's own words as the content (shown to qualified devices only).
func mailConfirmInput(id, seat string, items []mail.WatchItem) confirm.Input {
	senders := []string{}
	threads := map[string]bool{}
	var body strings.Builder
	body.WriteString("发信方与主题（主题由对方自填，截到 40 字，可能不实）：\n")
	for _, it := range items {
		if !slices.Contains(senders, it.From) {
			senders = append(senders, it.From)
		}
		threads[it.Thread+"\x00"+it.From] = true
		fmt.Fprintf(&body, "· %s：%s（对方自填）\n", it.From, it.Subject40)
	}
	choices := []confirm.Choice{{ID: mailChoiceWake, Label: "放行并唤醒这一次"}}
	if len(threads) == 1 {
		choices = append(choices, confirm.Choice{ID: mailChoiceThread, Label: "本线程 1 小时内都放行并唤醒"})
	}
	choices = append(choices, confirm.Choice{ID: mailChoiceHold, Label: "先不处理"}, confirm.Choice{ID: mailChoicePause, Label: "暂停本机唤醒 24 小时"})
	// the summary names as many senders as fit; the rest are counted
	named := senders
	for len(named) > 1 && len(strings.Join(named, "、")) > maxMailSenders {
		named = named[:len(named)-1]
	}
	who := strings.Join(named, "、")
	if len(named) < len(senders) {
		who = fmt.Sprintf("%s 等 %d 个发信方", who, len(senders))
	}
	return confirm.Input{
		ID: id, Source: sourceMail, Title: seat,
		Summary:   fmt.Sprintf("%s 发来 %d 封待放行的信", who, len(items)),
		Body:      body.String(),
		Choices:   choices,
		ExpiresIn: int64(mailConfirmTTL / time.Second),
	}
}

// wakeSeats sends the wake prompt to idle Kiro seats with new mail.
func (m *mailNode) wakeSeats(ctx context.Context, view *mail.WatchView) {
	m.mu.Lock()
	seats := append([]mail.Seat(nil), m.seats.Seats...)
	m.mu.Unlock()
	now := m.n.now()
	for _, seat := range seats {
		if seat.Host != "kiro" || seat.Conversation == "" {
			continue
		}
		sv := seatView(view, seat.Name)
		if sv == nil {
			continue
		}
		var fresh, cand []string
		for _, p := range sv.Pending {
			// mail let through by the reply exception wakes nobody; with
			// cloud_wake = "off", no cloud mail does
			if !p.Fresh || p.ReleasedVia == "reply" || p.Origin == "cloud" && m.cfg.Wake() == "off" {
				continue
			}
			fresh = append(fresh, p.ID)
			m.mu.Lock()
			n := m.st.MsgWakes[p.ID]
			m.mu.Unlock()
			if !p.Waiting && n < 2 {
				cand = append(cand, p.ID)
			}
		}
		m.mu.Lock()
		sw := m.st.Seats[seat.Name]
		if sw == nil {
			sw = &seatWake{Phase: "idle"}
			m.st.Seats[seat.Name] = sw
		}
		var remaining []string
		for _, id := range sw.IDs {
			if slices.Contains(fresh, id) {
				remaining = append(remaining, id)
			}
		}
		var send []string
		switch sw.Phase {
		case "woken":
			if len(remaining) == 0 {
				sw.Phase, sw.IDs = "idle", nil
			} else if now.UnixMilli()-sw.At >= mailRewake.Milliseconds() {
				send = remaining
				for _, c := range cand {
					if !slices.Contains(send, c) {
						send = append(send, c)
					}
				}
			}
		case "rewoken":
			if len(remaining) == 0 {
				sw.Phase, sw.IDs = "idle", nil
			}
		default:
			sw.Phase = "idle"
		}
		if sw.Phase == "idle" && len(cand) > 0 {
			send = cand
		}
		over := m.st.Wakes[seat.Name] >= m.cfg.Wakes()
		m.mu.Unlock()
		if len(send) == 0 || over {
			continue
		}
		text := strings.NewReplacer("{seat}", seat.Name, "{n}", fmt.Sprint(len(fresh))).Replace(mail.WakeTemplate)
		sent, err := m.n.kiroWakeIfIdle(ctx, seat.Conversation, text)
		if err != nil {
			m.n.log.Warn("mail: wake not sent", "seat", seat.Name)
			continue
		}
		if !sent {
			continue
		}
		m.mu.Lock()
		if sw.Phase == "woken" {
			sw.Phase = "rewoken"
		} else {
			sw.Phase = "woken"
		}
		sw.At, sw.IDs = now.UnixMilli(), send
		for _, id := range send {
			m.st.MsgWakes[id]++
		}
		m.st.Wakes[seat.Name]++
		m.st.LastWake[seat.Name] = now.UnixMilli()
		m.saveLocked()
		m.mu.Unlock()
		m.n.log.Info("mail: woke a Kiro seat", "seat", seat.Name, "messages", len(send))
	}
}

// pruneLocked keeps the bookkeeping bounded.
func (m *mailNode) pruneLocked(view *mail.WatchView) {
	// a retired id leaves the list once its clear was answered; one whose
	// clear was left with no messages (all held by the owner) goes too
	for req := range m.st.Retired {
		if !slices.ContainsFunc(m.st.Queue, func(op markOp) bool { return op.Req == req }) {
			delete(m.st.Retired, req)
		}
	}
	live := map[string]bool{}
	for _, sv := range view.Seats {
		for _, p := range sv.Pending {
			live[p.ID] = true
		}
		for _, h := range sv.Held {
			live[h.ID] = true
		}
	}
	for id := range m.st.MsgWakes {
		if !live[id] {
			delete(m.st.MsgWakes, id)
		}
	}
	cut := slices.ContainsFunc(view.Seats, func(sv mail.WatchSeat) bool { return sv.More })
	for id := range m.st.NoAsk {
		if !live[id] && !cut { // gone from the mailbox's lists, and the lists are whole
			delete(m.st.NoAsk, id)
		}
	}
	trim := func(mp map[string]int64, limit int) {
		if len(mp) <= limit {
			return
		}
		type kv struct {
			k string
			v int64
		}
		var all []kv
		for k, v := range mp {
			all = append(all, kv{k, v})
		}
		sort.Slice(all, func(i, j int) bool { return all[i].v < all[j].v })
		for _, e := range all[:len(all)-limit] {
			delete(mp, e.k)
		}
	}
	trim(m.st.Gone, maxMailGone)
	if len(m.st.Decided) > maxMailDecided {
		at := map[string]int64{}
		for k, d := range m.st.Decided {
			at[k] = d.At
		}
		trim(at, maxMailDecided)
		for k := range m.st.Decided {
			if _, ok := at[k]; !ok {
				delete(m.st.Decided, k)
			}
		}
	}
}

// mailSeatStatus is one seat in tether mail status: counts, never content.
type mailSeatStatus struct {
	Seat         string `json:"seat"`
	Host         string `json:"host"`
	Conversation string `json:"conversation,omitempty"`
	Pending      int    `json:"pending"`
	Held         int    `json:"held"`
	LastWake     int64  `json:"last_wake,omitempty"`
	Waking       string `json:"waking"`                 // kiro: woken by the node; others: counted only
	ConfirmWait  int64  `json:"confirm_wait,omitempty"` // no confirmation before this, after one could not be made
}

func (n *Node) mailStatus(_ context.Context, _ Caller, _ json.RawMessage) (any, error) {
	if n.mail == nil {
		return map[string]any{"configured": false}, nil
	}
	m := n.mail
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reloadSeatsLocked()
	out := map[string]any{"configured": true, "connection": m.conn, "cloud_wake": m.cfg.Wake()}
	if !m.lastPoll.IsZero() {
		out["last_poll"] = m.lastPoll.UnixMilli()
	}
	if m.st.PauseUntil > n.now().UnixMilli() {
		out["paused_until"] = m.st.PauseUntil
	}
	var warnings []string
	if !n.hasQualifiedDevice() {
		warnings = append(warnings, "no_qualified_device")
	} else if len(n.cf.subs.All()) == 0 {
		warnings = append(warnings, "no_push_subscription")
	}
	if m.cfg.Wake() == "confirm" && n.cf.store.Pending() >= confirm.MaxPending {
		warnings = append(warnings, "confirm_store_full")
	}
	if len(m.st.NoAsk) > 0 {
		warnings = append(warnings, "confirm_invalid")
	}
	out["warnings"] = warnings
	seats := []mailSeatStatus{}
	for _, s := range m.seats.Seats {
		st := mailSeatStatus{Seat: s.Name, Host: s.Host, Conversation: s.Conversation, LastWake: m.st.LastWake[s.Name], Waking: "counted"}
		if w := m.st.Backoff[s.Name].Until; w > n.now().UnixMilli() {
			st.ConfirmWait = w
		}
		if s.Host == "kiro" && s.Conversation != "" {
			st.Waking = "kiro"
		}
		if m.view != nil {
			if sv := seatView(m.view, s.Name); sv != nil {
				st.Pending, st.Held = len(sv.Pending), len(sv.Held)+sv.OwnerHeld
			}
		}
		seats = append(seats, st)
	}
	out["seats"] = seats
	return out, nil
}

func (n *Node) mailPause(_ context.Context, _ Caller, args json.RawMessage) (any, error) {
	if n.mail == nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "no mailbox is configured ([mail] in node.toml)")
	}
	var a struct {
		For string `json:"for"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	d := mailPauseTime
	if a.For != "" {
		var err error
		if d, err = time.ParseDuration(a.For); err != nil || d <= 0 || d > 7*24*time.Hour {
			return nil, protocol.NewError(protocol.CodeBadRequest, "for is a duration up to 168h, such as 24h")
		}
	}
	m := n.mail
	m.mu.Lock()
	m.st.PauseUntil = n.now().Add(d).UnixMilli()
	m.st.Grants = nil // a pause ends every thread grant
	until := m.st.PauseUntil
	m.saveLocked()
	m.mu.Unlock()
	n.log.Info("mail: wakes and confirmations paused", "until", time.UnixMilli(until).Format(time.RFC3339))
	return map[string]any{"paused_until": until}, nil
}

func (n *Node) mailResume(_ context.Context, _ Caller, _ json.RawMessage) (any, error) {
	if n.mail == nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "no mailbox is configured ([mail] in node.toml)")
	}
	m := n.mail
	m.mu.Lock()
	m.st.PauseUntil = 0
	m.saveLocked()
	m.mu.Unlock()
	m.kick()
	return map[string]any{"paused": false}, nil
}
