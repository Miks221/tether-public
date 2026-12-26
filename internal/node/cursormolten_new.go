package node

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/launch"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc"
	"github.com/Miks221/tether-public/internal/protocol"
)

// moltenNewChat opens a Molten session and sends its first prompt. The
// Agents window mints the session id, creates the session in the folder,
// then sends the prompt; a chosen model goes on that first send.
func (n *Node) moltenNewChat(ctx context.Context, caller Caller, workspace, prompt, model, effort string, fast *bool, attachments []string) (any, error) {
	b, _ := n.moltenBundle()
	return n.openMoltenChat(ctx, caller, b, workspace, prompt, model, effort, fast, attachments)
}

func (n *Node) openMoltenChat(ctx context.Context, caller Caller, b *adapters.Bundle, workspace, prompt, model, effort string, fast *bool, attachments []string) (any, error) {
	if len(attachments) > 0 {
		return nil, protocol.NewError(protocol.CodeUnsupported, "new chat: Molten does not take pictures; nothing was sent")
	}
	if err := n.checkSendModel(caller, model, effort, fast); err != nil {
		return nil, err
	}
	ws, err := moltenWorkspace(workspace)
	if err != nil {
		return nil, err
	}
	if b == nil || !moltenCreateFields(b.Create) || !moltenSendFields(b.Send) {
		return nil, protocol.NewError(protocol.CodeUnsupported, "new chat: this Cursor cannot open a Molten chat; nothing was sent")
	}
	if model == "default" {
		if effort != "" || fast != nil {
			return nil, protocol.NewError(protocol.CodeBadRequest, "new chat: Auto does not take an effort or Fast; nothing was sent")
		}
		model = ""
	}
	if model != "" && !moltenModelFields(b.Models) {
		return nil, protocol.NewError(protocol.CodeUnsupported, "new chat: this Cursor cannot run a Molten chat on a chosen model; nothing was sent")
	}
	mode, err := n.moltenExecMode(caller, ws)
	if err != nil {
		return nil, err
	}
	ok, why := n.moltenAdmit(ctx)
	if !ok {
		return nil, moltenWriteError(string(why))
	}
	// Create, the permission push and the title stay on this client. It
	// records the session from the create, and another client would not.
	cl, why := n.moltenClient()
	if cl == nil {
		return nil, moltenWriteError(string(why))
	}

	n.beginCreate()
	n.beginBusy()
	defer func() {
		n.endBusy()
		n.endCreate()
	}()

	var requested map[string]any
	if model != "" {
		requested, err = n.moltenResolveModel(ctx, cl, b, model, effort, fast)
		if err != nil {
			return nil, err
		}
	}
	id := uuid4()
	client := uuid4()
	var created map[string]json.RawMessage
	err = cl.Call(ctx, rpc.CreateSession(), moltenCreateBody(b, id, client, ws), &created)
	if err != nil {
		return nil, n.moltenNewFail("open a session", n.classifySend(err), false)
	}
	if err := n.moltenPushPermit(ctx, cl, b, id, client, mode); err != nil {
		return nil, n.moltenNewFail("set permissions", n.classifySend(err), true)
	}
	if err := n.moltenSetTitle(ctx, cl, b, id, prompt); err != nil {
		return nil, n.moltenNewFail("set the title", n.classifySend(err), true)
	}
	n.noteMoltenPrompt(id, prompt)
	n.keepOrigin(hostCursor, id, ws, originFrom(ctx))
	turn, err := n.moltenFirstSend(ctx, cl, b, id, client, prompt, requested)
	if err != nil {
		n.log.Warn("new chat via molten", "conversation", id, "err", err.Error())
		return nil, n.moltenNewFail("take the first prompt", err, true)
	}
	if model != "" {
		n.moltenStickySet(id, model, effort, fast)
	}
	args := []any{"conversation", id, "workspace", workspaceName(ws), "prompt_bytes", len(prompt), "turn", turn}
	if model != "" {
		args = append(args, "model", model)
	}
	n.log.Info("new chat created via molten", args...)
	return map[string]any{"opened": true, "conversation": id}, nil
}

func moltenWorkspace(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if err := launch.CheckOpenPath(raw); err != nil || !isDir(raw) {
		return "", protocol.NewError(protocol.CodeBadRequest, "workspace must be an existing absolute local folder")
	}
	return filepath.Clean(raw), nil
}

func moltenCreateFields(c adapters.DaemonCreate) bool {
	return c.Session != "" && c.Options != "" && c.Paths != ""
}

