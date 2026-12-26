package node

import (
	"context"
	"encoding/json"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/protocol"
)

func (n *Node) registerControl() {
	n.Handle(string(capability.ConversationOpen), n.conversationOpen)
	n.Handle(string(capability.AgentContinue), n.agentContinue)
}

// conversationOpen brings a conversation to the front of a Cursor window.
func (n *Node) conversationOpen(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		ID string `json:"id"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if !validConv(a.ID) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "invalid conversation id")
	}
	c := n.br.pick(a.ID)
	if c == nil {
		return nil, bridgeError("open", errNoBridge)
	}
	if err := n.br.focus(ctx, c, a.ID); err != nil {
		n.log.Warn("open conversation failed", "conversation", a.ID, "err", err.Error())
		return nil, bridgeError("open", err)
	}
	return map[string]bool{"done": true}, nil
}

// agentContinue resumes an interrupted turn: Resume on a network error card
// when there is one, otherwise a "继续" message (queued while generating).
// The client asked for it, so a held queue goes on: once Resume has been
// pressed (the recovery mark keeps the head from racing it), or with the
// 继续 message like any client send.
func (n *Node) agentContinue(ctx context.Context, c Caller, args json.RawMessage) (any, error) {
	var a struct {
		WithCursor bool   `json:"with_cursor"`
		ID         string `json:"id"`
		Model      string `json:"model"`
		Effort     string `json:"effort"`
		Fast       *bool  `json:"fast,omitempty"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if a.ID != "" && !validConv(a.ID) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "invalid conversation id")
	}
	if err := n.checkSendModel(c, a.Model, a.Effort, a.Fast); err != nil {
		return nil, err
	}
	conv := a.ID
	var front *bridgeConn
	if conv == "" {
		var err error
		conv, front, err = n.frontConversation(ctx)
		if err != nil {
			return nil, err
		}
	}
	if err := n.moltenContinueRefused(conv); err != nil {
		return nil, err
	}
	if done, err := n.resumeCard(ctx, conv, front); err != nil {
		return nil, err
	} else if done {
		n.release(conv)
		return map[string]any{"action": "resume"}, nil
	}
	out, err := n.sendContinueTo(ctx, c, conv, front, a.Model, a.Effort, a.Fast, a.WithCursor)
	if err != nil {
		return nil, err
	}
	out["action"] = "continue"
	return out, nil
}

// moltenContinueRefused: 继续 never goes into a Molten conversation, not even
// the Glass way a user's own send may take.
func (n *Node) moltenContinueRefused(conv string) error {
	if conv != "" && n.owned(conv) {
		return protocol.NewError(protocol.CodeUnsupported, "continue: that conversation belongs to Molten; nothing was sent")
	}
	return nil
}

// sendContinue sends 继续 into conv (the conversation in front when empty);
// while it is generating the message is queued like any other.
func (n *Node) sendContinue(ctx context.Context, c Caller, conv string) (map[string]any, error) {
	return n.sendContinueTo(ctx, c, conv, nil, "", "", nil, false)
}

func (n *Node) sendContinueTo(ctx context.Context, c Caller, conv string, front *bridgeConn, model, effort string, fast *bool, withCursor bool) (map[string]any, error) {
	if conv == "" {
		var err error
		if conv, front, err = n.frontConversation(ctx); err != nil {
			return nil, err
		}
	}
	if err := n.moltenContinueRefused(conv); err != nil {
		return nil, err
	}
	payload := map[string]any{"id": conv, "text": continueText, "model": model, "effort": effort, "with_cursor": withCursor}
	if fast != nil {
		payload["fast"] = *fast
	}
	sendArgs, _ := json.Marshal(payload)
	res, err := n.conversationSendTo(ctx, c, sendArgs, front)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	switch m := res.(type) {
	case map[string]any:
		for k, v := range m {
			out[k] = v
		}
	case map[string]bool:
		for k, v := range m {
			out[k] = v
		}
	}
	return out, nil
}
