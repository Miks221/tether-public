package node

// Confirmation requests (internal/confirm) and the Web Push that announces
// them (internal/webpush). A program on this computer, running as the same
// user, submits a request through the loopback entry (confirm.submit, local
// only) and waits for it (confirm.get); a device holding confirm.answer
// settles it. Every add or settlement is broadcast as confirm.changed, which
// carries no title, summary or body, so every open page drops a settled
// card; with [push] enabled every subscribed device that may read requests
// gets a push of the same shape. Logs name ids, sources, states and devices,
// never content. Each push attempt is one line: kind, id, device, the push
// service's host and the HTTP status, a success included. The same reason
// for sending nothing is logged at most once a minute.

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/confirm"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/webpush"
)

const (
	actionConfirmSubmit   = "confirm.submit"
	actionConfirmGet      = "confirm.get"
	actionConfirmWithdraw = "confirm.withdraw"
	eventConfirmChanged   = "confirm.changed"
	maxConfirmWait        = 55 * time.Second
	confirmSweepEvery     = 15 * time.Second
	maxConfirmArgs        = 40 << 10
)

// sourceMail is the source of the requests the node itself submits about
// held mailbox mail (mail.go). Only the node submits and withdraws them;
// their content (who wrote, the subject the sender chose) is shown to
// qualified devices only, and only those may answer.
const sourceMail = "tether-mail"

// sourceAuth is the source of the requests the node itself submits about
// a managed action (approval.go). Same rules as tether-mail: only the
// node submits and withdraws them; only a qualified device sees the body
// and may answer.
const sourceAuth = "tether-auth"

type confirmNode struct {
	store *confirm.Store
	subs  *webpush.Subs
	// push is nil while push is disabled or there is no key pair yet; the
	// account roster may set it later and change its keys (roster.go), so
	// it is read with sender() and sent with send().
	pushMu sync.RWMutex
	push   *webpush.Sender
	queue  chan webpush.Message // pushes in the order the changes happened, one worker
	skipMu sync.Mutex
	skipAt map[string]time.Time // last "push not sent" per reason
	// mailChanged is told the id of every added or settled tether-mail
	// request; set once before the node starts (mail.go). It must not block.
	mailChanged func(id string)
}

// pushQueue bounds the pushes waiting; beyond it a change goes unpushed
// (the pages still get confirm.changed).
const pushQueue = 64

func (n *Node) registerConfirm() error {
	store, err := confirm.Open(n.cfg.ConfirmsPath(), n.now)
	if err != nil {
		return err
	}
	subs, err := webpush.OpenSubs(n.cfg.PushSubsPath())
	if err != nil {
		return err
	}
	cf := &confirmNode{store: store, subs: subs, queue: make(chan webpush.Message, pushQueue)}
	if n.cfg.Push.Enabled {
		keys, err := webpush.LoadKeys(n.cfg.VAPIDPath())
		switch {
		case err == nil:
			cf.push = &webpush.Sender{Keys: keys, Subject: n.pushSubject()}
		case errors.Is(err, webpush.ErrNoKeys):
			n.log.Warn("push enabled but no VAPID keys; run tether push init or join the account pool")
		default:
			return err
		}
	}
	n.cf = cf
	go n.pushWorker()
	store.OnChange = n.confirmChanged
	n.HandleLocal(actionConfirmSubmit, n.confirmSubmit)
	n.HandleLocal(actionConfirmGet, n.confirmGet)
	n.HandleLocal(actionConfirmWithdraw, n.confirmWithdraw)
	n.Handle(string(capability.ConfirmList), n.confirmList)
	n.Handle(string(capability.ConfirmRead), n.confirmRead)
	n.Handle(string(capability.ConfirmAnswer), n.confirmAnswer)
	n.Handle(string(capability.PushConfig), n.pushConfig)
	n.Handle(string(capability.PushSubscribe), n.pushSubscribe)
	n.Handle(string(capability.PushUnsubscribe), n.pushUnsubscribe)
	return nil
}

// watchConfirms expires due requests, and the origin records and tokens
// past their life, even when nobody asks about them.
func (n *Node) watchConfirms() {
	t := time.NewTicker(confirmSweepEvery)
	defer t.Stop()
	for {
		select {
		case <-n.ctx.Done():
			return
		case <-t.C:
			n.cf.store.Sweep()
			n.sweepApprovals()
			n.sweepOrigins()
			n.sweepRoutes()
			if n.notices != nil {
				n.notices.Sweep()
			}
		}
	}
}