func moltenSendFields(s adapters.DaemonSend) bool {
	return s.Session != "" && s.Text != "" && s.MessageID != "" && s.Options != "" &&
		s.OmitFiles != "" && s.HostHooks != "" && s.Turn != "" && s.Running != ""
}

func moltenModelFields(m adapters.DaemonModels) bool {
	return m.Models != "" && m.ID != "" && m.Requested != "" && m.MaxMode != "" &&
		m.Params != "" && m.ParamID != "" && m.Value != "" && m.Boolean != "" &&
		m.Options != "" && m.MaxOnly != "" && m.Name != ""
}

func moltenCreateBody(b *adapters.Bundle, session, client, workspace string) map[string]any {
	c := b.Create
	opts := map[string]any{c.Paths: []string{workspace}}
	if c.Policy != "" && c.PolicyUser != "" {
		opts[c.Policy] = c.PolicyUser
	}
	body := map[string]any{c.Session: session, c.Options: opts}
	if c.Client != "" && client != "" {
		body[c.Client] = client
	}
	return body
}

func (n *Node) moltenResolveModel(ctx context.Context, cl *rpc.Client, b *adapters.Bundle, model, effort string, fast *bool) (map[string]any, error) {
	var ans map[string]json.RawMessage
	if err := cl.Call(ctx, rpc.ListModels(), map[string]any{}, &ans); err != nil {
		return nil, n.moltenNewFail("list models", n.classifySend(err), false)
	}
	cat, _, err := moltenReadCatalog(b, ans)
	if err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "new chat: Molten did not list models")
	}
	return moltenRequested(b, model, effort, fast, cat, "new chat")
}

func (n *Node) moltenFirstSend(ctx context.Context, cl *rpc.Client, b *adapters.Bundle, session, client, text string, requested map[string]any) (string, error) {
	f := b.Send
	body := map[string]any{
		f.Session: session, f.Text: text, f.MessageID: moltenNewMessageID(),
		f.Options: map[string]any{f.OmitFiles: true, f.HostHooks: true},
	}
	if b.Create.Client != "" && client != "" {
		body[b.Create.Client] = client
	}
	if requested != nil {
		body[b.Models.Requested] = requested
	}
	t0 := n.now().UnixMilli()
	n.primeMoltenFollow(session)
	var ans map[string]json.RawMessage
	err := cl.Call(rpc.WithSession(ctx, session), rpc.SendMessage(), body, &ans)
	if err != nil {
		err = n.classifySend(err)
		if !errors.Is(err, errHostUncertain) {
			n.dropMoltenFollow(session)
		}
		return "", err
	}
	sent := moltenSent{
		turn: rawText(ans[f.Turn]), delivered: rawText(ans[f.Delivered]),
		running: rawText(ans[f.Running]),
	}
	if moltenSendLanded(b, sent) {
		n.noteMoltenSent(session, sent.turn, t0)
		return sent.turn, nil
	}
	ok, err := n.moltenConfirm(ctx, cl, b, session, sent.turn, nil)
	if err != nil {
		return "", errHostUncertain
	}
	if !ok {
		return "", errMoltenUnconfirmed
	}
	n.noteMoltenSent(session, sent.turn, t0)
	return sent.turn, nil
}

func (n *Node) moltenNewFail(what string, err error, opened bool) error {
	switch {
	case errors.Is(err, errHostUncertain):
		if opened {
			return protocol.NewError(protocol.CodeUnavailable, "new chat: the daemon did not answer and the first prompt may have gone out; it was not sent again")
		}
		return protocol.NewError(protocol.CodeUnavailable, "new chat: the daemon did not answer and the session may have been opened; it was not tried again")
	case errors.Is(err, errMoltenUnconfirmed):
		return protocol.NewError(protocol.CodeUnavailable, "failed: unconfirmed")
	case errors.Is(err, errMoltenNotFound):
		return protocol.NewError(protocol.CodeBadRequest, "not_found")
	default:
		if why := rpc.Reason(err); why != "" {
			return moltenWriteError(why)
		}
		var de *rpc.Error
		if errors.As(err, &de) && de.Code != "" {
			return protocol.NewError(protocol.CodeUnavailable, "new chat: Molten did not %s (%s)", what, de.Code)
		}
		return protocol.NewError(protocol.CodeUnavailable, "new chat: Molten did not %s", what)
	}
}

type moltenParam struct {
	id, name string
	boolean  bool
	options  []string
}

