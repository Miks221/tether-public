package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"github.com/Miks221/tether-public/internal/acctlock"
	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/cursor/launch"
	"github.com/Miks221/tether-public/internal/cursoracct"
	"github.com/Miks221/tether-public/internal/plugin"
	"github.com/Miks221/tether-public/internal/protocol"
)

func (n *Node) registerPlugins() error {
	info, apply, add := n.pluginInfo, n.pluginApply, n.pluginAdd
	if info == nil {
		info = n.cursorInfo
	}
	if apply == nil {
		apply = n.cursorApply
	}
	if add == nil {
		add = n.pluginAccountAdd
	}
	// OnReady publishes the manager before its service loops can call us.
	// Do not assign it again after Open: startup rebuilds may be in flight.
	_, err := plugin.Open(plugin.Options{
		Node: n.cfg, HostVersion: n.version, Log: n.log, Now: n.now,
		SyncAfter: n.pluginSync, IdleAfter: n.pluginIdle, BackoffMin: n.pluginBackoff,
		Info: info, Apply: apply, Add: add,
		PatchBridge:   n.cfg.Cursor.PatchBridge,
		OnReady:       func(m *plugin.Manager) { n.plugins = m },
		Rebuild:       n.rebuildFromPlugin,
		PatchView:     n.readPatchView,
		FeatureStates: n.pluginFeatureStates,
		OnEvent:       func(kind string, data any) { n.EmitData(kind, "", data) },
		OnActions: func(added, removed []string) {
			for _, a := range removed {
				capability.UnregisterDynamic(capability.Action(a))
			}
			for _, a := range added {
				if err := capability.RegisterDynamic(capability.Action(a)); err != nil {
					n.log.Warn("plugin action not registered", "action", a)
				}
			}
		},
	})
	if err != nil {
		return err
	}
	n.Handle(string(capability.PluginList), n.pluginList)
	n.Handle(string(capability.PluginJob), n.pluginJob)
	n.HandleLocal("plugin.install", n.pluginInstall)
	n.HandleLocal("plugin.remove", n.pluginRemove)
	n.HandleLocal("plugin.enable", n.pluginEnable)
	n.HandleLocal("plugin.disable", n.pluginDisable)
	n.HandleLocal("plugin.status", n.pluginStatus)
	n.HandleLocal("plugin.unit", n.pluginUnit)
	return nil
}

func (n *Node) pluginCaller(c Caller) plugin.Caller {
	return plugin.Caller{
		Remote: c.Remote, Device: c.Device,
		Granted: func(action string) bool {
			if !c.Remote {
				return true
			}
			d := n.rem.roster.Get(c.Device)
			return d != nil && d.Has(capability.Action(action))
		},
	}
}

func (n *Node) pluginList(_ context.Context, c Caller, args json.RawMessage) (any, error) {
	if err := noPluginArgs(args, "plugin.list"); err != nil {
		return nil, err
	}
	return n.plugins.List(n.pluginCaller(c))
}

func (n *Node) pluginJob(_ context.Context, c Caller, args json.RawMessage) (any, error) {
	var a struct {
		Job string `json:"job"`
	}
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil || a.Job == "" {
		return nil, protocol.NewError(protocol.CodeBadRequest, "plugin.job takes {job}")
	}
	return n.plugins.Job(n.pluginCaller(c), a.Job)
}

func (n *Node) pluginInstall(_ context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		Dir string `json:"dir"`
	}
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil || a.Dir == "" {
		return nil, protocol.NewError(protocol.CodeBadRequest, "plugin.install takes {dir}")
	}
	return n.plugins.Install(a.Dir)
}

func (n *Node) pluginRemove(_ context.Context, _ Caller, args json.RawMessage) (any, error) {
	id, err := pluginIDArg(args, "plugin.remove")
	if err != nil {
		return nil, err
	}
	if err := n.plugins.Remove(id); err != nil {
		return nil, err
	}
	return map[string]any{"id": id, "removed": true}, nil
}

func (n *Node) pluginEnable(_ context.Context, _ Caller, args json.RawMessage) (any, error) {
	id, err := pluginIDArg(args, "plugin.enable")
	if err != nil {
		return nil, err
	}
	if err := n.plugins.Enable(id); err != nil {
		return nil, err
	}
	return n.plugins.Status(id)
}

func (n *Node) pluginDisable(_ context.Context, _ Caller, args json.RawMessage) (any, error) {
	id, err := pluginIDArg(args, "plugin.disable")
	if err != nil {
		return nil, err
	}
	if err := n.plugins.Disable(id); err != nil {
		return nil, err
	}
	return n.plugins.Status(id)
}

func (n *Node) pluginStatus(_ context.Context, _ Caller, args json.RawMessage) (any, error) {
	id, err := pluginIDArg(args, "plugin.status")
	if err != nil {
		return nil, err
	}
	return n.plugins.Status(id)
}