func confirmError(err error) error {
	switch {
	case errors.Is(err, confirm.ErrNotFound):
		return protocol.NewError(protocol.CodeBadRequest, "no such request")
	case errors.Is(err, confirm.ErrInvalid), errors.Is(err, confirm.ErrAnswer):
		return protocol.NewError(protocol.CodeBadRequest, "%v", err)
	case errors.Is(err, confirm.ErrFull):
		return protocol.NewError(protocol.CodeUnavailable, "too many pending requests")
	}
	return protocol.NewError(protocol.CodeUnavailable, "the request store failed: %v", err)
}

// mayRead: local callers and devices holding confirm.read see content.
func (n *Node) mayRead(c Caller) bool {
	if !c.Remote {
		return true
	}
	return n.deviceHas(c.Device, capability.ConfirmRead)
}

// qualifiedDevice: c is a paired device that may see and answer reserved
// confirmation requests (tether-mail, tether-auth, tether-share). It paired
// over the relay saying it keeps its key where the page cannot read it (a
// WebCrypto key in a browser; KeyStorage is set only by relay pairing, so
// devices paired over the tailnet count as exportable), and it holds both
// confirm.answer and confirm.read. The node itself and command-line
// devices never qualify.
func (n *Node) qualifiedDevice(c Caller) bool {
	if !c.Remote {
		return false
	}
	d := n.rem.roster.Get(c.Device)
	if d == nil || d.KeyStorage != capability.KeyNonExportable {
		return false
	}
	return n.deviceHas(c.Device, capability.ConfirmAnswer) && n.deviceHas(c.Device, capability.ConfirmRead)
}

// confirmLimited is what a caller that may not read a request's content
// gets: no summary, body, draft, choices or answer.
type confirmLimited struct {
	ID      string `json:"id"`
	Source  string `json:"source"`
	Title   string `json:"title"`
	State   string `json:"state"`
	Created int64  `json:"created"`
	Expires int64  `json:"expires"`
}

// confirmView is the one view every exit that returns a request's content
// goes through (confirm.read, confirm.get, confirm.submit meeting an
// existing id, confirm.withdraw): a reserved-source request (tether-mail,
// tether-auth, tether-share) only in full to a qualified device, every
// other request as before.
func (n *Node) confirmView(r confirm.Request, c Caller) any {
	if reservedConfirm(r.Source) && !n.qualifiedDevice(c) {
		return confirmLimited{ID: r.ID, Source: r.Source, Title: r.Title, State: r.State, Created: r.Created, Expires: r.Expires}
	}
	return r
}

func reservedConfirm(source string) bool {
	switch source {
	case sourceMail, sourceAuth, sourceShare:
		return true
	}
	return false
}

// errReservedConfirm refuses what only the node may do with tether-mail,
// tether-auth and tether-share requests; it names no content.
func errReservedConfirm(source string) error {
	return protocol.NewError(protocol.CodeBadRequest, "requests from source %s are made and withdrawn by the node only", source)
}

func errMailReserved() error { return errReservedConfirm(sourceMail) }

func (n *Node) deviceHas(id string, a capability.Action) bool {
	d := n.rem.roster.Get(id)
	return d != nil && d.Has(a)
}

func (n *Node) confirmSubmit(_ context.Context, _ Caller, args json.RawMessage) (any, error) {
	if len(args) > maxConfirmArgs {
		return nil, protocol.NewError(protocol.CodeBadRequest, "request larger than %d bytes", maxConfirmArgs)
	}
	var in confirm.Input
	if err := decodeArgs(args, &in); err != nil {
		return nil, err
	}
	if reservedConfirm(in.Source) {
		n.log.Info("confirm refused", "source", in.Source, "reason", "reserved")
		return nil, errReservedConfirm(in.Source)
	}
	if prev, err := n.cf.store.Get(in.ID); err == nil && reservedConfirm(prev.Source) {
		n.log.Info("confirm refused", "source", in.Source, "reason", "reserved")
		return nil, errReservedConfirm(prev.Source)
	}
	r, created, err := n.cf.store.Submit(in)
	if err != nil {
		if errors.Is(err, confirm.ErrInvalid) {
			n.log.Info("confirm refused", "source", in.Source, "reason", "invalid")
		}
		return nil, confirmError(err)
	}
	if !created && reservedConfirm(r.Source) { // the node took the id in between
		return nil, errReservedConfirm(r.Source)
	}
	if created {
		n.log.Info("confirm submitted", "id", r.ID, "source", r.Source)
	}
	return r, nil
}

