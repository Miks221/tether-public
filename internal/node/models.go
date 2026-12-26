package node

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/protocol"
)

// modelIDPattern: Cursor's model names ("gpt-5", "claude-4.5-opus-high",
// "default" for Auto). effortPattern: a reasoning effort such as "high" or
// "xhigh". Cursor's own ids vary by model, so the node only bounds the shape.
var (
	modelIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`)
	effortPattern  = regexp.MustCompile(`^[a-z0-9_-]{1,16}$`)
)

const maxModels = 200

func (n *Node) registerModels() {
	n.Handle(string(capability.CursorModels), n.cursorModels)
	n.Handle(string(capability.CursorModelSelect), n.cursorModelSelect)
}

// ModelList is the result of cursor.models: the model picker of a
// conversation's prompt input.
type ModelList struct {
	Conversation string       `json:"conversation"`
	Current      CurrentModel `json:"current"`
	MultiModel   bool         `json:"multi_model,omitempty"`
	Models       []ModelInfo  `json:"models"`
}

type CurrentModel struct {
	ModelID string `json:"model_id"`
	Display string `json:"display"`
	MaxMode bool   `json:"max_mode"`
	Auto    bool   `json:"auto"`
	Effort  string `json:"effort,omitempty"` // reasoning effort in use; "" when the model has none
	Fast    *bool  `json:"fast,omitempty"`   // Fast in use, when the model offers it; nil when it does not
}

// ModelInfo is one model the picker offers. MaxOnly and NeedsConfirmation
// ones cannot be picked through tether. Efforts is the reasoning efforts a
// non-Max pick can name, in Cursor's order; empty when the model has none.
type ModelInfo struct {
	ID                string   `json:"id"`
	Display           string   `json:"display"`
	MaxOnly           bool     `json:"max_only,omitempty"`
	NeedsConfirmation bool     `json:"needs_confirmation,omitempty"`
	Efforts           []string `json:"efforts"`
	DefaultEffort     string   `json:"default_effort"`
	Fast              bool     `json:"fast,omitempty"`         // a non-Max variant can set Fast on
	DefaultFast       bool     `json:"default_fast,omitempty"` // the default non-Max variant is Fast
}

// modelWindow brings conv (the conversation in front when empty) to the
// front of its window; an agent window reads and sets any of its agents'
// models where they are.
func (n *Node) modelWindow(ctx context.Context, what, conv string) (*bridgeConn, error) {
	if conv != "" && !validConv(conv) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "invalid conversation id")
	}
	c := n.br.pick(conv)
	if conv == "" && n.br.Connected() {
		// Reading follows the focused window too, so a list and the pick
		// made from it name the same composer; only the pick insists on it.
		if front := n.br.focused(); front != nil {
			c = front
		} else if what == "model select" {
			return nil, protocol.NewError(protocol.CodeUnavailable, "no Cursor window has unambiguous focus; give a conversation id or focus its window (电脑上没有唯一的前台 Cursor 窗口：带对话 id，或在电脑上把窗口切到前台)")
		}
	}
	if c == nil {
		return nil, bridgeError(what, errNoBridge)
	}
	if conv != "" && !c.snapshot().Glass {
		if err := n.br.focus(ctx, c, conv); err != nil {
			return nil, bridgeError(what, err)
		}
	}
	return c, nil
}

// modelError maps a refusal of the script: an older script that has no
// model ops asks for the patch to be applied again.
func modelError(what string, err error) error {
	var eb *errBridge
	if errors.As(err, &eb) {
		switch eb.reason {
		case "unsupported":
			return protocol.NewError(protocol.CodeUnsupported, "%s: the Cursor bridge is older than this node; patch Cursor again and reload it", what)
		case "busy":
			return protocol.NewError(protocol.CodeUnavailable, "%s: the conversation is generating", what)
		case "refused: max-only":
			return protocol.NewError(protocol.CodeBadRequest, "%s: that model needs Max Mode; pick it in Cursor itself", what)
		case "refused: needs confirmation":
			return protocol.NewError(protocol.CodeBadRequest, "%s: that model asks for a confirmation; pick it in Cursor itself", what)
		case "refused: no auto":
			return protocol.NewError(protocol.CodeBadRequest, "%s: this Cursor offers no Auto here", what)
		case "refused: multi-model":
			return protocol.NewError(protocol.CodeBadRequest, "%s: the composer runs several models at once", what)
		case "refused: unknown model":
			return protocol.NewError(protocol.CodeBadRequest, "%s: Cursor offers no such model; see cursor.models", what)
		case "refused: no effort choice":
			return protocol.NewError(protocol.CodeBadRequest, "%s: that model has no reasoning effort to choose", what)
		case "refused: unknown effort":
			return protocol.NewError(protocol.CodeBadRequest, "%s: Cursor offers no such effort for that model; see cursor.models", what)
		case "refused: effort needs max":
			return protocol.NewError(protocol.CodeBadRequest, "%s: that effort needs Max Mode; pick it in Cursor itself", what)
		case "refused: no fast choice":
			return protocol.NewError(protocol.CodeBadRequest, "%s: that model has no Fast choice", what)
		case "refused: fast needs max":
			return protocol.NewError(protocol.CodeBadRequest, "%s: Fast needs Max Mode; pick it in Cursor itself", what)
		case "refused: fast not available at this effort":
			return protocol.NewError(protocol.CodeBadRequest, "%s: Fast is not available at this effort", what)
		case "refused: fast must be true or false":
			return protocol.NewError(protocol.CodeBadRequest, "%s: fast must be true or false", what)
		case "refused: model needs an agent window":
			return protocol.NewError(protocol.CodeUnavailable, "%s: only a Cursor agent window takes a model for a new chat", what)
		case "not-found":
			return protocol.NewError(protocol.CodeUnavailable, "%s: no model picker for that conversation, or no such model", what)
		}
	}
	return bridgeError(what, err)
}

// modelCall runs a model op in window c. An agent window whose script reads
// models only from the picker in front (an older one) is not-found for a
// conversation not in front: it is brought there and asked again.
func (n *Node) modelCall(ctx context.Context, c *bridgeConn, op, conv string, args map[string]string) (json.RawMessage, error) {
	raw, err := n.br.call(ctx, c, op, args, bridgeCallTimeout)
	var eb *errBridge
	if err == nil || conv == "" || !errors.As(err, &eb) || eb.reason != "not-found" {
		return raw, err
	}
	if st := c.snapshot(); !st.Glass || st.Active == conv {
		return raw, err
	}
	if ferr := n.br.focus(ctx, c, conv); ferr != nil {
		return nil, err
	}
	return n.br.call(ctx, c, op, args, bridgeCallTimeout)
}

func (n *Node) cursorModels(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		ID string `json:"id"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if out, ok, err := n.moltenModels(ctx, a.ID); ok {
		return out, err
	}
	c, err := n.modelWindow(ctx, "models", a.ID)
	if err != nil {
		return nil, err
	}
	raw, err := n.modelCall(ctx, c, "models", a.ID, map[string]string{"conversation": a.ID})
	if err != nil {
		return nil, modelError("models", err)
	}
	var out ModelList
	if err := json.Unmarshal(raw, &out); err != nil {
		n.log.Warn("models: malformed answer from the bridge")
		return nil, protocol.NewError(protocol.CodeUnavailable, "models: malformed answer from Cursor")
	}
	if len(out.Models) > maxModels {
		out.Models = out.Models[:maxModels]
	}
	if out.Models == nil {
		out.Models = []ModelInfo{}
	}
	for i := range out.Models {
		if out.Models[i].Efforts == nil {
			out.Models[i].Efforts = []string{}
		}
	}
	return out, nil
}

