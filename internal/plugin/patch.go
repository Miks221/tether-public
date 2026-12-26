package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/protocol"
)

// ContributingUnits is the unit set a rebuild should apply: enabled flags of
// plugins that are allowed to run. Order is plugin id, then unit id.
func (m *Manager) ContributingUnits() []adapters.Unit {
	return m.PatchPlan().Units
}

// PatchPlan snapshots both contribution types in manager -> instance lock
// order. No filesystem, RPC or installer work while holding the locks.
func (m *Manager) PatchPlan() PatchPlan {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.patchPlanLocked()
}

func (m *Manager) patchPlanLocked() PatchPlan {
	var plan PatchPlan
	for _, rt := range m.rts {
		rt.mu.Lock()
		ok := rt.rec.Enabled && rt.mf.ID != "" && rt.mf.Mode == modeService && rt.mf.hasPerm(permPatch) &&
			rt.status != statusTampered && rt.status != statusCrashed && rt.status != statusBroken && rt.status != statusDisabled
		if ok {
			mf := rt.mf
			if !m.opt.PatchBridge || rt.status != statusRunning || rt.proc == nil || !rt.proc.alive() {
				mf.Requires = Requirements{}
			}
			plan.add(mf, rt.rec.Units, rt.rec.Permissions)
		}
		rt.mu.Unlock()
	}
	return plan.sorted()
}

