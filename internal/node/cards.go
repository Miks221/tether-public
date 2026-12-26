package node

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/webpush"
)

const maxCardPattern = 1000 // bytes of a node.toml card pattern

// compileCards turns node.toml's [[cursor.cards]] into rules. They pass the
// same check as the built-in tables, and none may name a button of billing
// or quota cards as a label to press.
func compileCards(specs []config.CardRule) ([]adapters.Rule, error) {
	var errs []error
	out := make([]adapters.Rule, 0, len(specs))
	entry := make([]int, 0, len(specs)) // index in specs of each rule in out
	for i, s := range specs {
		r := adapters.Rule{Class: s.Class, Buttons: s.Buttons, Accept: s.Accept, Reject: s.Reject, Both: s.Both}
		if s.Text != "" {
			if len(s.Text) > maxCardPattern {
				errs = append(errs, fmt.Errorf("cursor.cards[%d]: text is longer than %d bytes", i, maxCardPattern))
				continue
			}
			re, err := regexp.Compile(s.Text)
			if err != nil {
				errs = append(errs, fmt.Errorf("cursor.cards[%d]: text: %w", i, err))
				continue
			}
			r.Text = re
		}
		if err := r.Check(); err != nil {
			errs = append(errs, fmt.Errorf("cursor.cards[%d]: %w", i, err))
			continue
		}
		out = append(out, r)
		entry = append(entry, i)
	}
	noClick := adapters.NoClick(adapters.BuiltinRules(), out)
	for k, r := range out {
		for _, l := range append(append([]string(nil), r.Accept...), r.Reject...) {
			if noClick[l] {
				errs = append(errs, fmt.Errorf("cursor.cards[%d]: %q is a button of billing / quota cards and is never pressed; it cannot be an accept or reject label", entry[k], l))
			}
		}
	}
	return out, errors.Join(errs...)
}

// errNoClick: the label belongs to billing / quota cards.
var errNoClick = errors.New("billing and quota buttons are never pressed")

// cardTable is what one bridge connection classifies its cards with:
// node.toml's rules first, then the table of the adapter the script was
// written for. labels are the button labels the script is told to scan.
type cardTable struct {
	rules  []adapters.Rule
	labels []string
	known  bool // the script's version has an adapter table
}

func (n *Node) cardTable(version string) cardTable {
	rules := append([]adapters.Rule(nil), n.cards...)
	var scan []string
	a, ok := adapters.For(version)
	if ok && a.Rules != nil {
		rules = append(rules, a.Rules()...)
	}
	if ok && a.CardLabels != nil {
		scan = a.CardLabels()
	}
	return cardTable{rules: rules, labels: adapters.Labels(rules, scan...), known: ok && a.Rules != nil}
}

// rule is the rule a card falls under; class unknown when none matches.
func (t cardTable) rule(c Card) adapters.Rule {
	r, _ := adapters.Classify(t.rules, c.Text, c.Buttons)
	return r
}

// Event types of conversation.event written by the interrupt policy. Both
// reach every subscriber, not only watchers of the conversation.
const (
	eventInterrupt = "interrupt"
	eventApproval  = "approval"
)

// interruptEvent is the data of an interrupt or approval conversation.event.
type interruptEvent struct {
	Type    string   `json:"type"`             // interrupt | approval
	Class   string   `json:"class,omitempty"`  // interrupt class
	Action  string   `json:"action,omitempty"` // resume | continue | accept | dismiss | allow | deny | skip | notify
	Auto    bool     `json:"auto,omitempty"`   // taken by the policy rather than a client
	Reason  string   `json:"reason,omitempty"` // notify only: limit | auto-limit | put-back | hook | failed | account
	CardID  string   `json:"card_id,omitempty"`
	Text    string   `json:"text,omitempty"`
	Restore string   `json:"restore,omitempty"` // the draft Cursor put back into its input; for the client, never logged
	Buttons []string `json:"buttons,omitempty"`
	Attempt int      `json:"attempt,omitempty"` // auto-resume: the attempt in a row this was, or for auto-limit how many there were
	WaitMS  int64    `json:"wait_ms,omitempty"` // auto-resume: the wait before it
	quiet   bool     // a notify that is not pushed: someone stopped the turn, or automatic handling has it
	pushRef string   // what a push about it is about, when the card id does not tell one stop from the next
}

// cardConversation is the conversation a card belongs to: the composer it
// sits in, else the one in front of its window.
func cardConversation(k Card, active string) string {
	if k.Conversation != "" {
		return k.Conversation
	}
	return active
}