// checkCursorEffort rejects an effort that is not a short token, and an
// effort named without a model: the parameter set belongs to one model.
func checkCursorEffort(model, effort string) error {
	if effort == "" {
		return nil
	}
	if !effortPattern.MatchString(effort) {
		return protocol.NewError(protocol.CodeBadRequest, "invalid effort")
	}
	if model == "" {
		return protocol.NewError(protocol.CodeBadRequest, "effort needs a model")
	}
	return nil
}

// putFast records a client's Fast choice on a bridge op. Nil leaves Fast as it is.
func putFast(args map[string]string, fast *bool) {
	if fast == nil {
		return
	}
	if *fast {
		args["fast"] = "true"
	} else {
		args["fast"] = "false"
	}
}

// checkSendModel checks the model, effort and Fast a Cursor send, 继续 or new
// chat names. Changing any of them takes cursor.model.select, as picking a
// model alone does. An effort is the reasoning effort of that model. Fast is
// that model's Fast parameter; nil leaves it.
func (n *Node) checkSendModel(c Caller, model, effort string, fast *bool) error {
	if model != "" && !modelIDPattern.MatchString(model) {
		return protocol.NewError(protocol.CodeBadRequest, "invalid model id")
	}
	if err := checkCursorEffort(model, effort); err != nil {
		return err
	}
	if fast != nil && model == "" {
		return protocol.NewError(protocol.CodeBadRequest, "fast needs a model")
	}
	if model == "" && effort == "" && fast == nil {
		return nil
	}
	if c.Remote && !n.deviceHas(c.Device, capability.CursorModelSelect) {
		return protocol.NewError(protocol.CodeUnauthorized, "choosing a model needs %s; nothing was sent", capability.CursorModelSelect)
	}
	return nil
}