func (n *Node) confirmGet(ctx context.Context, c Caller, args json.RawMessage) (any, error) {
	var a struct {
		ID     string `json:"id"`
		WaitMS int64  `json:"wait_ms"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	wait := time.Duration(a.WaitMS) * time.Millisecond
	if wait > maxConfirmWait {
		wait = maxConfirmWait
	}
	r, err := n.cf.store.Wait(ctx, a.ID, wait)
	if err != nil {
		return nil, confirmError(err)
	}
	return n.confirmView(r, c), nil
}

func (n *Node) confirmWithdraw(_ context.Context, c Caller, args json.RawMessage) (any, error) {
	var a struct {
		ID string `json:"id"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if prev, err := n.cf.store.Get(a.ID); err == nil && reservedConfirm(prev.Source) {
		return nil, errReservedConfirm(prev.Source)
	}
	r, err := n.cf.store.Withdraw(a.ID)
	if err != nil {
		return nil, confirmError(err)
	}
	return n.confirmView(r, c), nil
}

// confirmItem is a list row: content only for callers that may read it.
type confirmItem struct {
	ID       string          `json:"id"`
	Source   string          `json:"source"`
	State    string          `json:"state"`
	Title    string          `json:"title,omitempty"`
	Summary  string          `json:"summary,omitempty"`
	Created  int64           `json:"created"`
	Expires  int64           `json:"expires"`
	Settled  int64           `json:"settled,omitempty"`
	Answered *confirm.Answer `json:"answer,omitempty"`
}

func (n *Node) confirmList(_ context.Context, c Caller, _ json.RawMessage) (any, error) {
	read, qualified := n.mayRead(c), n.qualifiedDevice(c)
	list := n.cf.store.List()
	out := make([]confirmItem, 0, len(list))
	for _, r := range list {
		it := confirmItem{ID: r.ID, Source: r.Source, State: r.State, Created: r.Created, Expires: r.Expires, Settled: r.Settled}
		switch {
		case reservedConfirm(r.Source) && !qualified:
			if read {
				it.Title = r.Title
			}
		case read:
			it.Title, it.Summary, it.Answered = r.Title, r.Summary, r.Answer
		}
		out = append(out, it)
	}
	return map[string]any{"requests": out, "pending": n.cf.store.Pending()}, nil
}

func (n *Node) confirmRead(_ context.Context, c Caller, args json.RawMessage) (any, error) {
	var a struct {
		ID string `json:"id"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	r, err := n.cf.store.Get(a.ID)
	if err != nil {
		return nil, confirmError(err)
	}
	return n.confirmView(r, c), nil
}

func (n *Node) confirmAnswer(_ context.Context, c Caller, args json.RawMessage) (any, error) {
	if len(args) > maxConfirmArgs {
		return nil, protocol.NewError(protocol.CodeBadRequest, "answer larger than %d bytes", maxConfirmArgs)
	}
	var a struct {
		ID     string `json:"id"`
		Result string `json:"result"`
		Choice string `json:"choice"`
		Text   string `json:"text"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	device := c.Device
	if !c.Remote {
		device = "local"
	}
	if prev, err := n.cf.store.Get(a.ID); err == nil && reservedConfirm(prev.Source) && !n.qualifiedDevice(c) {
		n.log.Info("confirm answer refused", "id", prev.ID, "source", prev.Source, "device", device, "reason", "not_qualified")
		return nil, protocol.NewError(protocol.CodeUnauthorized, "only a phone or browser paired over the relay, keeping its key unreadable and holding confirm.answer and confirm.read, may answer this request")
	}
	r, err := n.cf.store.Answer(a.ID, confirm.Answer{Result: a.Result, Choice: a.Choice, Text: a.Text, Device: device})
	if errors.Is(err, confirm.ErrSettled) {
		return map[string]any{"request": r.Brief(), "already": true}, nil
	}
	if err != nil {
		return nil, confirmError(err)
	}
	n.log.Info("confirm answered", "id", r.ID, "source", r.Source, "state", r.State, "device", device)
	return map[string]any{"request": r.Brief(), "already": false}, nil
}

func (n *Node) pushSubject() string {
	if s := n.cfg.Push.Subject; s != "" {
		return s
	}
	if host := n.cfg.Relay.Host(); host != "" {
		return "https://" + host
	}
	return "https://tether.invalid"
}

// sender is the push sender, nil while push is off or has no keys.
func (cf *confirmNode) sender() *webpush.Sender {
	cf.pushMu.RLock()
	defer cf.pushMu.RUnlock()
	return cf.push
}

// send posts m to sub with the keys of now.
func (cf *confirmNode) send(ctx context.Context, sub webpush.Subscription, m webpush.Message) (int, error) {
	cf.pushMu.RLock()
	s := *cf.push
	cf.pushMu.RUnlock()
	return s.Send(ctx, sub, m)
}

// setPushKeys makes k the keys pushes go out with, starting the sender
// when there was none.
func (cf *confirmNode) setPushKeys(k webpush.Keys, subject string) {
	cf.pushMu.Lock()
	defer cf.pushMu.Unlock()
	if cf.push == nil {
		cf.push = &webpush.Sender{Subject: subject}
	}
	cf.push.Keys = k
}

func (n *Node) pushConfig(_ context.Context, c Caller, _ json.RawMessage) (any, error) {
	s := n.cf.sender()
	if s == nil {
		return map[string]any{"enabled": false}, nil
	}
	n.cf.pushMu.RLock()
	pub := s.Keys.Public
	n.cf.pushMu.RUnlock()
	on := false
	if c.Device != "" {
		for _, sub := range n.pushTargets() {
			if sub.Device == c.Device {
				on = true
				break
			}
		}
	}
	return map[string]any{"enabled": true, "public_key": pub, "shared": n.acct.sharesPush(), "subscribed": on}, nil
}

func (n *Node) pushSubscribe(_ context.Context, c Caller, args json.RawMessage) (any, error) {
	if n.cf.sender() == nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "push is not enabled on this computer")
	}
	if !c.Remote {
		return nil, protocol.NewError(protocol.CodeBadRequest, "only a paired device can subscribe")
	}
	var a struct {
		Endpoint string `json:"endpoint"`
		Keys     struct {
			P256dh string `json:"p256dh"`
			Auth   string `json:"auth"`
		} `json:"keys"`
		Mute []string `json:"mute"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	mute, err := webpush.NormMute(a.Mute)
	if err != nil {
		return nil, protocol.NewError(protocol.CodeBadRequest, "%v", err)
	}
	sub := webpush.Subscription{Device: c.Device, Endpoint: a.Endpoint, P256dh: a.Keys.P256dh, Auth: a.Keys.Auth, Added: n.now().UnixMilli(), Mute: mute}
	if err := n.cf.subs.Add(sub); err != nil {
		return nil, protocol.NewError(protocol.CodeBadRequest, "%v", err)
	}
	n.log.Info("push subscribed", "device", c.Device, "service", endpointHost(a.Endpoint), "mute", mute)
	n.acct.shareSub(sub)
	return map[string]bool{"subscribed": true}, nil
}

func (n *Node) pushUnsubscribe(_ context.Context, c Caller, args json.RawMessage) (any, error) {
	var a struct {
		Endpoint string `json:"endpoint"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if !c.Remote {
		return nil, protocol.NewError(protocol.CodeBadRequest, "only a paired device can unsubscribe")
	}
	if err := n.cf.subs.Remove(c.Device, a.Endpoint); err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "%v", err)
	}
	n.acct.dropSubs(c.Device, a.Endpoint)
	return map[string]bool{"unsubscribed": true}, nil
}

