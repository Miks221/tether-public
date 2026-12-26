package node

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/molten"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc"
	"github.com/Miks221/tether-public/internal/protocol"
)

// moltenModelList is cursor.models answered from the Molten daemon's
// catalog. Current is the model's sticky choice for the conversation,
// including effort and fast, else the model the daemon's session list
// names, else a model id the session store still lists, else the catalog's
// default. Source is "molten".
type moltenModelList struct {
	Conversation string            `json:"conversation"`
	Current      CurrentModel      `json:"current"`
	Models       []moltenModelInfo `json:"models"`
	Source       string            `json:"source"`
}

// moltenModelInfo is a picker row plus the parameter id its efforts are
// sent under (Grok's is reasoning_effort).
type moltenModelInfo struct {
	ModelInfo
	EffortParam string `json:"effort_param,omitempty"`
}

// moltenModels answers cursor.models from the daemon when conv is a Molten
// session, or when no Cursor window bridge is connected and the surface is
// Molten. handled is false when the bridge path answers instead.
func (n *Node) moltenModels(ctx context.Context, conv string) (out any, handled bool, err error) {
	if !n.cfg.Cursor.MoltenEnabled() || conv != "" && !validConv(conv) {
		return nil, false, nil
	}
	b, _ := n.moltenBundle()
	if b == nil || !moltenCatalogFields(b.Models) {
		return nil, false, nil
	}
	owned := conv != "" && n.owned(conv)
	bridged := n.br.Connected()
	if !owned && bridged {
		return nil, false, nil
	}
	rec := n.recognizeMolten()
	if ok, why := n.admitWith(ctx, rec); !ok {
		s := rec.Surface()
		if bridged || !owned && s != molten.SurfaceMolten && s != molten.SurfaceMoltenHint {
			return nil, false, nil
		}
		return nil, true, moltenModelsUnreachable(string(why))
	}
	cl, why := n.moltenClient()
	if cl == nil {
		return nil, true, moltenModelsUnreachable(string(why))
	}
	var ans map[string]json.RawMessage
	if err := cl.Call(ctx, rpc.ListModels(), map[string]any{}, &ans); err != nil {
		n.log.Warn("models: molten daemon did not list models", "err", err.Error())
		return nil, true, moltenModelsError(err)
	}
	cat, def, err := moltenReadCatalog(b, ans)
	if err != nil {
		n.log.Warn("models: malformed catalog from the molten daemon")
		return nil, true, protocol.NewError(protocol.CodeUnavailable, "models: malformed answer from Cursor's agent daemon")
	}
	list := moltenModelList{Conversation: conv, Models: moltenModelRows(cat), Source: "molten", Current: n.moltenCurrent(ctx, conv, cat, def)}
	return list, true, nil
}

func (n *Node) moltenCurrent(ctx context.Context, conv string, cat []moltenModel, def string) CurrentModel {
	if conv == "" {
		conv = n.moltenOnlyChoice()
	}
	id, effort := "", ""
	var fast *bool
	var max bool
	if ch, ok := n.moltenStickyGet(conv); ok && ch.model != "" {
		id, effort, fast = ch.model, ch.effort, ch.fast
	} else if pinned, params, pinnedMax, ok := n.moltenSessionModel(ctx, conv); ok && pinned != "" {
		id, max = pinned, pinnedMax
		effort, fast = moltenParamsChoice(cat, pinned, params)
	} else if stored := n.moltenStoredModel(ctx, conv); stored != "" {
		id = stored
	} else if conv != "" && catalogModel(cat, def) != nil {
		id = def
	}
	if id == "" {
		return CurrentModel{}
	}
	display := id
	for _, m := range cat {
		if m.id == id && m.name != "" {
			display = m.name
			break
		}
	}
	return CurrentModel{ModelID: id, Display: display, MaxMode: max, Effort: effort, Fast: fast}
}

// moltenSessionModel is the model the daemon's session list has for conv.
// The poll's cache is enough while the session is on the active list; a
// miss reads once, and an archived session is read only then. A new poll
// replaces the cached row, so a new turn drops the previous model.
func (n *Node) moltenSessionModel(ctx context.Context, conv string) (string, []moltenKV, bool, bool) {
	if conv == "" || !validConv(conv) {
		return "", nil, false, false
	}
	if id, params, max, ok := n.cachedMoltenModel(conv); ok {
		return id, params, max, id != ""
	}
	b, _ := n.moltenBundle()
	cl, _ := n.moltenClient()
	if b == nil || cl == nil {
		return "", nil, false, false
	}
	if !n.moltenListCached() {
		sess, err := listMolten(ctx, cl, b)
		if err != nil {
			return "", nil, false, false
		}
		n.storeMoltenList(cl, sess)
		if s, ok := sess[conv]; ok && s.modelKnown && s.modelID != "" {
			return s.modelID, s.modelKV, s.modelMax, true
		}
		if _, ok := sess[conv]; ok {
			return "", nil, false, false
		}
	}
	sess, err := listMoltenArchived(ctx, cl, b)
	if err != nil {
		return "", nil, false, false
	}
	s, ok := sess[conv]
	if !ok || !s.modelKnown || s.modelID == "" {
		return "", nil, false, false
	}
	return s.modelID, s.modelKV, s.modelMax, true
}

func (n *Node) cachedMoltenModel(conv string) (string, []moltenKV, bool, bool) {
	c := &n.mx.ctl
	c.mu.Lock()
	defer c.mu.Unlock()
	s, ok := c.sess[conv]
	if !ok || !s.modelKnown {
		return "", nil, false, false
	}
	return s.modelID, s.modelKV, s.modelMax, true
}

func (n *Node) moltenListCached() bool {
	c := &n.mx.ctl
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.listed
}