// onCards runs the interrupt policy on the cards that appeared in a window
// since its previous report. The actions wait for the script's answers,
// which the bridge read loop delivers, so they run on their own goroutine;
// policyMu keeps them in order. Nothing waits for a conversation's line under
// policyMu: the automatic 继续 does that on a goroutine of its own.
func (n *Node) onCards(c *bridgeConn, prev, st BridgeState) {
	seen := make(map[string]bool, len(prev.Cards))
	for _, k := range prev.Cards {
		seen[k.ID] = true
	}
	var fresh []Card
	for _, k := range st.Cards {
		if !seen[k.ID] && k.Class != adapters.ClassModelTerms {
			fresh = append(fresh, k)
		}
	}
	if len(fresh) == 0 {
		return
	}
	go func() {
		n.policyMu.Lock()
		defer n.policyMu.Unlock()
		for _, k := range fresh {
			if n.ctx.Err() != nil {
				return
			}
			n.applyPolicy(c, cardConversation(k, st.Active), k)
		}
	}()
}

// applyPolicy: network -> Resume (or 继续) within the per-turn budget;
// stopped -> ask the clients (their 继续 presses its button), unless
// tellStops will say that stop by hand; model-terms
// -> accept when policy.auto_accept_model_terms, else ask the clients;
// quota / billing -> report only, never click; approval -> ask the
// clients, approval.answer clicks; unknown -> the ui event is all. With
// auto-resume on, network and stopped cards go to its attempts instead,
// and a billing card is reported and gets 继续 there (autoresume.go).
func (n *Node) applyPolicy(c *bridgeConn, conv string, k Card) {
	rule := c.table.rule(k)
	if rule.Class == adapters.ClassStopped {
		// once per appearance, never its words: what confirms a new kind of card
		n.log.Info("stopped card", "conversation", conv, "card", k.ID, "buttons", k.Buttons, "text_len", utf8.RuneCountInString(k.Text), "private", k.Private)
	}
	auto := n.autoResumeOn()
	switch rule.Class {
	case adapters.ClassNetwork, adapters.ClassStopped:
		switch {
		case auto:
			n.arCard(c, conv, k, rule)
		case rule.Class == adapters.ClassNetwork:
			n.autoNetwork(c, conv, k, rule)
		case n.handStopTold(conv):
			// tellStops says it once, quietly; the box Cursor redraws with new words is a new card id each time
		default:
			n.notify(conv, rule.Class, k, "")
		}
	case adapters.ClassModelTerms:
		// Scheduled independently by trackModelTermsLocked; never blocks other cards.
		return
	case adapters.ClassQuota, adapters.ClassBilling:
		if auto && rule.Class == adapters.ClassBilling {
			// told; automatic resume tries it, and pushes when it gives up
			n.emitInterrupt(conv, interruptEvent{Type: eventInterrupt, Class: rule.Class, Action: "notify", CardID: k.ID, Text: clientText(k), Buttons: k.Buttons, quiet: true})
			n.arCard(c, conv, k, rule)
			break
		}
		n.notify(conv, rule.Class, k, "")
	case adapters.ClassApproval:
		n.emitInterrupt(conv, interruptEvent{Type: eventApproval, CardID: k.ID, Text: clientText(k), Buttons: k.Buttons})
	}
}

// autoNetwork presses the card's Resume / Try again, or sends 继续 when it
// has neither, at most policy.network_resume_limit times per turn. The 继续
// waits in the conversation's line like conversation.send, outside the
// policy (continueInLine).
func (n *Node) autoNetwork(c *bridgeConn, conv string, k Card, rule adapters.Rule) {
	if n.owned(conv) {
		return
	}
	if !n.takeResume(conv) {
		n.notify(conv, rule.Class, k, "limit")
		return
	}
	if label := rule.AcceptLabel(k.Buttons); label != "" {
		if err := n.clickCard(n.ctx, c, k.ID, label); err != nil {
			n.log.Warn("network resume failed", "conversation", conv, "card", k.ID, "err", err.Error())
			n.notify(conv, rule.Class, k, "failed")
			return
		}
		n.emitInterrupt(conv, interruptEvent{Type: eventInterrupt, Class: rule.Class, Action: "resume", Auto: true, CardID: k.ID})
		return
	}
	if !validConv(conv) {
		n.notify(conv, rule.Class, k, "failed")
		return
	}
	go n.continueInLine(conv, k, rule)
}

