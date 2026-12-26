package node

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/protocol"
)

// Questions a Cursor agent waits on (its ask_question tool, the form Plan
// mode shows). Cursor does not count the agent as generating meanwhile, so
// without them a conversation would look idle and stuck. An agent window
// reports them; the node tells the clients, holds the conversation's queue
// until the question is answered or skipped (here or in Cursor) and passes
// a client's answer on.

// CursorAsk is one question tool call waiting in a conversation.
type CursorAsk struct {
	Conversation string        `json:"conversation"`
	ToolCallID   string        `json:"tool_call_id"`
	Title        string        `json:"title,omitempty"`
	Questions    []AskQuestion `json:"questions"`
	// Truncated is what an older script set when it cut a form. Nothing here sets it and the page ignores it,
	// but it is kept: an agent may not answer a form that is not what was asked.
	Truncated bool `json:"truncated,omitempty"`
	// Oversize: this form does not fit the bridge frame. Title and questions are empty; the page says so.
	Oversize bool   `json:"oversize,omitempty"`
	Subagent bool   `json:"subagent,omitempty"` // asked by a subagent of another conversation
	orig     string // the window's id when ToolCallID is a stand-in (safeAskID)
}

// hostID is the id the window knows this question by.
func (a CursorAsk) hostID() string {
	if a.orig != "" {
		return a.orig
	}
	return a.ToolCallID
}

type AskQuestion struct {
	ID            string      `json:"id"`
	Prompt        string      `json:"prompt"`
	AllowMultiple bool        `json:"allow_multiple,omitempty"`
	Options       []AskOption `json:"options"`
}

type AskOption struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

const (
	maxCursorAsks   = 8
	maxAskQuestions = 128
	maxAskOptions   = 256
	// maxAskForm is UTF-8 bytes of one form's title, prompts and labels.
	// Eight of these, on their own message, stay under the 1 MiB bridge frame.
	maxAskForm   = 96 << 10
	maxAskAnswer = 64 << 10 // bytes of text typed for 其他
	askFrame     = 900 << 10
	// askOversize is the only sentence a form past maxAskForm is allowed to carry.
	askOversize   = "这个提问太大，手机上放不下，请在电脑上回答"
	askClass      = "question"
	askCardPrefix = "ask:"
)

func askID(s string) bool {
	return s != "" && len(s) <= 128 && utf8.ValidString(s) && !strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f })
}

func oversizeAsk(a CursorAsk) CursorAsk {
	return CursorAsk{Conversation: a.Conversation, ToolCallID: a.ToolCallID, Questions: []AskQuestion{}, Oversize: true, Subagent: a.Subagent}
}

// boundAsk keeps every valid question whole. A form past the count or the
// byte budget is replaced by an oversize shell: no title and no questions.
func boundAsk(a CursorAsk) (CursorAsk, bool) {
	if a.Oversize || !utf8.ValidString(a.Title) {
		return oversizeAsk(a), true
	}
	if len(a.Questions) > maxAskQuestions {
		return oversizeAsk(a), true
	}
	b := CursorAsk{Conversation: a.Conversation, ToolCallID: a.ToolCallID, Title: a.Title, Truncated: a.Truncated, Subagent: a.Subagent, Questions: []AskQuestion{}}
	n := len(a.Title)
	for _, q := range a.Questions {
		if !askID(q.ID) {
			continue
		}
		if !utf8.ValidString(q.Prompt) || len(q.Options) > maxAskOptions {
			return oversizeAsk(a), true
		}
		c := AskQuestion{ID: q.ID, Prompt: q.Prompt, AllowMultiple: q.AllowMultiple, Options: []AskOption{}}
		n += len(q.Prompt)
		for _, o := range q.Options {
			if !askID(o.ID) {
				continue
			}
			if !utf8.ValidString(o.Label) {
				return oversizeAsk(a), true
			}
			n += len(o.Label)
			if n > maxAskForm {
				return oversizeAsk(a), true
			}
			c.Options = append(c.Options, AskOption{ID: o.ID, Label: o.Label})
		}
		if n > maxAskForm {
			return oversizeAsk(a), true
		}
		b.Questions = append(b.Questions, c)
	}
	if len(b.Questions) == 0 {
		return CursorAsk{}, false
	}
	return b, true
}

// fitAsks keeps a batch of forms inside one bridge frame. A form that would
// push the batch over is replaced whole; its text is not shortened.
func fitAsks(in []CursorAsk) []CursorAsk {
	out := append([]CursorAsk(nil), in...)
	for {
		raw, err := json.Marshal(out)
		if err != nil || len(raw) <= askFrame {
			return out
		}
		biggest, bi := -1, -1
		for i, a := range out {
			if a.Oversize {
				continue
			}
			one, _ := json.Marshal(a)
			if len(one) > biggest {
				biggest, bi = len(one), i
			}
		}
		if bi < 0 {
			return out
		}
		out[bi] = oversizeAsk(out[bi])
	}
}