type moltenKV struct{ id, value string }

type moltenVariant struct {
	max, defNonMax bool
	params         []moltenKV
}

type moltenModel struct {
	id, name string
	maxOnly  bool
	params   []moltenParam
	base     []moltenKV
	variants []moltenVariant
}

func moltenReadCatalog(b *adapters.Bundle, ans map[string]json.RawMessage) ([]moltenModel, string, error) {
	raw := ans[b.Models.Models]
	if !rawPresent(raw) {
		return nil, "", nil
	}
	var rows []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, "", err
	}
	out := make([]moltenModel, 0, len(rows))
	for _, row := range rows {
		id := rawText(row[b.Models.ID])
		if id == "" {
			continue
		}
		variants := moltenReadVariants(b, row[b.Models.Variants])
		out = append(out, moltenModel{
			id: id, name: rawText(row[b.Models.Name]), maxOnly: rawBool(row[b.Models.MaxOnly]),
			params: moltenReadParams(b, row[b.Models.Params]),
			base:   baseParams(variants), variants: variants,
		})
	}
	def := ""
	if b.Models.Default != "" {
		def = rawText(ans[b.Models.Default])
	}
	return out, def, nil
}

func moltenReadParams(b *adapters.Bundle, raw json.RawMessage) []moltenParam {
	var rows []map[string]json.RawMessage
	if json.Unmarshal(raw, &rows) != nil {
		return nil
	}
	var out []moltenParam
	for _, row := range rows {
		p := moltenParam{
			id: rawText(row[b.Models.ParamID]), name: rawText(row[b.Models.Name]),
			boolean: rawBool(row[b.Models.Boolean]), options: moltenReadOptions(b, row[b.Models.Options]),
		}
		if p.id != "" {
			out = append(out, p)
		}
	}
	return out
}