// pushForget drops a revoked device's subscriptions here; the account
// roster's are dropped by the revocation itself.
func (n *Node) pushForget(device string) {
	if n.cf == nil {
		return
	}
	if err := n.cf.subs.Remove(device, ""); err != nil {
		n.log.Error("push: subscriptions of a revoked device not removed", "device", device, "err", err.Error())
	}
}

// pushTargets is every subscription to push to: this computer's (checked
// when they were added) and the account roster's, each of those checked
// as one added here would be; once per endpoint. Where the roster holds a
// later subscription of the same device and endpoint (the kinds turned off
// changed on another computer), its mute wins.
func (n *Node) pushTargets() []webpush.Subscription {
	seen := map[string]int{}
	var out []webpush.Subscription
	for _, sub := range n.cf.subs.All() {
		seen[sub.Endpoint] = len(out)
		out = append(out, sub)
	}
	for _, sub := range n.acct.subs() {
		if webpush.Check(sub) != nil {
			continue
		}
		if i, ok := seen[sub.Endpoint]; ok {
			if mine := &out[i]; mine.Device == sub.Device && sub.Added > mine.Added {
				mine.Mute = sub.Mute
			}
			continue
		}
		seen[sub.Endpoint] = len(out)
		out = append(out, sub)
	}
	return out
}

func endpointHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "?"
	}
	return strings.ToLower(u.Hostname())
}

