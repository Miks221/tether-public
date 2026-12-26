package node

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/protocol"
)

func (n *Node) registerInterrupts() {
	n.Handle(string(capability.InterruptHandle), n.interruptHandle)
	n.Handle(string(capability.ApprovalAnswer), n.approvalAnswer)
	n.Handle(string(capability.CursorDismiss), n.cursorDismiss)
}

// cardActions: which button of which class an interrupt.handle action
// presses. continue sends 继续 instead and works for every class.
var cardActions = map[string]struct {
	classes map[string]bool
	accept  bool // true: the rule's accept label, false: its reject label
}{
	"resume":  {classes: map[string]bool{adapters.ClassNetwork: true, adapters.ClassStopped: true}, accept: true},
	"accept":  {classes: map[string]bool{adapters.ClassModelTerms: true}, accept: true},
	"dismiss": {classes: map[string]bool{adapters.ClassModelTerms: true, adapters.ClassApproval: true}},
}

// interruptHandle is a client's answer to an interrupt: resume a network
// error or a stopped turn, accept or dismiss a model agreement, or send 继续.
func (n *Node) interruptHandle(ctx context.Context, c Caller, args json.RawMessage) (any, error) {
	var a struct {
		ID     string `json:"id"`
		Class  string `json:"class"`
		Action string `json:"action"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if a.ID != "" && !validConv(a.ID) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "invalid conversation id")
	}
	if !adapters.KnownClass(a.Class) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "class must be network, stopped, quota, billing, model-terms, approval or unknown")
	}
	if a.Action == "continue" {
		res, err := n.sendContinue(ctx, c, a.ID)
		if err != nil {
			return nil, err
		}
		conv := a.ID
		if conv == "" {
			conv, _ = n.activeConversation(ctx)
		}
		n.emitInterrupt(conv, interruptEvent{Type: eventInterrupt, Class: a.Class, Action: "continue"})
		res["done"] = true
		return res, nil
	}
	return n.pressCard(ctx, a.ID, a.Class, a.Action)
}

// cursorDismiss closes the front window's card of a kind (an interrupt
// class) with its dismiss / reject button.
func (n *Node) cursorDismiss(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		Kind string `json:"kind"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if !adapters.KnownClass(a.Kind) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "kind must be an interrupt class")
	}
	return n.pressCard(ctx, "", a.Kind, "dismiss")
}

// pressCard presses the button an action means on the shown card of class.
func (n *Node) pressCard(ctx context.Context, conv, class, action string) (any, error) {
	spec, ok := cardActions[action]
	if !ok {
		return nil, protocol.NewError(protocol.CodeBadRequest, "action must be resume, continue, accept or dismiss")
	}
	if !spec.classes[class] {
		return nil, protocol.NewError(protocol.CodeBadRequest, "%s does not apply to %s cards", action, class)
	}
	c, k, rule, found := n.cardOfClass(conv, class)
	if !found {
		if !n.br.Connected() {
			return nil, bridgeError(action, errNoBridge)
		}
		return nil, protocol.NewError(protocol.CodeBadRequest, "no %s card is shown", class)
	}
	if n.moltenRefuses(cardConversation(k, c.snapshot().Active)) {
		return nil, bridgeError(action, errMoltenExit)
	}
	label := rule.RejectLabel(k.Buttons)
	if spec.accept {
		label = rule.AcceptLabel(k.Buttons)
	}
	if label == "" {
		return nil, protocol.NewError(protocol.CodeUnavailable, "the %s card shows no button for %s", class, action)
	}
	if err := n.clickCard(ctx, c, k.ID, label); err != nil {
		if errors.Is(err, errCardHandled) {
			return nil, protocol.NewError(protocol.CodeBadRequest, "the model-terms card has already been handled")
		}
		n.log.Warn("card action failed", "class", class, "action", action, "card", k.ID, "err", err.Error())
		return nil, bridgeError(action, err)
	}
	n.emitInterrupt(cardConversation(k, c.snapshot().Active), interruptEvent{Type: eventInterrupt, Class: class, Action: action, CardID: k.ID})
	return map[string]bool{"done": true}, nil
}

// approvalAnswer presses allow or deny on an approval card the clients were
// shown.
func (n *Node) approvalAnswer(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		ID     string `json:"id"`
		CardID string `json:"card_id"`
		Allow  *bool  `json:"allow"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if !validCardID(a.CardID) || a.Allow == nil {
		return nil, protocol.NewError(protocol.CodeBadRequest, "card_id and allow required")
	}
	c, k, owner, ok := n.cardOnScreen(a.CardID)
	if !ok {
		if !n.br.Connected() {
			return nil, bridgeError("approval", errNoBridge)
		}
		return nil, protocol.NewError(protocol.CodeBadRequest, "the card is no longer shown")
	}
	if a.ID != "" && a.ID != owner {
		return nil, protocol.NewError(protocol.CodeBadRequest, "the card belongs to another conversation")
	}
	if n.moltenRefuses(owner) {
		return nil, bridgeError("approval", errMoltenExit)
	}
	rule := c.table.rule(k)
	if rule.Class != adapters.ClassApproval {
		return nil, protocol.NewError(protocol.CodeBadRequest, "the card is not an approval request")
	}
	label, action := rule.RejectLabel(k.Buttons), "deny"
	if *a.Allow {
		label, action = rule.AcceptLabel(k.Buttons), "allow"
	}
	if label == "" {
		return nil, protocol.NewError(protocol.CodeUnavailable, "the card shows no %s button", action)
	}
	if err := n.clickCard(ctx, c, k.ID, label); err != nil {
		n.log.Warn("approval answer failed", "conversation", owner, "card", k.ID, "err", err.Error())
		return nil, bridgeError("approval", err)
	}
	n.emitInterrupt(owner, interruptEvent{Type: eventInterrupt, Class: adapters.ClassApproval, Action: action, CardID: k.ID})
	return map[string]bool{"done": true}, nil
}

func validCardID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, r := range id {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') {
			return false
		}
	}
	return true
}