// continueInLine types 继续 for network card k of conv. Like any message it
// waits until no send or dispatch into the conversation is in flight, and
// nothing is typed after Close. Once in line it looks again: when no window
// shows the card for conv any more, or the conversation runs, nothing is
// typed and the recovery goes back to the turn's budget. A conversation that
// runs after this 继续 waited for another send runs that send's turn, which
// needs nobody. One that runs although nothing held the line showed the card
// while its turn still runs; 继续 would be refused, so the clients are told
// the automatic handling did not work.
func (n *Node) continueInLine(conv string, k Card, rule adapters.Rule) {
	if n.owned(conv) {
		return
	}
	done, waited, err := n.lineUp(n.ctx, conv)
	if err != nil {
		return
	}
	defer done()
	if n.ctx.Err() != nil {
		return
	}
	reason := ""
	if !n.cardShownFor(k.ID, conv) {
		reason = "card-gone"
	} else if n.Generating(conv) {
		reason = "running"
	}
	if reason != "" {
		n.giveBackResume(conv)
		n.log.Info("network continue dropped", "conversation", conv, "reason", reason, "waited", waited)
		if reason == "running" && !waited {
			n.notify(conv, rule.Class, k, "failed")
		}
		return
	}
	ctx, cancel := context.WithTimeout(n.ctx, 30*time.Second)
	defer cancel()
	err = retryCreating(ctx, func() error {
		if !n.cardShownFor(k.ID, conv) || n.Generating(conv) {
			return errRecoveryUnneeded
		}
		n.markRecovering(conv)
		err := n.br.Send(ctx, conv, continueText, "", "")
		if bridgeCreating(err) {
			n.clearDispatched(conv)
		}
		return err
	}, 10, 2*time.Second)
	if errors.Is(err, errRecoveryUnneeded) {
		n.giveBackResume(conv)
		return
	}
	if err != nil {
		n.log.Warn("network continue failed", "conversation", conv, "card", k.ID, "err", err.Error())
		n.notify(conv, rule.Class, k, "failed")
		return
	}
	n.emitInterrupt(conv, interruptEvent{Type: eventInterrupt, Class: rule.Class, Action: "continue", Auto: true, CardID: k.ID})
}

// handStopTold: tellStops will say conv stopped by hand, so the Resume box
// is not told again. A hand stop it does not say (not seen running, or
// noticePlan has nothing to say) is told from the card.
func (n *Node) handStopTold(conv string) bool {
	s, ok := n.stopOf(conv)
	if !ok || (s.Shape != stopHand && !byHand[s.AbortReason]) {
		return false
	}
	_, told := n.stopToTell(s)
	return told
}

// notify reports a card that needs a person (or is only reported).
func (n *Node) notify(conv, class string, k Card, reason string) {
	n.emitInterrupt(conv, interruptEvent{Type: eventInterrupt, Class: class, Action: "notify", Reason: reason, CardID: k.ID, Text: clientText(k), Buttons: k.Buttons})
}

// clientText is the card text a client and the event log may see. The node
// keeps the reported text for every decision; a box next to an editor or
// messages that no rule claims by its words (unknown, or stopped, which is
// claimed by its buttons alone) may hold someone's words, so it goes out
// without its text.
func clientText(k Card) string {
	if k.Private && (k.Class == adapters.ClassUnknown || k.Class == adapters.ClassStopped) {
		return ""
	}
	return k.Text
}

// clientCards copies cards for a ui event with clientText applied.
func clientCards(cards []Card) []Card {
	if cards == nil {
		return nil
	}
	out := make([]Card, len(cards))
	for i, k := range cards {
		k.Text = clientText(k)
		out[i] = k
	}
	return out
}

// emitInterrupt writes the event; the log line names the card, never its text.
func (n *Node) emitInterrupt(conv string, ev interruptEvent) {
	n.EmitData(protocol.EventConversation, conv, ev)
	n.log.Info("interrupt", "conversation", conv, "type", ev.Type, "class", ev.Class, "action", ev.Action, "auto", ev.Auto, "reason", ev.Reason, "card", ev.CardID,
		"attempt", ev.Attempt, "wait_ms", ev.WaitMS)
	n.interruptPush(conv, ev)
}