// cursorModelSelect picks a model for a conversation. Picked in a classic
// window, Cursor also makes it the default for new conversations; an agent
// window sets it for that conversation only.
func (n *Node) cursorModelSelect(ctx context.Context, c Caller, args json.RawMessage) (any, error) {
	var a struct {
		ID      string `json:"id"`
		ModelID string `json:"model_id"`
		Effort  string `json:"effort"`
		Fast    *bool  `json:"fast,omitempty"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if !modelIDPattern.MatchString(a.ModelID) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "model_id must be a model name from cursor.models")
	}
	if err := checkCursorEffort(a.ModelID, a.Effort); err != nil {
		return nil, err
	}
	if a.ID != "" && n.owned(a.ID) {
		return n.moltenSelect(ctx, a.ID, a.ModelID, a.Effort, a.Fast)
	}
	w, err := n.modelWindow(ctx, "model select", a.ID)
	if err != nil {
		return nil, err
	}
	target := a.ID
	if a.ID == "" && n.moltenPresent() {
		// The script's own choice for an empty id is whatever has focus by
		// then, which the snapshot may not show yet: name the one it shows.
		target = w.snapshot().Active
		if target == "" {
			return nil, protocol.NewError(protocol.CodeUnavailable, "model select: no conversation is in front of the focused Cursor window; give a conversation id; nothing was changed")
		}
		if n.owned(target) {
			return n.moltenSelect(ctx, target, a.ModelID, a.Effort, a.Fast)
		}
	}
	setArgs := map[string]string{"conversation": target, "model_id": a.ModelID}
	if a.Effort != "" {
		setArgs["effort"] = a.Effort
	}
	putFast(setArgs, a.Fast)
	raw, err := n.modelCall(ctx, w, "set_model", a.ID, setArgs)
	if err != nil {
		return nil, modelError("model select", err)
	}
	var out struct {
		Conversation string `json:"conversation"`
		ModelID      string `json:"model_id"`
		MaxMode      bool   `json:"max_mode"`
	}
	_ = json.Unmarshal(raw, &out)
	if a.Effort == "" {
		n.log.Info("cursor model selected", "device", c.Device, "conversation", out.Conversation, "model", a.ModelID)
	} else {
		n.log.Info("cursor model selected", "device", c.Device, "conversation", out.Conversation, "model", a.ModelID, "effort", a.Effort)
	}
	return out, nil
}