func cloneFlags(in map[string]bool) map[string]bool {
	out := make(map[string]bool, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func (plan PatchPlan) signature() string {
	var b strings.Builder
	for _, name := range plan.Features {
		b.WriteString("feature:" + name + "\n")
	}
	for _, u := range plan.Units {
		b.WriteString(u.Plugin)
		b.WriteByte('/')
		b.WriteString(u.ID)
		b.WriteByte('\n')
	}
	return b.String()
}

// EnterPatch marks a rebuild the node started itself, so a plugin state
// change during it does not start a second one.
func (m *Manager) EnterPatch() {
	m.mu.Lock()
	m.rebuilding = true
	m.mu.Unlock()
}

// LeavePatch clears that mark.
func (m *Manager) LeavePatch() {
	m.mu.Lock()
	m.rebuilding = false
	dirty := m.patchDirty
	m.mu.Unlock()
	if dirty && m.ctx.Err() == nil {
		go m.syncPatch(m.ctx)
	}
}

// TakeDirty reports whether a plugin's contribution changed during the
// rebuild and clears the mark.
func (m *Manager) TakeDirty() bool {
	m.mu.Lock()
	d := m.patchDirty
	m.patchDirty = false
	m.mu.Unlock()
	return d
}

// NotePatched records the snapshot actually used by Guard. Comparing with
// the live plan here also catches A -> B -> A during a write of B.
func (m *Manager) NotePatched(plan PatchPlan) {
	m.mu.Lock()
	m.patchSig = plan.signature()
	m.patchDirty = m.patchPlanLocked().signature() != m.patchSig
	m.mu.Unlock()
}

// syncPatch rebuilds when the set of contributing units changed. A rebuild
// already in progress is told to run once more instead of starting another.
func (m *Manager) syncPatch(ctx context.Context) error {
	if m.opt.Rebuild == nil {
		m.NotePatched(m.PatchPlan())
		return nil
	}
	m.mu.Lock()
	sig := m.patchPlanLocked().signature()
	if m.rebuilding {
		m.patchDirty = true
		m.mu.Unlock()
		return nil
	}
	if sig == m.patchSig && !m.patchDirty {
		m.mu.Unlock()
		return nil
	}
	m.rebuilding = true
	m.patchDirty = false
	m.mu.Unlock()

	err := m.opt.Rebuild(ctx)
	if err == nil && m.TakeDirty() {
		err = m.opt.Rebuild(ctx)
	}
	if err != nil {
		m.mu.Lock()
		// The install has been rolled back. Do not retry a failing
		// transaction in the background before PatchSet restores its flag.
		m.patchDirty = false
		m.rebuilding = false
		m.mu.Unlock()
		m.log.Warn("plugin patch rebuild", "err", cleanText(err.Error(), 200))
	} else {
		m.LeavePatch()
	}
	return err
}

// PatchSet enables or disables one of this plugin's units and rebuilds.
// Refusals come back in Reason with the flag left unchanged.
func (m *Manager) PatchSet(ctx context.Context, pluginID, unit string, enabled bool) (PatchSetResult, error) {
	res := PatchSetResult{Unit: unit, Needs: ""}
	if !idPattern.MatchString(pluginID) {
		return res, protocol.NewError(protocol.CodeBadRequest, "no such plugin")
	}
	m.mu.Lock()
	busy := m.rebuilding
	m.mu.Unlock()
	if busy {
		res.Reason = "rebuild in progress"
		return res, nil
	}
	rt := m.runtime(pluginID)
	if rt == nil {
		return res, protocol.NewError(protocol.CodeBadRequest, "no such plugin")
	}
	rt.mu.Lock()
	var found *PatchUnit
	for i := range rt.mf.PatchUnits {
		if rt.mf.PatchUnits[i].ID == unit {
			found = &rt.mf.PatchUnits[i]
			break
		}
	}
	if found == nil {
		rt.mu.Unlock()
		return res, protocol.NewError(protocol.CodeBadRequest, "no such patch unit")
	}
	needs := found.Needs
	files := append([]string{}, found.Files...)
	prev := rt.rec.Units[unit]
	rt.mu.Unlock()
	res.Enabled = prev
	res.Applied = m.unitApplied(pluginID, unit)

	if !m.opt.PatchBridge {
		res.Reason = "patch_bridge is off"
		return res, nil
	}
	view := m.patchView()
	if view.Status == "cursor-updated" {
		res.Reason = "cursor-updated"
		return res, nil
	}
	if !view.BridgeApplied {
		res.Reason = "bridge patch not applied"
		return res, nil
	}
	if enabled {
		if err := m.overlap(pluginID, files); err != nil {
			res.Reason = err.Error()
			return res, nil
		}
	}
	if prev == enabled {
		return res, nil
	}
	if err := m.setUnitFlag(pluginID, unit, enabled); err != nil {
		return res, err
	}
	before := res.Applied
	if err := m.syncPatch(ctx); err != nil {
		_ = m.setUnitFlag(pluginID, unit, prev)
		res.Enabled = prev
		res.Applied = m.unitApplied(pluginID, unit)
		res.Reason = patchReason(err)
		return res, nil
	}
	res.Enabled = enabled
	res.Applied = m.unitApplied(pluginID, unit)
	if res.Applied != before {
		res.Needs = needs
	}
	m.emitChanged(pluginID)
	return res, nil
}

// PatchStatus reports this plugin's units.
func (m *Manager) PatchStatus(pluginID string) (PatchStatus, error) {
	if !idPattern.MatchString(pluginID) || m.runtime(pluginID) == nil {
		return PatchStatus{}, protocol.NewError(protocol.CodeBadRequest, "no such plugin")
	}
	view := m.patchView()
	units := m.unitInfos(pluginID)
	if units == nil {
		units = []UnitInfo{}
	}
	return PatchStatus{
		CursorVersion: view.CursorVersion,
		Applied:       view.BridgeApplied && view.Status != "cursor-updated",
		Units:         units,
	}, nil
}

func (m *Manager) patchView() PatchView {
	if m.opt.PatchView == nil {
		return PatchView{}
	}
	return m.opt.PatchView()
}

func (m *Manager) unitApplied(pluginID, unit string) bool {
	id := pluginID + "/" + unit
	for _, a := range m.patchView().Applied {
		if a == id {
			return true
		}
	}
	return false
}

func (m *Manager) overlap(pluginID string, files []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, rt := range m.rts {
		if id == pluginID {
			continue
		}
		rt.mu.Lock()
		for _, u := range rt.mf.PatchUnits {
			if !rt.rec.Units[u.ID] {
				continue
			}
			for _, f := range u.Files {
				for _, want := range files {
					if f == want {
						rt.mu.Unlock()
						return fmt.Errorf("file %s is also patched by %s/%s", f, id, u.ID)
					}
				}
			}
		}
		rt.mu.Unlock()
	}
	return nil
}

func (m *Manager) setUnitFlag(id, unit string, enabled bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	rt := m.rts[id]
	if rt == nil {
		return protocol.NewError(protocol.CodeBadRequest, "no such plugin")
	}
	rt.mu.Lock()
	if rt.rec.Units == nil {
		rt.rec.Units = map[string]bool{}
	} else {
		rt.rec.Units = cloneFlags(rt.rec.Units)
	}
	rt.rec.Units[unit] = enabled
	rt.mu.Unlock()
	if err := m.saveLocked(); err != nil {
		return protocol.NewError(protocol.CodeUnavailable, "plugins.json was not updated")
	}
	return nil
}

func (m *Manager) unitInfos(id string) []UnitInfo {
	rt := m.runtime(id)
	if rt == nil {
		return nil
	}
	rt.mu.Lock()
	mf := rt.mf
	flags := cloneFlags(rt.rec.Units)
	status := rt.status
	pluginID := rt.rec.ID
	rt.mu.Unlock()
	view := m.patchView()
	applied := map[string]bool{}
	for _, a := range view.Applied {
		applied[a] = true
	}
	units := append([]PatchUnit{}, mf.PatchUnits...)
	if len(units) == 0 {
		for unit := range flags {
			units = append(units, PatchUnit{ID: unit})
		}
		sort.Slice(units, func(i, j int) bool { return units[i].ID < units[j].ID })
	}
	out := make([]UnitInfo, 0, len(units))
	for _, u := range units {
		info := UnitInfo{
			Unit: u.ID, Enabled: flags[u.ID], Needs: u.Needs,
			Applied: applied[pluginID+"/"+u.ID],
		}
		info.Reason = unitReason(status, view.Status, info.Enabled, info.Applied)
		out = append(out, info)
	}
	return out
}

func unitReason(status, cursorStatus string, enabled, applied bool) string {
	if !enabled {
		return ""
	}
	if cursorStatus == "cursor-updated" {
		return "cursor-updated"
	}
	switch status {
	case statusDisabled:
		return "plugin disabled"
	case statusTampered:
		return "plugin tampered"
	case statusCrashed:
		return "plugin crashed"
	case statusBroken:
		return "plugin broken"
	}
	if !applied {
		return "not applied"
	}
	return ""
}

func patchReason(err error) string {
	s := strings.TrimPrefix(err.Error(), "cursor adapter: ")
	switch {
	case strings.Contains(s, "cursor-updated"):
		return "cursor-updated"
	case strings.Contains(s, "not deterministic"):
		return "transform is not deterministic"
	case strings.Contains(s, "bridge patch not applied"):
		return "bridge patch not applied"
	}
	return cleanText(s, 200)
}

// TransformUnit asks a running plugin to rewrite one unit. The caller bounds
// ctx; this does not add a second timeout.
func (m *Manager) TransformUnit(ctx context.Context, pluginID, unit string, files []adapters.TransformFile) error {
	p, err := m.boot(pluginID)
	if err != nil {
		return err
	}
	_, err = p.call(ctx, "patch.transform", map[string]any{"unit": unit, "files": files})
	return err
}

// LoadEligible reads plugins.json for an offline cursor patch apply. A
// crashed process still contributes when the tree hash matches; the node
// path is the one that can see a crash loop.
func LoadEligible(cfg config.Node) ([]adapters.Unit, error) {
	plan, err := LoadPatchPlan(cfg)
	return plan.Units, err
}

// LoadPatchPlan is the CLI equivalent of Manager.PatchPlan. An offline
// owner-initiated apply uses enabled, tree-verified install records.
func LoadPatchPlan(cfg config.Node) (PatchPlan, error) {
	idx, err := readIndex(cfg.PluginsIndexPath())
	if missingIndex(err) {
		return PatchPlan{}, nil
	}
	if err != nil {
		return PatchPlan{}, err
	}
	var plan PatchPlan
	for _, rec := range idx.Plugins {
		if !rec.Enabled {
			continue
		}
		dir := filepath.Join(cfg.PluginsDir(), rec.ID)
		sum, err := TreeHash(dir)
		if err != nil || sum != rec.Hash {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, "plugin.toml"))
		if err != nil {
			return PatchPlan{}, err
		}
		mf, err := Parse(raw)
		if err != nil || mf.ID != rec.ID || mf.Mode != modeService || !mf.hasPerm(permPatch) {
			continue
		}
		if _, err := mf.ExecFile(dir); err != nil {
			return PatchPlan{}, fmt.Errorf("plugin %s: %w", rec.ID, err)
		}
		if !cfg.Cursor.PatchBridge {
			mf.Requires = Requirements{}
		}
		plan.add(mf, rec.Units, rec.Permissions)
	}
	return plan.sorted(), nil
}

// TransformOffline runs one patch.transform in a short-lived plugin process.
// cursor patch apply uses it when it is not inside the node.
func TransformOffline(ctx context.Context, cfg config.Node, pluginID, unit string, files []adapters.TransformFile) error {
	dir := filepath.Join(cfg.PluginsDir(), pluginID)
	raw, err := os.ReadFile(filepath.Join(dir, "plugin.toml"))
	if err != nil {
		return err
	}
	mf, err := Parse(raw)
	if err != nil {
		return err
	}
	exe, err := mf.ExecFile(dir)
	if err != nil {
		return err
	}
	log := slog.New(slog.NewJSONHandler(io.Discard, nil))
	m := &Manager{
		opt: Options{Node: cfg, HostVersion: "cli", Log: log}, log: log, rebuilding: true,
		rts: map[string]*instance{}, jobs: map[string]*job{},
	}
	m.ctx, m.cancel = context.WithCancel(ctx)
	defer m.cancel()
	proc, err := m.startProcess(pluginID, exe, dir, mf.Permissions)
	if err != nil {
		return err
	}
	defer proc.stop()
	hctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	rawHello, err := proc.call(hctx, "initialize", map[string]any{
		"protocol": 1, "plugin": pluginID, "os": runtime.GOOS,
		"host_version": "cli", "permissions": append([]string{}, mf.Permissions...),
		"state_dir": cfg.PluginStateDir(pluginID),
	})
	cancel()
	if err != nil {
		return err
	}
	var hello struct {
		Protocol int      `json:"protocol"`
		Actions  []string `json:"actions"`
	}
	if json.Unmarshal(rawHello, &hello) != nil || hello.Protocol != 1 || !sameSet(hello.Actions, actionNames(mf)) {
		return errors.New("plugin handshake failed")
	}
	_, err = proc.call(ctx, "patch.transform", map[string]any{"unit": unit, "files": files})
	return err
}