// cursorAsksOf is the part of a window's report the node takes: valid ids,
// and a form that fits the frame. Text is never shortened.
func cursorAsksOf(in []CursorAsk) []CursorAsk {
	var out []CursorAsk
	for _, a := range in {
		if len(out) >= maxCursorAsks {
			break
		}
		if !validConv(a.Conversation) || !askID(a.ToolCallID) {
			continue
		}
		if a.Oversize {
			out = append(out, oversizeAsk(a))
			continue
		}
		b, ok := boundAsk(a)
		if !ok {
			continue
		}
		out = append(out, b)
	}
	out = fitAsks(out)
	for i := range out {
		if id := out[i].ToolCallID; !askIDPattern.MatchString(id) {
			out[i].orig, out[i].ToolCallID = id, safeAskID(hostCursor, out[i].Conversation, id)
		}
	}
	return out
}

func askKey(a CursorAsk) string { return a.Conversation + "\x00" + a.ToolCallID }

// askHeadline is what an attention entry shows of a question.
func askHeadline(a CursorAsk) string {
	if a.Oversize {
		return askOversize
	}
	if a.Title != "" {
		return a.Title
	}
	if len(a.Questions) == 0 {
		return ""
	}
	return a.Questions[0].Prompt
}

// asksElsewhere are the questions every window but c reports.
func (b *bridges) asksElsewhere(c *bridgeConn) map[string]bool {
	out := map[string]bool{}
	for _, w := range b.list() {
		if w == c {
			continue
		}
		for _, a := range w.snapshot().Asks {
			out[askKey(a)] = true
		}
	}
	return out
}

// onAsks tells the clients of the questions window c's report added (no
// other window reported them) or dropped (no other window reports them
// still); a dropped one lets the conversation's queue go on.
func (n *Node) onAsks(c *bridgeConn, prev, st BridgeState) {
	if len(prev.Asks) == 0 && len(st.Asks) == 0 {
		return
	}
	other := n.br.asksElsewhere(c)
	var changed []string
	defer func() {
		if len(changed) > 0 {
			n.EmitData(protocol.EventConversationsChanged, "", map[string]any{"ids": changed})
			n.noteHost(hostCursor, changed...)
		}
	}()
	had := map[string]bool{}
	for _, a := range prev.Asks {
		had[askKey(a)] = true
	}
	has := map[string]bool{}
	for _, a := range st.Asks {
		k := askKey(a)
		has[k] = true
		if had[k] || other[k] {
			continue
		}
		changed = append(changed, a.Conversation)
		n.EmitData(protocol.EventConversation, a.Conversation, map[string]any{"type": "cursor_ask", "ask": a})
		n.emitInterrupt(a.Conversation, interruptEvent{Type: eventInterrupt, Class: askClass, Action: "notify", CardID: askCardPrefix + a.ToolCallID, Text: askHeadline(a)})
		n.arAskShown(a)
	}
	for _, a := range prev.Asks {
		k := askKey(a)
		if has[k] || other[k] {
			continue
		}
		changed = append(changed, a.Conversation)
		n.askGone(hostCursor, a.Conversation, a.ToolCallID)
		n.arAskGone(a)
		n.EmitData(protocol.EventConversation, a.Conversation, map[string]any{"type": "cursor_ask", "ask_cleared": a.ToolCallID})
		n.emitInterrupt(a.Conversation, interruptEvent{Type: eventInterrupt, Class: askClass, Action: "answered", CardID: askCardPrefix + a.ToolCallID})
		if n.Queue.Len(a.Conversation) > 0 {
			go func(conv string) {
				// the agent resumes from the answer before a report says it runs
				select {
				case <-n.ctx.Done():
					return
				case <-time.After(n.dispatchSettle):
				}
				n.tryDispatch(conv, "idle")
			}(a.Conversation)
		}
	}
}

// cursorAsking: an agent of conv waits on a question.
func (n *Node) cursorAsking(conv string) bool {
	return len(n.cursorAsks(conv)) > 0
}

// cursorAsks are the questions conv waits on, as the windows report them.
func (n *Node) cursorAsks(conv string) []CursorAsk {
	var out []CursorAsk
	seen := map[string]bool{}
	for _, w := range n.br.list() {
		for _, a := range w.snapshot().Asks {
			if a.Conversation == conv && !seen[a.ToolCallID] {
				seen[a.ToolCallID] = true
				out = append(out, a)
			}
		}
	}
	return out
}

func (n *Node) registerCursorAsks() {
	n.Handle(string(capability.CursorAskRespond), n.cursorAskRespond)
}