// moltenListedModel reads one session row's model. modelId wins; a row
// that only has requestedModel uses that. An id the node would not send
// is dropped. known is true once the bundle names a place to read.
func moltenListedModel(b *adapters.Bundle, row map[string]json.RawMessage) (string, []moltenKV, bool, bool) {
	if b.List.Model == "" && b.Models.Requested == "" {
		return "", nil, false, false
	}
	id := ""
	if b.List.Model != "" {
		id = rawText(row[b.List.Model])
	}
	var params []moltenKV
	max := false
	if raw := row[b.Models.Requested]; rawPresent(raw) {
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) == nil {
			if id == "" {
				id = rawText(obj[b.Models.ID])
			}
			max = rawBool(obj[b.Models.MaxMode])
			params = moltenReadKV(b, obj[b.Models.Params])
		}
	}
	if id != "" && !modelIDPattern.MatchString(id) {
		return "", nil, false, true
	}
	return id, params, max, true
}

func catalogModel(cat []moltenModel, id string) *moltenModel {
	if id == "" {
		return nil
	}
	for i := range cat {
		if cat[i].id == id {
			return &cat[i]
		}
	}
	return nil
}

// moltenParamsChoice maps a session's requested parameters onto the effort
// and Fast the catalog defines for that model. Other parameters are ignored.
func moltenParamsChoice(cat []moltenModel, id string, params []moltenKV) (string, *bool) {
	m := catalogModel(cat, id)
	if m == nil {
		return "", nil
	}
	effort := ""
	if p, ok := pickEffort(m.params); ok {
		if v, ok := kvValue(params, p.id); ok && effortPattern.MatchString(v) {
			effort = v
		}
	}
	var fast *bool
	if p, ok := pickFast(m.params); ok {
		v, ok := kvValue(params, p.id)
		if !ok {
			return effort, nil
		}
		switch strings.ToLower(v) {
		case "true", "fast":
			on := true
			fast = &on
		case "false":
			off := false
			fast = &off
		}
	}
	return effort, fast
}

// moltenOnlyChoice is the one conversation tether has a model for. The
// page reads the catalog without naming a conversation, so a window is not
// focused. One choice is that conversation's. Several are not guessed.
func (n *Node) moltenOnlyChoice() string {
	c := &n.mx.ctl
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.choices) != 1 {
		return ""
	}
	for id := range c.choices {
		return id
	}
	return ""
}

func (n *Node) moltenStoredModel(ctx context.Context, conv string) string {
	if conv == "" {
		return ""
	}
	r := n.moltenReader()
	if r == nil {
		return ""
	}
	return r.SessionModel(ctx, conv)
}

func moltenCatalogFields(m adapters.DaemonModels) bool {
	return m.Models != "" && m.ID != ""
}

func moltenModelsUnreachable(why string) error {
	if why == "" {
		why = string(molten.ReasonSurface)
	}
	return protocol.NewError(protocol.CodeUnavailable, "models: Cursor's agent daemon is not reachable (%s)", why)
}

func moltenModelsError(err error) error {
	if why := rpc.Reason(err); why != "" {
		return moltenModelsUnreachable(why)
	}
	var de *rpc.Error
	if errors.As(err, &de) && de.Code != "" {
		return protocol.NewError(protocol.CodeUnavailable, "models: Cursor's agent daemon refused to list its models (%s)", de.Code)
	}
	return protocol.NewError(protocol.CodeUnavailable, "models: Cursor's agent daemon did not list its models")
}

// moltenModelRows turns the catalog into picker rows. A model id the node
// would refuse to send is left out; efforts and Fast are what a non-Max
// pick can name, the same checks a send with that model runs.
func moltenModelRows(cat []moltenModel) []moltenModelInfo {
	out := make([]moltenModelInfo, 0, min(len(cat), maxModels))
	for i := range cat {
		if len(out) == maxModels {
			break
		}
		m := &cat[i]
		if !modelIDPattern.MatchString(m.id) {
			continue
		}
		row := moltenModelInfo{ModelInfo: ModelInfo{ID: m.id, Display: clipTitle(m.name), MaxOnly: m.maxOnly, Efforts: []string{}}}
		if row.Display == "" {
			row.Display = m.id
		}
		if p, ok := pickEffort(m.params); ok {
			row.Efforts = moltenEfforts(m, p)
			if len(row.Efforts) > 0 {
				row.EffortParam = p.id
				if v, ok := kvValue(m.base, p.id); ok && slices.Contains(row.Efforts, v) {
					row.DefaultEffort = v
				}
			}
		}
		if p, ok := pickFast(m.params); ok {
			if _, err := fastChoice(m, p, true, "models"); err == nil {
				row.Fast = true
				v, _ := kvValue(m.base, p.id)
				row.DefaultFast = strings.EqualFold(v, "true") || v == "fast"
			}
		}
		out = append(out, row)
	}
	return out
}

// moltenEfforts are p's values a non-Max pick can name, in the catalog's
// order: its options, or the values its variants carry when it lists none.
func moltenEfforts(m *moltenModel, p moltenParam) []string {
	values := p.options
	if len(values) == 0 {
		for _, v := range m.variants {
			if val, ok := kvValue(v.params, p.id); ok {
				values = append(values, val)
			}
		}
	}
	out := []string{}
	for _, v := range values {
		if effortPattern.MatchString(v) && !slices.Contains(out, v) && variantAllows(m, p.id, v) {
			out = append(out, v)
		}
	}
	return out
}

func kvValue(params []moltenKV, id string) (string, bool) {
	for _, kv := range params {
		if kv.id == id {
			return kv.value, true
		}
	}
	return "", false
}