func (n *Node) pluginUnit(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		ID      string `json:"id"`
		Unit    string `json:"unit"`
		Enabled bool   `json:"enabled"`
	}
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil || a.ID == "" || a.Unit == "" {
		return nil, protocol.NewError(protocol.CodeBadRequest, "plugin.unit takes {id, unit, enabled}")
	}
	return n.plugins.PatchSet(ctx, a.ID, a.Unit, a.Enabled)
}

func pluginIDArg(args json.RawMessage, action string) (string, error) {
	var a struct {
		ID string `json:"id"`
	}
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil || a.ID == "" {
		return "", protocol.NewError(protocol.CodeBadRequest, "%s takes {id}", action)
	}
	return a.ID, nil
}

func noPluginArgs(args json.RawMessage, action string) error {
	if len(args) == 0 || string(args) == "null" || string(args) == "{}" {
		return nil
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(args, &obj) != nil || len(obj) != 0 {
		return protocol.NewError(protocol.CodeBadRequest, "%s takes no arguments", action)
	}
	return nil
}

// cursorInfo is the host's cursor.info. It reads the install and the desktop
// sign-in and returns no token. A test that sets Options.PluginInfo never
// reaches this.
func (n *Node) cursorInfo(ctx context.Context) (plugin.CursorInfo, error) {
	exe := launch.Resolve(n.cfg.Cursor.Executable)
	n.mu.Lock()
	cur := n.cur
	n.mu.Unlock()
	_, running, _ := cur.Find()
	dbPath := n.cfg.Cursor.StateDB
	if dbPath == "" {
		dbPath = db.DefaultPath()
	}
	info := plugin.CursorInfo{
		InstallDir: launch.AppDir(exe), Version: cur.Version(), Running: running, StateDB: dbPath,
	}
	if n.historyHeld() {
		return info, nil // the hold keeps state.vscdb untouched: no account
	}
	sess, err := cursorLoginDesktop(n.cfg.Cursor.Version, dbPath, cur, nil).Read(ctx)
	if err == nil {
		sub := sess.Subject()
		if sub != "" || sess.Email != "" {
			info.Account = &plugin.CursorAccount{Sub: sub, Email: sess.Email}
		}
	}
	return info, nil
}

// cursorApply switches Cursor through the existing desktop and CLI code.
// Tokens stay in the session value; errors from that code do not contain them,
// and the plugin host scrubs them again before logging.
func (n *Node) cursorApply(ctx context.Context, req plugin.SessionRequest) ([]plugin.TargetResult, error) {
	sess := cursoracct.Session{AccessToken: req.AccessToken, RefreshToken: req.RefreshToken, Email: req.Email}
	if err := sess.Check(); err != nil {
		return nil, err
	}
	if err := n.cursorHeldError(); err != nil {
		return nil, err
	}
	if !holdAccountAt(acctlock.Path(n.cfg.Paths.State)) {
		return nil, errors.New("another account switch is running on this computer")
	}
	defer releaseAccount()
	targets := req.Targets
	if len(targets) == 0 {
		targets = []string{"desktop"}
	}
	n.mu.Lock()
	cur := n.cur
	n.mu.Unlock()
	dbPath := n.cfg.Cursor.StateDB
	if dbPath == "" {
		dbPath = db.DefaultPath()
	}
	var out []plugin.TargetResult
	for _, t := range targets {
		switch t {
		case "desktop":
			desktop := cursorLoginDesktop(n.cfg.Cursor.Version, dbPath, cur, cursorPluginLaunch{cur})
			desktop.Changed = n.invalidateCursorUsage
			method, err := desktop.Switch(ctx, sess, false)
			row := plugin.TargetResult{Target: t, Action: "written", Method: method}
			if err != nil {
				row.Action, row.Reason = "error", err.Error()
			}
			out = append(out, row)
		case "cli":
			err := cursoracct.DefaultCLI().Write(ctx, sess)
			row := plugin.TargetResult{Target: t, Action: "written"}
			if err != nil {
				row.Action, row.Reason = "error", err.Error()
			}
			out = append(out, row)
		default:
			return nil, errors.New("targets are desktop and cli")
		}
	}
	return out, nil
}

// cursorPluginLaunch is the slice of the node's Cursor control a desktop
// switch needs. Restart is not offered to a plugin.
type cursorPluginLaunch struct{ c Cursor }

func (a cursorPluginLaunch) Find() (bool, error) {
	_, ok, err := a.c.Find()
	return ok, err
}

func (a cursorPluginLaunch) OpenURL(ctx context.Context, u string) error {
	return a.c.OpenURL(ctx, u)
}

func (a cursorPluginLaunch) RestartWith(context.Context, func() error) error {
	return errors.New("plugin session apply does not restart Cursor")
}