// interruptPush: an approval, a question or a model's terms waiting for the
// owner is an ask push; a stop the clients are told about is an error push,
// except a quiet one and the auto-resume cap, which arLimit pushes itself.
// A stop: card names the conversation, not the stop: without a pushRef it
// counts as no ref.
func (n *Node) interruptPush(conv string, ev interruptEvent) {
	ref := ev.pushRef
	if ref == "" && !strings.HasPrefix(ev.CardID, arStopPrefix) {
		ref = ev.CardID
	}
	switch {
	case ev.Type == eventApproval:
		n.askRoute(hostCursor, conv, ref, "approval")
	case ev.Type != eventInterrupt || ev.Action != "notify" || ev.quiet || ev.Reason == reasonAutoCap:
	case ev.Class == adapters.ClassApproval:
		n.askRoute(hostCursor, conv, ref, "approval")
	case ev.Class == askClass || ev.Class == adapters.ClassModelTerms:
		n.askRoute(hostCursor, conv, ref, "")
	case ev.Class == adapters.ClassNetwork, ev.Class == adapters.ClassStopped, ev.Class == adapters.ClassQuota, ev.Class == adapters.ClassBilling:
		n.convPush(webpush.KindError, hostCursor, conv, ref)
	}
}

// takeResume uses one automatic network recovery of conv's current turn;
// false once policy.network_resume_limit is spent.
func (n *Node) takeResume(conv string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.resumes[conv] >= n.cfg.Policy.NetworkResumeLimit {
		return false
	}
	n.resumes[conv]++
	return true
}

// giveBackResume returns a recovery takeResume handed out that was not used.
func (n *Node) giveBackResume(conv string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.resumes[conv]--; n.resumes[conv] <= 0 {
		delete(n.resumes, conv)
	}
}

// newTurnLocked gives conv a fresh recovery budget: its turn completed or a
// client sent it a message. Caller holds n.mu.
func (n *Node) newTurnLocked(conv string) { delete(n.resumes, conv) }

// clickCard presses a button. Every press goes through here, and labels of
// billing / quota cards are refused without asking the script anything. A
// press on a network card resumes the interrupted turn, so the queue of its
// conversation waits for that turn (markRecovering).
func (n *Node) clickCard(ctx context.Context, c *bridgeConn, cardID, label string) error {
	return n.clickCardFocused(ctx, c, cardID, label, false)
}

func (n *Node) clickCardFocused(ctx context.Context, c *bridgeConn, cardID, label string, requireFocus bool) error {
	return n.clickCardExpected(ctx, c, cardID, label, requireFocus, nil)
}

func (n *Node) clickCardExpected(ctx context.Context, c *bridgeConn, cardID, label string, requireFocus bool, expected *modelTermsPending) error {
	if requireFocus && n.br.focused() != c {
		return &errBridge{reason: "not-focused"}
	}
	if adapters.NoClick(adapters.BuiltinRules(), n.cards)[label] {
		n.log.Warn("card press refused: billing / quota button", "card", cardID)
		return errNoClick
	}
	if n.moltenRefuses(bridgeOpTarget(c, "click", map[string]any{"card_id": cardID})) {
		return errMoltenExit
	}
	c.mu.Lock()
	st := c.state
	var found bool
	var reserved *modelTermsPending
	for _, k := range st.Cards {
		if k.ID != cardID {
			continue
		}
		found = true
		if k.Class == adapters.ClassModelTerms {
			p := c.terms[cardID]
			if p == nil || p.attempted || (expected != nil && p != expected) {
				c.mu.Unlock()
				return errCardHandled
			}
			n.termsMu.Lock()
			if n.termsAttempts[c.hello] == nil {
				if n.termsAttempts == nil {
					n.termsAttempts = map[BridgeHello]map[string]bool{}
				}
				n.termsAttempts[c.hello] = map[string]bool{}
			}
			if n.termsAttempts[c.hello][cardID] {
				n.termsMu.Unlock()
				c.mu.Unlock()
				return errCardHandled
			}
			n.termsAttempts[c.hello][cardID] = true
			n.termsMu.Unlock()
			p.attempted = true
			reserved = p
		}
	}
	c.mu.Unlock()
	if !found {
		return &errBridge{reason: "not-found"}
	}
	for _, k := range st.Cards {
		if k.ID == cardID && (k.Class == adapters.ClassNetwork || k.Class == adapters.ClassStopped) {
			n.markRecovering(cardConversation(k, st.Active))
		}
	}
	args := map[string]any{"card_id": cardID, "label": label}
	if requireFocus {
		args["require_focus"] = true
	}
	_, err := n.br.call(ctx, c, "click", args, bridgeCallTimeout)
	var eb *errBridge
	if reserved != nil && errors.As(err, &eb) && !strings.HasPrefix(eb.reason, "failed:") {
		// The script refused before pressing anything (the card or its button
		// is not on the page): this appearance's one click is still to come.
		n.releaseTermsClick(c, reserved)
	}
	return err
}