// confirmNotice is the push for one change. nd is this computer, so a tap
// opens the request here rather than on whichever computer the phone was
// showing.
func (n *Node) confirmNotice(ch confirm.Change) webpush.Message {
	m := webpush.Message{Type: "confirm", ID: ch.Request.ID, Pending: ch.Pending, Node: n.rem.id.ID()}
	if !ch.Added {
		m.Type = "settled"
		m.State = ch.Request.State
	}
	return m
}

// pushSkipEvery is how often the same reason for sending nothing is logged.
const pushSkipEvery = time.Minute

// noteNoPush logs, at most once a minute per reason, why a push went to
// nobody. counts is set when the reason is that no subscription was eligible:
// targets is how many there were, skipped how many mayPush turned down.
func (n *Node) noteNoPush(reason, kind, id string, targets, skipped int, counts bool) {
	if n == nil || n.cf == nil || n.log == nil {
		return
	}
	now := n.now()
	n.cf.skipMu.Lock()
	if n.cf.skipAt == nil {
		n.cf.skipAt = map[string]time.Time{}
	}
	if at, ok := n.cf.skipAt[reason]; ok && now.Sub(at) < pushSkipEvery {
		n.cf.skipMu.Unlock()
		return
	}
	n.cf.skipAt[reason] = now
	n.cf.skipMu.Unlock()
	if counts {
		n.log.Info("push not sent", "reason", reason, "kind", kind, "id", id, "targets", targets, "skipped", skipped)
		return
	}
	n.log.Info("push not sent", "reason", reason, "kind", kind, "id", id)
}

// confirmChanged broadcasts a content-free change and pushes it; a
// tether-mail request's change is also handed to the mail client, which
// reads the request's state from the store itself.
func (n *Node) confirmChanged(ch confirm.Change) {
	r := ch.Request
	n.EmitData(eventConfirmChanged, "", map[string]any{"id": r.ID, "source": r.Source, "state": r.State, "pending": ch.Pending})
	if !ch.Added {
		n.log.Info("confirm settled", "id", r.ID, "source", r.Source, "state", r.State)
		n.shareConfirmSettled(r)
		n.authConfirmSettled(r)
	}
	if r.Source == sourceMail && n.cf.mailChanged != nil {
		n.cf.mailChanged(r.ID)
	}
	msg := n.confirmNotice(ch)
	if n.cf.sender() == nil {
		if n.cfg.Push.Enabled {
			n.noteNoPush("no VAPID", msg.Type, msg.ID, 0, 0, false)
		}
		return
	}
	select {
	case n.cf.queue <- msg:
	default:
		n.log.Warn("push queue full; change not pushed", "id", r.ID)
	}
}

// pushWorker sends queued pushes one after another, so a request's
// "settled" never overtakes its "confirm"; a "confirm" for a request
// already settled is skipped.
func (n *Node) pushWorker() {
	for {
		select {
		case <-n.ctx.Done():
			return
		case msg := <-n.cf.queue:
			if msg.Type == "confirm" {
				if r, err := n.cf.store.Get(msg.ID); err != nil || r.State != confirm.Pending {
					continue
				}
			}
			n.pushAll(msg)
		}
	}
}

func (n *Node) pushAll(msg webpush.Message) {
	cf := n.cf
	if cf.sender() == nil {
		if n.cfg.Push.Enabled {
			n.noteNoPush("no VAPID", msg.Type, msg.ID, 0, 0, false)
		}
		return
	}
	targets := n.pushTargets()
	sent := 0
	skipped := 0
	for _, sub := range targets {
		if !n.mayPush(sub, msg) {
			skipped++
			continue
		}
		sent++
		ctx, cancel := context.WithTimeout(n.ctx, 20*time.Second)
		code, err := cf.send(ctx, sub, n.originFor(sub.Device, msg))
		cancel()
		host := endpointHost(sub.Endpoint)
		if webpush.Gone(code) {
			_ = cf.subs.RemoveEndpoint(sub.Endpoint)
			n.acct.dropSubs("", sub.Endpoint)
			n.log.Info("push subscription gone", "kind", msg.Type, "id", msg.ID, "device", sub.Device, "service", host, "status", code)
			continue
		}
		if err != nil {
			n.log.Warn("push failed", "kind", msg.Type, "id", msg.ID, "device", sub.Device, "service", host, "status", code)
			continue
		}
		n.log.Info("push sent", "kind", msg.Type, "id", msg.ID, "device", sub.Device, "service", host, "status", code)
	}
	if sent == 0 {
		n.noteNoPush("no target", msg.Type, msg.ID, len(targets), skipped, true)
	}
}
