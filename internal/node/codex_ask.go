package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/Miks221/tether-public/internal/codex"
	"github.com/Miks221/tether-public/internal/protocol"
)

// errCodexAskGone means the approval was settled without an answer from the
// phone: the turn ended, it was interrupted, or the desktop answered it.
var errCodexAskGone = errors.New("codex: approval settled elsewhere")

// codexAskCard is the approval card the phone already draws for Kiro.
type codexAskCard struct {
	ToolCallID string          `json:"tool_call_id"`
	Kind       string          `json:"kind"`
	Tool       string          `json:"tool,omitempty"`
	Title      string          `json:"title"`
	Detail     string          `json:"detail,omitempty"`
	Shortened  bool            `json:"shortened,omitempty"`
	Oversize   bool            `json:"oversize,omitempty"`
	Options    []codexAskOpt   `json:"options"`
	Questions  []codexQuestion `json:"questions,omitempty"`
}

// codexAskOpt is one button. allow_once is the primary; a kind that starts
// with reject stays enabled when the detail was cut.
type codexAskOpt struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Kind string `json:"kind"`
}

var (
	codexOptOnce = codexAskOpt{ID: "accept", Name: "仅这一次", Kind: "allow_once"}
	codexOptStay = codexAskOpt{ID: "acceptForSession", Name: "本对话都允许", Kind: "allow_session"}
	codexOptNo   = codexAskOpt{ID: "decline", Name: "拒绝", Kind: "reject_once"}
)

// codexPending is one approval the first turn is waiting on.
type codexPending struct {
	conv   string
	method string
	params json.RawMessage
	card   codexAskCard

	mu     sync.Mutex
	done   bool
	choice string
	result any
	ready  chan struct{}
	ctx    context.Context
}

func newCodexPending(conv, method string, params json.RawMessage, card codexAskCard) *codexPending {
	return &codexPending{conv: conv, method: method, params: append(json.RawMessage(nil), params...), card: card, ready: make(chan struct{})}
}

func (p *codexPending) settled() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.done
}

// settle records one outcome. The first call wins.
func (p *codexPending) settle(choice string) bool {
	return p.settleWith(choice, nil)
}

func (p *codexPending) settleWith(choice string, result any) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.done || (choice != "" && p.ctx != nil && p.ctx.Err() != nil) {
		return false
	}
	p.done = true
	p.choice = choice
	p.result = result
	close(p.ready)
	return true
}

func (p *codexPending) allows(id string) bool {
	for _, o := range p.card.Options {
		if o.ID == id {
			return true
		}
	}
	return false
}

// allowsShort is the server check for a card whose detail was cut or not
// shown. Only a refusal is accepted. The button's kind starts with reject;
// an id that starts with reject counts too.
func (p *codexPending) allowsShort(id string) bool {
	if !p.card.Shortened && !p.card.Oversize {
		return true
	}
	for _, o := range p.card.Options {
		if o.ID != id {
			continue
		}
		return strings.HasPrefix(o.Kind, "reject") || strings.HasPrefix(o.ID, "reject")
	}
	return false
}

// codexDecide is TurnOptions.Decide for a first turn: the approval goes to
// the phone and the call blocks until the phone answers, the desktop
// settles it, or the turn ends. While it waits, the conversation does not
// hold one of the three first-turn slots.
func (n *Node) codexDecide(ctx context.Context, threadID, method string, params json.RawMessage) (any, error) {
	var card codexAskCard
	if method == codex.RequestUserInput {
		var ok bool
		card, ok = codexQuestionCard(threadID, params)
		if !ok {
			// Never expose secret, malformed or incomplete forms to
			// devices, push, logs, or a conversation's origin.
			return map[string]any{"answers": map[string]any{}}, nil
		}
	} else {
		card = codexAskFrom(method, params)
	}
	p := newCodexPending(threadID, method, params, card)
	p.ctx = ctx
	n.codex.hold(threadID)
	defer n.codex.release(threadID)
	if !n.codex.addAsk(p) {
		p.settle("")
		return nil, errCodexAskGone
	}
	n.EmitData(protocol.EventConversation, threadID, map[string]any{"type": "codex", "ask": p.card})
	n.askRoute(hostCodex, threadID, p.card.ToolCallID, "")
	n.noteHost(hostCodex, threadID)
	select {
	case <-ctx.Done():
		p.settle("")
	case <-p.ready:
	}
	<-p.ready
	n.finishAsk(p)
	if p.choice == "" {
		return nil, errCodexAskGone
	}
	if method == codex.RequestUserInput {
		return p.result, nil
	}
	return codexApprovalResult(method, p.choice, params)
}