// releaseTermsClick gives back the reservation p made when nothing was pressed.
func (n *Node) releaseTermsClick(c *bridgeConn, p *modelTermsPending) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.terms[p.card.ID] != p {
		return
	}
	p.attempted = false
	n.termsMu.Lock()
	defer n.termsMu.Unlock()
	if ids := n.termsAttempts[c.hello]; ids != nil {
		delete(ids, p.card.ID)
		if len(ids) == 0 {
			delete(n.termsAttempts, c.hello)
		}
	}
}

// dropTermsAttempts forgets the clicks recorded for runs of Cursor not in
// live: their windows are gone, and a window of a later run is new.
func (n *Node) dropTermsAttempts(live map[cursorInstance]bool) {
	n.termsMu.Lock()
	defer n.termsMu.Unlock()
	for hello := range n.termsAttempts {
		if !live[hello.instance()] {
			delete(n.termsAttempts, hello)
		}
	}
}

// cardOfClass finds a card of the class: with conv, a card of that
// conversation in any window; without, any card in the front window.
func (n *Node) cardOfClass(conv, class string) (*bridgeConn, Card, adapters.Rule, bool) {
	conns := n.br.list()
	if conv == "" {
		front := n.br.pick("")
		if front == nil {
			return nil, Card{}, adapters.Rule{}, false
		}
		conns = []*bridgeConn{front}
	}
	return cardOfClassIn(conns, conv, class)
}

func cardOfClassIn(conns []*bridgeConn, conv, class string) (*bridgeConn, Card, adapters.Rule, bool) {
	for _, c := range conns {
		st := c.snapshot()
		for _, k := range st.Cards {
			if conv != "" && cardConversation(k, st.Active) != conv {
				continue
			}
			if r := c.table.rule(k); r.Class == class {
				return c, k, r, true
			}
		}
	}
	return nil, Card{}, adapters.Rule{}, false
}

// cardOnScreen finds a card by id in any window.
func (n *Node) cardOnScreen(id string) (*bridgeConn, Card, string, bool) {
	for _, c := range n.br.list() {
		st := c.snapshot()
		for _, k := range st.Cards {
			if k.ID == id {
				return c, k, cardConversation(k, st.Active), true
			}
		}
	}
	return nil, Card{}, "", false
}

// cardShownFor reports whether any window shows the card with id as one of
// conv's. A card in no composer has the same id in every window that shows
// it, and in each it belongs to the conversation in front.
func (n *Node) cardShownFor(id, conv string) bool {
	for _, c := range n.br.list() {
		st := c.snapshot()
		for _, k := range st.Cards {
			if k.ID == id && cardConversation(k, st.Active) == conv {
				return true
			}
		}
	}
	return false
}

// resumeCard presses Resume / Try again on a network or stopped card of
// conv, if one is shown (agent.continue). A press that does not take falls
// back to the caller's 继续 message.
func (n *Node) resumeCard(ctx context.Context, conv string, front *bridgeConn) (bool, error) {
	if conv != "" && n.owned(conv) {
		return false, nil
	}
	conns := n.br.list()
	if conv == "" {
		conns = nil
		if f := n.br.pick(""); f != nil {
			conns = []*bridgeConn{f}
		}
	}
	if front != nil {
		if !n.br.isFront(front, conv) {
			return false, bridgeError("continue", &errBridge{reason: "not-focused"})
		}
		conns = []*bridgeConn{front}
	}
	c, k, rule, ok := cardOfClassIn(conns, conv, adapters.ClassNetwork)
	if !ok {
		c, k, rule, ok = cardOfClassIn(conns, conv, adapters.ClassStopped)
	}
	if !ok {
		return false, nil
	}
	label := rule.AcceptLabel(k.Buttons)
	if label == "" {
		return false, nil
	}
	if err := n.clickCardFocused(ctx, c, k.ID, label, front != nil); err != nil {
		n.log.Warn("resume failed; sending 继续 instead", "conversation", conv, "card", k.ID, "err", err.Error())
		return false, nil
	}
	n.emitInterrupt(cardConversation(k, c.snapshot().Active), interruptEvent{Type: eventInterrupt, Class: rule.Class, Action: "resume", CardID: k.ID})
	return true, nil
}