// cursorAskRespond answers the question tool call a conversation waits on,
// or skips it: answers maps every question id to the option ids picked,
// other to the text typed for Other. The window checks the answer fits the
// questions before it acts.
func (n *Node) cursorAskRespond(ctx context.Context, c Caller, args json.RawMessage) (any, error) {
	var a struct {
		ID         string              `json:"id"`
		ToolCallID string              `json:"tool_call_id"`
		Answers    map[string][]string `json:"answers"`
		Other      map[string]string   `json:"other"`
		Skip       bool                `json:"skip"`
		Agent      string              `json:"agent,omitempty"`
		Token      string              `json:"token,omitempty"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if !validConv(a.ID) || !askID(a.ToolCallID) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "id and tool_call_id required")
	}
	if a.Skip && (len(a.Answers) > 0 || len(a.Other) > 0) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "skip takes no answers")
	}
	if !a.Skip && len(a.Answers) == 0 && len(a.Other) == 0 {
		return nil, protocol.NewError(protocol.CodeBadRequest, "answers required (or skip)")
	}
	if len(a.Answers) > maxAskQuestions || len(a.Other) > maxAskQuestions {
		return nil, protocol.NewError(protocol.CodeBadRequest, "too many answers")
	}
	for q, ids := range a.Answers {
		if !askID(q) || len(ids) > maxAskOptions {
			return nil, protocol.NewError(protocol.CodeBadRequest, "invalid answer")
		}
		for _, id := range ids {
			if !askID(id) {
				return nil, protocol.NewError(protocol.CodeBadRequest, "invalid option id")
			}
		}
	}
	for q, text := range a.Other {
		if !askID(q) || len(text) > maxAskAnswer || !utf8.ValidString(text) || strings.ContainsRune(text, 0) {
			return nil, protocol.NewError(protocol.CodeBadRequest, "invalid text for Other (at most %d bytes)", maxAskAnswer)
		}
	}
	if handled, res, err := n.moltenAskAnswer(ctx, c, a.ID, a.ToolCallID, a.Answers, a.Other, a.Skip, a.Agent, a.Token); handled {
		return res, err
	}
	var w *bridgeConn
	var asked CursorAsk
	for _, x := range n.br.list() {
		for _, k := range x.snapshot().Asks {
			if k.Conversation == a.ID && k.ToolCallID == a.ToolCallID {
				w, asked = x, k
			}
		}
	}
	if w == nil {
		return resolvedReply(), nil
	}
	hostID := asked.hostID()
	info := cursorAskInfo(asked)
	if err := n.checkAgentAnswer(ctx, hostCursor, a.ID, a.ToolCallID, info, cardDigest(asked), a.Agent, a.Token, true); err != nil {
		return nil, err
	}
	trace := n.agentTrace(hostCursor, a.ID, a.ToolCallID, info, a.Agent, a.Token)
	key := a.ID + "\x00" + a.ToolCallID
	n.mu.Lock()
	if n.answering[key] {
		n.mu.Unlock()
		return nil, protocol.NewError(protocol.CodeUnavailable, "that question is being answered from another device already")
	}
	if n.answering == nil {
		n.answering = map[string]bool{}
	}
	n.answering[key] = true
	n.mu.Unlock()
	defer func() {
		n.mu.Lock()
		delete(n.answering, key)
		n.mu.Unlock()
	}()
	op := map[string]any{"conversation": a.ID, "tool_call_id": hostID}
	if a.Skip {
		op["skip"] = true
	}
	if len(a.Answers) > 0 {
		op["answers"] = a.Answers
	}
	if len(a.Other) > 0 {
		op["other"] = a.Other
	}
	if _, err := n.br.call(ctx, w, "answer_question", op, bridgeCallTimeout); err != nil {
		var eb *errBridge
		if errors.As(err, &eb) && (eb.reason == "gone" || eb.reason == "not-found") {
			return resolvedReply(), nil
		}
		return nil, askError(err)
	}
	if a.Skip {
		trace("skip")
	} else {
		trace("answer")
	}
	n.log.Info("cursor question answered", "conversation", a.ID, "device", c.Device, "skipped", a.Skip)
	if a.Skip {
		return map[string]bool{"skipped": true}, nil
	}
	return map[string]bool{"answered": true}, nil
}

func askError(err error) error {
	var eb *errBridge
	if !errors.As(err, &eb) {
		return bridgeError("answer", err)
	}
	switch eb.reason {
	case "unsupported":
		return protocol.NewError(protocol.CodeUnsupported, "answer: the Cursor bridge is older than this node; patch Cursor again and reload it")
	}
	if r, ok := strings.CutPrefix(eb.reason, "refused: "); ok {
		return protocol.NewError(protocol.CodeBadRequest, "answer does not fit the questions: %s", r)
	}
	return bridgeError("answer", err)
}