// codexRespond answers one open Codex approval from the phone.
func (n *Node) codexRespond(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		ID         string            `json:"id"`
		ToolCallID string            `json:"tool_call_id"`
		OptionID   string            `json:"option_id"`
		Answers    []codexFormAnswer `json:"answers"`
		Dismiss    bool              `json:"dismiss"`
		Agent      string            `json:"agent,omitempty"` // host:id of the agent conversation answering
		Token      string            `json:"token,omitempty"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if !codex.ValidID(a.ID) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "invalid Codex conversation id")
	}
	p := n.codex.lookupAsk(a.ID, a.ToolCallID)
	if p == nil || p.settled() {
		return map[string]any{"answered": false, "resolved": true}, nil
	}
	info := codexAskInfo(p.method, p.params, p.card)
	once := info.question || a.OptionID == codexOptOnce.ID || a.OptionID == codexOptNo.ID
	if err := n.checkAgentAnswer(ctx, hostCodex, a.ID, p.card.ToolCallID, info, cardDigest(p.card), a.Agent, a.Token, once); err != nil {
		return nil, err
	}
	trace := n.agentTrace(hostCodex, a.ID, p.card.ToolCallID, info, a.Agent, a.Token)
	if info.question {
		result, ok := p.questionResult(a.Answers)
		if !ok || a.OptionID != "" || a.Dismiss {
			return nil, protocol.NewError(protocol.CodeBadRequest, "answer every Codex question with one offered option or allowed text")
		}
		if !p.settleWith("answer", result) {
			return map[string]any{"answered": false, "resolved": true}, nil
		}
		trace("answer")
		return map[string]any{"answered": true}, nil
	}
	if a.Answers != nil || a.Dismiss || !p.allows(a.OptionID) || !p.allowsShort(a.OptionID) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "an approval request takes one of its option ids")
	}
	if !p.settle(a.OptionID) {
		return map[string]any{"answered": false, "resolved": true}, nil
	}
	if a.OptionID == codexOptNo.ID {
		trace("reject")
	} else {
		trace("allow")
	}
	n.log.Info("codex approval answered", "conversation", a.ID, "decision", a.OptionID)
	return map[string]any{"answered": true}, nil
}

// codexSettledElsewhere drops a card because the turn moved on without the
// phone: the desktop answered, or the request is no longer open.
func (n *Node) codexSettledElsewhere(conv, tool string) {
	p := n.codex.lookupAsk(conv, tool)
	if p == nil {
		return
	}
	p.settle("")
}

func (n *Node) finishAsk(p *codexPending) {
	if !n.codex.dropAsk(p) {
		return
	}
	n.askGone(hostCodex, p.conv, p.card.ToolCallID)
	n.EmitData(protocol.EventConversation, p.conv, map[string]any{"type": "codex", "ask_cleared": p.card.ToolCallID})
	n.noteHost(hostCodex, p.conv)
}

func (h *codexHost) addAsk(p *codexPending) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.asks == nil {
		h.asks = map[string]*codexPending{}
	}
	if h.askN == nil {
		h.askN = map[string]int{}
	}
	id := p.card.ToolCallID
	if h.asks[id] != nil {
		id = ""
		for i := 2; i < 100; i++ {
			next := p.card.ToolCallID + "-" + strconv.Itoa(i)
			if h.asks[next] == nil {
				id = next
				break
			}
		}
		if id == "" {
			return false
		}
	}
	p.card.ToolCallID = id
	h.asks[id] = p
	h.askN[p.conv]++
	return true
}

func (h *codexHost) lookupAsk(conv, tool string) *codexPending {
	h.mu.Lock()
	defer h.mu.Unlock()
	p := h.asks[tool]
	if p == nil || p.conv != conv {
		return nil
	}
	return p
}

func (h *codexHost) dropAsk(p *codexPending) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.asks[p.card.ToolCallID] != p {
		return false
	}
	delete(h.asks, p.card.ToolCallID)
	h.askN[p.conv]--
	if h.askN[p.conv] <= 0 {
		delete(h.askN, p.conv)
	}
	return true
}

func (h *codexHost) asksFor(conv string) []codexAskCard {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := []codexAskCard{}
	for _, p := range h.asks {
		if p.conv == conv {
			out = append(out, p.card)
		}
	}
	return out
}

func (h *codexHost) asking(conv string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.askN[conv] > 0
}

// hold releases this conversation's first-turn slot while an approval
// waits, so the three-slot cap still starts unrelated conversations.
// release takes the slot back when the turn continues. A turn that ends
// while it is held does not give the slot back.
func (h *codexHost) hold(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.parked == nil {
		h.parked = map[string]int{}
	}
	if h.parked[id] == 0 && h.tracked(id) && h.slots > 0 {
		h.slots--
		if h.freed == nil {
			h.freed = map[string]bool{}
		}
		h.freed[id] = true
	}
	h.parked[id]++
}

func (h *codexHost) release(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.parked[id] == 0 {
		return
	}
	h.parked[id]--
	if h.parked[id] > 0 {
		return
	}
	delete(h.parked, id)
	if h.freed[id] && h.tracked(id) {
		h.slots++
	}
	delete(h.freed, id)
}

// endFirst removes a first turn. A slot that hold already released stays
// released; otherwise this is the one decrement.
func (h *codexHost) endFirst(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.firsts, id)
	delete(h.created, id)
	if h.freed[id] {
		delete(h.freed, id)
		delete(h.parked, id)
		return
	}
	if h.slots > 0 {
		h.slots--
	}
}

func (h *codexHost) tracked(id string) bool {
	return h.firsts[id] != nil || h.created[id]
}

// codexAskFrom builds the card for one app-server approval request.
func codexAskFrom(method string, params json.RawMessage) codexAskCard {
	var p struct {
		Command            string          `json:"command"`
		Reason             string          `json:"reason"`
		Cwd                string          `json:"cwd"`
		ItemID             string          `json:"itemId"`
		ApprovalID         string          `json:"approvalId"`
		GrantRoot          string          `json:"grantRoot"`
		ServerName         string          `json:"serverName"`
		Message            string          `json:"message"`
		Permissions        json.RawMessage `json:"permissions"`
		AvailableDecisions []string        `json:"availableDecisions"`
	}
	_ = json.Unmarshal(params, &p)
	id := p.ApprovalID
	if id == "" {
		id = p.ItemID
	}
	// the reply goes back on the request's own JSON-RPC id, so a stand-in needs no way back
	card := codexAskCard{ToolCallID: safeAskID(hostCodex, "", id), Kind: "permission", Options: []codexAskOpt{codexOptOnce, codexOptStay, codexOptNo}}
	switch method {
	case "item/commandExecution/requestApproval", "execCommandApproval":
		card.Tool, card.Title = "命令", "运行命令"
		card.Detail = p.Command
		if p.Cwd != "" && card.Detail != "" {
			card.Detail = p.Cwd + " — " + card.Detail
		}
	case "item/fileChange/requestApproval", "applyPatchApproval":
		card.Tool, card.Title = "文件", "修改文件"
		card.Detail = p.Reason
		if card.Detail == "" {
			card.Detail = p.GrantRoot
		}
	case "item/permissions/requestApproval":
		card.Tool, card.Title = "权限", "额外权限"
		card.Detail = p.Reason
		if card.Detail == "" && len(p.Permissions) > 0 {
			card.Detail = string(p.Permissions)
		}
	case "mcpServer/elicitation/request":
		card.Tool, card.Title = "MCP", "MCP 确认"
		card.Detail = p.Message
		if card.Detail == "" {
			card.Detail = nestedMessage(params)
		}
		if card.Detail == "" {
			card.Detail = p.ServerName
		}
		card.Options = []codexAskOpt{{ID: "accept", Name: "允许", Kind: "allow_once"}, codexOptNo}
	default:
		card.Tool, card.Title = "审批", "需要确认"
	}
	if p.Reason != "" && (method == "item/commandExecution/requestApproval" || method == "execCommandApproval" || method == "item/fileChange/requestApproval") {
		card.Title = oneCodexLine(p.Reason)
	}
	if len(p.AvailableDecisions) > 0 && method != "mcpServer/elicitation/request" && method != "item/permissions/requestApproval" {
		card.Options = filterDecisions(p.AvailableDecisions)
	}
	card.Detail = escapeAskControls(card.Detail)
	card.Title = escapeAskControls(card.Title)
	n := len(card.Title) + len(card.Detail)
	for _, o := range card.Options {
		n += len(o.Name)
	}
	if n > maxAskForm {
		return codexAskCard{ToolCallID: card.ToolCallID, Kind: card.Kind, Tool: card.Tool, Oversize: true, Options: []codexAskOpt{codexOptNo}}
	}
	return card
}

func filterDecisions(have []string) []codexAskOpt {
	ok := map[string]bool{}
	for _, d := range have {
		ok[d] = true
	}
	var out []codexAskOpt
	if ok["accept"] {
		out = append(out, codexOptOnce)
	}
	if ok["acceptForSession"] {
		out = append(out, codexOptStay)
	}
	out = append(out, codexOptNo)
	return out
}

func nestedMessage(params json.RawMessage) string {
	var m map[string]json.RawMessage
	if json.Unmarshal(params, &m) != nil {
		return ""
	}
	for _, raw := range m {
		var inner struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(raw, &inner) == nil && inner.Message != "" {
			return inner.Message
		}
	}
	return ""
}

func oneCodexLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// escapeAskControls makes C0, C1, bidi overrides and zero-width characters
// visible. A form that does not fit after that is oversize, not cut.
func escapeAskControls(s string) string {
	var b strings.Builder
	for _, r := range s {
		if askHidden(r) {
			fmt.Fprintf(&b, `\u{%04X}`, r)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func askHidden(r rune) bool {
	switch {
	case r < 0x20 || r == 0x7f:
		return true
	case r >= 0x80 && r <= 0x9f:
		return true
	case r >= 0x202a && r <= 0x202e:
		return true
	case r >= 0x2066 && r <= 0x2069:
		return true
	case r >= 0x200b && r <= 0x200d || r == 0x2060 || r == 0xfeff || r == 0x180e:
		return true
	default:
		return false
	}
}

// codexApprovalResult is the app-server's result for a phone decision.
func codexApprovalResult(method, decision string, params json.RawMessage) (any, error) {
	switch method {
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval":
		switch decision {
		case "accept", "acceptForSession", "decline":
			return map[string]any{"decision": decision}, nil
		}
	case "execCommandApproval", "applyPatchApproval":
		switch decision {
		case "accept":
			return map[string]any{"decision": "approved"}, nil
		case "acceptForSession":
			return map[string]any{"decision": "approved_for_session"}, nil
		case "decline":
			return map[string]any{"decision": "abort"}, nil
		}
	case "item/permissions/requestApproval":
		var asked struct {
			Permissions json.RawMessage `json:"permissions"`
		}
		_ = json.Unmarshal(params, &asked)
		if len(asked.Permissions) == 0 {
			asked.Permissions = json.RawMessage(`{}`)
		}
		switch decision {
		case "accept":
			return map[string]any{"permissions": asked.Permissions, "scope": "turn"}, nil
		case "acceptForSession":
			return map[string]any{"permissions": asked.Permissions, "scope": "session"}, nil
		case "decline":
			return map[string]any{"permissions": map[string]any{}, "scope": "turn"}, nil
		}
	case "mcpServer/elicitation/request":
		switch decision {
		case "accept", "decline":
			return map[string]any{"action": decision, "content": nil, "_meta": nil}, nil
		}
	}
	return nil, errCodexAskGone
}