var errRecoveryUnneeded = errors.New("network recovery is no longer needed")

// retryCreating retries only a refusal made before any UI mutation. Ten
// retries spaced two seconds apart keep recovery bounded by its 30 s context.
func retryCreating(ctx context.Context, send func() error, retries int, interval time.Duration) error {
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := send()
		if !bridgeCreating(err) || attempt >= retries {
			return err
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

var errCardHandled = errors.New("model-terms card already handled")

type modelTermsPending struct {
	card      Card
	conv      string
	until     time.Time
	cancel    context.CancelFunc
	attempted bool // a client or the fallback has reserved its only click
}

// trackModelTermsLocked follows appearances before a bridge report is published.
// The caller holds c.mu so state and its pending cards become visible together.
// Disappearance during grace is evidence of external handling; disconnect is not,
// and neither is a card missing from a report the script cut short. A window
// is named with its run of Cursor (BridgeHello), so a restarted Cursor's
// windows start afresh; records of earlier runs go when a window registers.
func (n *Node) trackModelTermsLocked(c *bridgeConn, st BridgeState) []*modelTermsPending {
	if c.terms == nil {
		c.terms = map[string]*modelTermsPending{}
	}
	shown := map[string]Card{}
	for _, k := range st.Cards {
		if k.Class == adapters.ClassModelTerms {
			shown[k.ID] = k
		}
	}
	n.termsMu.Lock()
	defer n.termsMu.Unlock()
	attempts := n.termsAttempts[c.hello]
	if !st.CardsIncomplete {
		for id := range attempts {
			if _, ok := shown[id]; !ok {
				delete(attempts, id)
			}
		}
		if len(attempts) == 0 {
			delete(n.termsAttempts, c.hello)
		}
	}
	var external []*modelTermsPending
	for id, p := range c.terms {
		if _, ok := shown[id]; ok || st.CardsIncomplete {
			continue
		}
		p.cancel()
		delete(c.terms, id)
		if !p.attempted && time.Now().Before(p.until) {
			external = append(external, p)
		}
	}
	for id, k := range shown {
		if c.terms[id] != nil {
			continue
		}
		ctx, cancel := context.WithCancel(n.ctx)
		_, tried := attempts[id]
		p := &modelTermsPending{card: k, conv: cardConversation(k, st.Active), until: time.Now().Add(time.Duration(n.cfg.Policy.ModelTermsGrace)), cancel: cancel, attempted: tried}
		c.terms[id] = p
		if !p.attempted {
			go n.modelTermsAfterGrace(ctx, c, p)
		}
	}
	return external
}

func (n *Node) forgetModelTerms(c *bridgeConn) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, p := range c.terms {
		p.cancel()
	}
	c.terms = nil
}

func (n *Node) modelTermsAfterGrace(ctx context.Context, c *bridgeConn, p *modelTermsPending) {
	timer := time.NewTimer(time.Until(p.until))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return
	case <-timer.C:
	}
	n.policyMu.Lock()
	defer n.policyMu.Unlock()
	if ctx.Err() != nil {
		return
	}
	rule := c.table.rule(p.card)
	label := rule.AcceptLabel(p.card.Buttons)
	refused := n.moltenRefuses(p.conv)
	c.mu.Lock()
	if c.terms[p.card.ID] != p || p.attempted {
		c.mu.Unlock()
		return
	}
	if !n.cfg.Policy.AutoAcceptModelTerms || label == "" || refused {
		// Keep the decision and event ordered with manual click reservations.
		n.notify(p.conv, rule.Class, p.card, "")
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	// Disappearance cancels the grace wait, not an already reserved click:
	// the script may report the vanished card before this goroutine reads its reply.
	if err := n.clickCardExpected(n.ctx, c, p.card.ID, label, false, p); err != nil {
		if ctx.Err() != nil || errors.Is(err, errCardHandled) {
			return
		}
		n.log.Warn("model terms accept failed", "conversation", p.conv, "card", p.card.ID, "err", err.Error())
		c.mu.Lock()
		if c.terms[p.card.ID] == p && n.ctx.Err() == nil {
			n.notify(p.conv, rule.Class, p.card, "failed")
		}
		c.mu.Unlock()
		return
	}
	n.emitInterrupt(p.conv, interruptEvent{Type: eventInterrupt, Class: rule.Class, Action: "accept", Auto: true, CardID: p.card.ID})
}
