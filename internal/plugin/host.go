package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"regexp"
	"strings"
)

var eventTypePat = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`)

// handleHost answers one plugin→host call. log and event.emit are always
// available. The cursor methods require the permission the owner confirmed
// at install; a missing permission does no work and returns permission denied.
// cursor.patch.set and cursor.patch.status require cursor.patch. They never
// restart Cursor; needs tells the plugin what to ask the owner to do.
func (m *Manager) handleHost(id string, perms map[string]bool, method string, params json.RawMessage) (any, *rpcError) {
	switch method {
	case "log":
		return m.hostLog(id, params)
	case "event.emit":
		return m.hostEmit(id, params)
	case "cursor.info":
		if !perms[permInfo] {
			return nil, denied()
		}
		return m.hostInfo()
	case "cursor.session.apply":
		if !perms[permSession] {
			return nil, denied()
		}
		return m.hostApply(id, params)
	case "cursor.patch.set":
		if !perms[permPatch] {
			return nil, denied()
		}
		return m.hostPatchSet(id, params)
	case "cursor.patch.status":
		if !perms[permPatch] {
			return nil, denied()
		}
		st, err := m.PatchStatus(id)
		if err != nil {
			return nil, &rpcError{Code: -32602, Message: cleanText(err.Error(), 200)}
		}
		return st, nil
	case "account.add":
		if !perms[permAccounts] {
			return nil, denied()
		}
		return m.hostAccountAdd(id, params)
	default:
		return nil, &rpcError{Code: -32601, Message: "method not found"}
	}
}

func denied() *rpcError { return &rpcError{Code: -32001, Message: "permission denied"} }

func (m *Manager) hostLog(id string, params json.RawMessage) (any, *rpcError) {
	var body struct {
		Level  string         `json:"level"`
		Msg    string         `json:"msg"`
		Fields map[string]any `json:"fields"`
	}
	dec := json.NewDecoder(bytes.NewReader(params))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		return nil, &rpcError{Code: -32602, Message: "log takes level, msg and fields"}
	}
	msg, fields := sanitizeLog(body.Msg, body.Fields)
	level := slog.LevelInfo
	switch strings.ToLower(body.Level) {
	case "debug":
		level = slog.LevelDebug
	case "warn", "warning":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	attrs := []any{"plugin", id, "msg", msg}
	for k, v := range fields {
		attrs = append(attrs, k, v)
	}
	m.log.Log(context.Background(), level, "plugin log", attrs...)
	return map[string]any{"ok": true}, nil
}

func (m *Manager) hostEmit(id string, params json.RawMessage) (any, *rpcError) {
	var body struct {
		Type string          `json:"type"`
		Data json.RawMessage `json:"data"`
	}
	dec := json.NewDecoder(bytes.NewReader(params))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil || !eventTypePat.MatchString(body.Type) {
		return nil, &rpcError{Code: -32602, Message: "event.emit takes type and data"}
	}
	if len(body.Data) > eventMax {
		return nil, &rpcError{Code: -32602, Message: "event data is larger than 4 KiB"}
	}
	if len(bytes.TrimSpace(body.Data)) > 0 && !json.Valid(body.Data) {
		return nil, &rpcError{Code: -32602, Message: "event data is not json"}
	}
	payload := map[string]any{"plugin": id, "type": body.Type}
	if len(bytes.TrimSpace(body.Data)) > 0 && string(body.Data) != "null" {
		payload["data"] = body.Data
	}
	m.opt.event(EventFromPlugin, payload)
	return map[string]any{"ok": true}, nil
}

func (m *Manager) hostInfo() (any, *rpcError) {
	if m.opt.Info == nil {
		return nil, &rpcError{Code: -32603, Message: "cursor info is not available"}
	}
	info, err := m.opt.Info(m.ctx)
	if err != nil {
		return nil, &rpcError{Code: -32603, Message: cleanText(err.Error(), 200)}
	}
	return info, nil
}

func (m *Manager) hostPatchSet(id string, params json.RawMessage) (any, *rpcError) {
	var body struct {
		Unit    string `json:"unit"`
		Enabled bool   `json:"enabled"`
	}
	dec := json.NewDecoder(bytes.NewReader(params))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil || body.Unit == "" {
		return nil, &rpcError{Code: -32602, Message: "cursor.patch.set takes unit and enabled"}
	}
	res, err := m.PatchSet(m.ctx, id, body.Unit, body.Enabled)
	if err != nil {
		return nil, &rpcError{Code: -32602, Message: cleanText(err.Error(), 200)}
	}
	return res, nil
}

func (m *Manager) hostApply(id string, params json.RawMessage) (any, *rpcError) {
	var req SessionRequest
	dec := json.NewDecoder(bytes.NewReader(params))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || req.AccessToken == "" || req.RefreshToken == "" {
		return nil, &rpcError{Code: -32602, Message: "cursor.session.apply takes access_token, refresh_token, email and targets"}
	}
	if len(req.Targets) == 0 {
		req.Targets = []string{"desktop"}
	}
	seen := map[string]bool{}
	for _, t := range req.Targets {
		if (t != "desktop" && t != "cli") || seen[t] {
			return nil, &rpcError{Code: -32602, Message: "targets are desktop and cli"}
		}
		seen[t] = true
	}
	if m.opt.Apply == nil {
		return nil, &rpcError{Code: -32603, Message: "cursor session apply is not available"}
	}
	// Targets only. The tokens and the email stay out of the log.
	m.log.Info("plugin session apply", "plugin", id, "targets", append([]string{}, req.Targets...))
	res, err := m.opt.Apply(m.ctx, req)
	if err != nil {
		msg := cleanText(scrub(err.Error(), req.AccessToken, req.RefreshToken, req.Email), 200)
		m.log.Warn("plugin session apply failed", "plugin", id, "err", msg)
		return nil, &rpcError{Code: -32603, Message: msg}
	}
	for i := range res {
		res[i].Reason = cleanText(scrub(res[i].Reason, req.AccessToken, req.RefreshToken, req.Email), 200)
	}
	return map[string]any{"targets": res}, nil
}

func (m *Manager) hostAccountAdd(id string, params json.RawMessage) (any, *rpcError) {
	var body struct {
		App     string          `json:"app"`
		Payload json.RawMessage `json:"payload"`
	}
	dec := json.NewDecoder(bytes.NewReader(params))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil || body.App == "" || len(bytes.TrimSpace(body.Payload)) == 0 {
		return nil, &rpcError{Code: -32602, Message: "account.add takes app and payload"}
	}
	if m.opt.Add == nil {
		return nil, &rpcError{Code: -32603, Message: "account add is not available"}
	}
	secrets := jsonStrings(body.Payload)
	m.log.Info("plugin account add", "plugin", id, "app", body.App)
	eid, email, err := m.opt.Add(m.ctx, body.App, body.Payload)
	if err != nil {
		msg := cleanText(scrub(err.Error(), append(secrets, email, string(body.Payload))...), 200)
		m.log.Warn("plugin account add failed", "plugin", id, "app", body.App, "err", msg)
		return nil, &rpcError{Code: -32603, Message: msg}
	}
	return map[string]string{"id": eid, "email": email}, nil
}

func jsonStrings(raw json.RawMessage) []string {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return nil
	}
	var out []string
	var walk func(any)
	walk = func(x any) {
		switch t := x.(type) {
		case string:
			if len(t) >= 8 {
				out = append(out, t)
			}
		case []any:
			for _, e := range t {
				walk(e)
			}
		case map[string]any:
			for _, e := range t {
				walk(e)
			}
		}
	}
	walk(v)
	return out
}