func moltenReadOptions(b *adapters.Bundle, raw json.RawMessage) []string {
	var rows []map[string]json.RawMessage
	if json.Unmarshal(raw, &rows) != nil {
		return nil
	}
	var out []string
	for _, row := range rows {
		if v := rawScalar(row[b.Models.Value]); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func moltenReadVariants(b *adapters.Bundle, raw json.RawMessage) []moltenVariant {
	if b.Models.Variants == "" || !rawPresent(raw) {
		return nil
	}
	var rows []map[string]json.RawMessage
	if json.Unmarshal(raw, &rows) != nil {
		return nil
	}
	out := make([]moltenVariant, 0, len(rows))
	for _, row := range rows {
		out = append(out, moltenVariant{
			max: rawBool(row[b.Models.VarMax]), defNonMax: rawBool(row[b.Models.VarDefault]),
			params: moltenReadKV(b, row[b.Models.Params]),
		})
	}
	return out
}

func moltenReadKV(b *adapters.Bundle, raw json.RawMessage) []moltenKV {
	var rows []map[string]json.RawMessage
	if json.Unmarshal(raw, &rows) != nil {
		return nil
	}
	var out []moltenKV
	for _, row := range rows {
		id := rawText(row[b.Models.ParamID])
		if id == "" {
			continue
		}
		out = append(out, moltenKV{id: id, value: rawScalar(row[b.Models.Value])})
	}
	return out
}

func baseParams(variants []moltenVariant) []moltenKV {
	var fallback []moltenKV
	for _, v := range variants {
		if v.max {
			continue
		}
		if v.defNonMax {
			return append([]moltenKV(nil), v.params...)
		}
		if fallback == nil {
			fallback = v.params
		}
	}
	return append([]moltenKV(nil), fallback...)
}

func moltenRequested(b *adapters.Bundle, model, effort string, fast *bool, cat []moltenModel, what string) (map[string]any, error) {
	if what == "" {
		what = "new chat"
	}
	var found *moltenModel
	for i := range cat {
		if cat[i].id == model {
			found = &cat[i]
			break
		}
	}
	if found == nil {
		return nil, protocol.NewError(protocol.CodeBadRequest, "%s: Cursor offers no such model; nothing was sent", what)
	}
	if found.maxOnly {
		return nil, protocol.NewError(protocol.CodeBadRequest, "%s: that model needs Max Mode; pick it in Cursor itself; nothing was sent", what)
	}
	params := append([]moltenKV(nil), found.base...)
	if effort != "" {
		p, ok := pickEffort(found.params)
		if !ok {
			return nil, protocol.NewError(protocol.CodeBadRequest, "%s: that model has no reasoning effort to choose; nothing was sent", what)
		}
		val, err := effortChoice(found, p, effort, what)
		if err != nil {
			return nil, err
		}
		params = setKV(params, p.id, val)
	}
	if fast != nil {
		p, ok := pickFast(found.params)
		if !ok {
			return nil, protocol.NewError(protocol.CodeBadRequest, "%s: that model has no Fast choice; nothing was sent", what)
		}
		val, err := fastChoice(found, p, *fast, what)
		if err != nil {
			return nil, err
		}
		params = setKV(params, p.id, val)
	}
	rm := map[string]any{b.Models.ID: model, b.Models.MaxMode: false}
	if len(params) > 0 {
		arr := make([]map[string]any, 0, len(params))
		for _, kv := range params {
			arr = append(arr, map[string]any{b.Models.ParamID: kv.id, b.Models.Value: kv.value})
		}
		rm[b.Models.Params] = arr
	}
	return rm, nil
}

func effortChoice(m *moltenModel, p moltenParam, effort, what string) (string, error) {
	if what == "" {
		what = "new chat"
	}
	val := effort
	if len(p.options) > 0 {
		got, ok := catalogValue(p.options, effort)
		if !ok {
			return "", protocol.NewError(protocol.CodeBadRequest, "%s: Cursor offers no such effort for that model; nothing was sent", what)
		}
		val = got
	}
	if !variantAllows(m, p.id, val) {
		return "", protocol.NewError(protocol.CodeBadRequest, "%s: that effort needs Max Mode; pick it in Cursor itself; nothing was sent", what)
	}
	return val, nil
}

func fastChoice(m *moltenModel, p moltenParam, on bool, what string) (string, error) {
	if what == "" {
		what = "new chat"
	}
	want := "false"
	if on {
		want = "true"
	}
	if len(p.options) > 0 {
		got, ok := catalogValue(p.options, want)
		if !ok {
			return "", protocol.NewError(protocol.CodeBadRequest, "%s: that model has no Fast choice; nothing was sent", what)
		}
		want = got
	}
	if !variantAllows(m, p.id, want) {
		return "", protocol.NewError(protocol.CodeBadRequest, "%s: Fast needs Max Mode; pick it in Cursor itself; nothing was sent", what)
	}
	return want, nil
}

func variantAllows(m *moltenModel, id, value string) bool {
	if len(m.variants) == 0 {
		return true
	}
	onMax, onNon := false, false
	for _, v := range m.variants {
		for _, kv := range v.params {
			if kv.id != id || (kv.value != value && !strings.EqualFold(kv.value, value)) {
				continue
			}
			if v.max {
				onMax = true
			} else {
				onNon = true
			}
		}
	}
	if onNon {
		return true
	}
	return !onMax
}

func pickEffort(params []moltenParam) (moltenParam, bool) {
	for _, p := range params {
		if p.id == "effort" || p.id == "reasoning_effort" || p.id == "reasoning" && !p.boolean {
			return p, true
		}
	}
	for _, p := range params {
		if strings.Contains(strings.ToLower(p.name), "effort") {
			return p, true
		}
	}
	return moltenParam{}, false
}

func pickFast(params []moltenParam) (moltenParam, bool) {
	for _, p := range params {
		if p.boolean && (p.id == "fast" || strings.EqualFold(p.name, "fast")) {
			return p, true
		}
	}
	for _, p := range params {
		if p.id == "fast" || strings.EqualFold(p.name, "fast") {
			return p, true
		}
	}
	return moltenParam{}, false
}

func catalogValue(options []string, want string) (string, bool) {
	for _, o := range options {
		if o == want {
			return o, true
		}
	}
	for _, o := range options {
		if strings.EqualFold(o, want) {
			return o, true
		}
	}
	return "", false
}

func setKV(params []moltenKV, id, value string) []moltenKV {
	for i := range params {
		if params[i].id == id {
			params[i].value = value
			return params
		}
	}
	return append(params, moltenKV{id: id, value: value})
}

func rawBool(raw json.RawMessage) bool {
	var v bool
	return json.Unmarshal(raw, &v) == nil && v
}

func rawScalar(raw json.RawMessage) string {
	if s := rawText(raw); s != "" {
		return s
	}
	raw = bytesTrim(raw)
	if string(raw) == "true" || string(raw) == "false" {
		return string(raw)
	}
	return ""
}

func bytesTrim(raw json.RawMessage) json.RawMessage {
	return json.RawMessage(strings.TrimSpace(string(raw)))
}
