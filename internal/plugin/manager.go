package plugin

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/protocol"
)

var jobIDPat = regexp.MustCompile(`^job_[0-9a-f]{16}$`)

// Manager installs plugins, supervises their processes and runs their actions.
type Manager struct {
	opt        Options
	log        *slog.Logger
	ctx        context.Context
	cancel     context.CancelFunc
	pluginsDir string
	indexPath  string

	mu         sync.Mutex
	rts        map[string]*instance
	jobs       map[string]*job
	registered map[string]bool
	closeOnce  sync.Once
	rebuilding bool
	patchDirty bool
	patchSig   string
	activities activityBus
}

// instance is one installed plugin. startMu is taken only around boot, and
// never while mu or instance.mu is already held. instance.mu is never held
// while waiting for a process to exit.
type instance struct {
	mu       sync.Mutex
	startMu  sync.Mutex
	rec      record
	mf       Manifest
	dir      string
	status   string
	reason   string
	gen      int
	loop     bool
	inflight int
	proc     *process
	started  time.Time
	sem      chan struct{}
	idle     *time.Timer
}

// Open reads plugins.json. A missing file is an empty installation. A file
// that does not parse is an error, so a node does not start on a broken
// trust record. A plugin whose tree no longer matches its hash is marked
// tampered and is not started.
func Open(opt Options) (*Manager, error) {
	if opt.Log == nil {
		opt.Log = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	if opt.HostVersion == "" {
		opt.HostVersion = "dev"
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{
		opt: opt, log: opt.Log, ctx: ctx, cancel: cancel,
		pluginsDir: opt.Node.PluginsDir(), indexPath: opt.Node.PluginsIndexPath(),
		rts: map[string]*instance{}, jobs: map[string]*job{}, registered: map[string]bool{},
	}
	idx, err := readIndex(m.indexPath)
	if missingIndex(err) {
		idx = indexFile{}
	} else if err != nil {
		cancel()
		return nil, err
	}
	for _, rec := range idx.Plugins {
		dir := filepath.Join(m.pluginsDir, rec.ID)
		mf, status, reason := inspect(dir, rec)
		rt := newRuntime(mf, rec, dir)
		rt.status = status
		rt.reason = reason
		m.rts[rec.ID] = rt
	}
	if m.opt.OnReady != nil {
		m.opt.OnReady(m)
	}
	m.syncActions()
	for id := range m.rts {
		m.ensureLoop(id)
	}
	_ = m.syncPatch(m.ctx)
	return m, nil
}

func newRuntime(mf Manifest, rec record, dir string) *instance {
	if rec.Permissions == nil {
		rec.Permissions = []string{}
	}
	return &instance{rec: rec, mf: mf, dir: dir, status: statusStopped, sem: make(chan struct{}, concLimit)}
}

func inspect(dir string, rec record) (Manifest, string, string) {
	sum, err := TreeHash(dir)
	if err != nil || sum != rec.Hash {
		return Manifest{}, statusTampered, "tree hash does not match the installed plugin"
	}
	raw, err := os.ReadFile(filepath.Join(dir, "plugin.toml"))
	if err != nil {
		return Manifest{}, statusBroken, "manifest cannot be read"
	}
	mf, err := Parse(raw)
	if err != nil || mf.ID != rec.ID {
		return Manifest{}, statusBroken, "manifest does not match the installation"
	}
	if !rec.Enabled {
		return mf, statusDisabled, ""
	}
	return mf, statusStopped, ""
}

// RegisterEnabled adds the grantable actions of every enabled, untampered
// plugin to the process-wide dynamic table. The CLI calls it so
// `tether capabilities` and `tether devices grant` see the same names the
// node does. Spend actions are skipped.
func RegisterEnabled(cfgNode interface {
	PluginsDir() string
	PluginsIndexPath() string
}) error {
	idx, err := readIndex(cfgNode.PluginsIndexPath())
	if missingIndex(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, rec := range idx.Plugins {
		if !rec.Enabled {
			continue
		}
		dir := filepath.Join(cfgNode.PluginsDir(), rec.ID)
		sum, err := TreeHash(dir)
		if err != nil || sum != rec.Hash {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, "plugin.toml"))
		if err != nil {
			continue
		}
		mf, err := Parse(raw)
		if err != nil || mf.ID != rec.ID {
			continue
		}
		for _, name := range mf.Grantable() {
			if err := capability.RegisterDynamic(capability.Action(name)); err != nil {
				return err
			}
		}
	}
	return nil
}

// Refresh re-checks every tree hash and updates the dynamic action table.
func (m *Manager) Refresh() { m.reconcile() }

// Close stops every plugin process and unregisters its actions.
func (m *Manager) Close() {
	m.closeOnce.Do(func() {
		m.cancel()
		m.mu.Lock()
		var procs []*process
		for _, rt := range m.rts {
			rt.mu.Lock()
			rt.gen++
			if rt.idle != nil {
				rt.idle.Stop()
				rt.idle = nil
			}
			if rt.proc != nil {
				procs = append(procs, rt.proc)
				rt.proc = nil
			}
			rt.mu.Unlock()
		}
		removed := make([]string, 0, len(m.registered))
		for a := range m.registered {
			removed = append(removed, a)
		}
		m.registered = map[string]bool{}
		m.mu.Unlock()
		sort.Strings(removed)
		if len(removed) > 0 && m.opt.OnActions != nil {
			m.opt.OnActions(nil, removed)
		}
		for _, p := range procs {
			p.stop()
		}
	})
}

func (m *Manager) now() time.Time { return m.opt.now() }

func (m *Manager) runtime(id string) *instance {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.rts[id]
}

// List returns installed plugins. A remote caller does not see disabled
// plugins or spend actions. Granted is true for every action of a local caller.
func (m *Manager) List(c Caller) (any, error) {
	m.reconcile()
	m.mu.Lock()
	ids := make([]string, 0, len(m.rts))
	for id := range m.rts {
		ids = append(ids, id)
	}
	m.mu.Unlock()
	sort.Strings(ids)
	out := ListResult{Plugins: []Summary{}}
	for _, id := range ids {
		if s, ok := m.summary(id, c, false); ok {
			out.Plugins = append(out.Plugins, s)
		}
	}
	return out, nil
}

// Status returns one plugin, including its hash. It is a local admin op.
func (m *Manager) Status(id string) (any, error) {
	if !idPattern.MatchString(id) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "no such plugin")
	}
	m.reconcileOne(id)
	s, ok := m.summary(id, Caller{}, true)
	if !ok {
		return nil, protocol.NewError(protocol.CodeBadRequest, "no such plugin")
	}
	return s, nil
}

func (m *Manager) summary(id string, c Caller, full bool) (Summary, bool) {
	rt := m.runtime(id)
	if rt == nil {
		return Summary{}, false
	}
	rt.mu.Lock()
	if c.Remote && !rt.rec.Enabled {
		rt.mu.Unlock()
		return Summary{}, false
	}
	name := rt.mf.Name
	if name == "" {
		name = rt.rec.ID
	}
	mode := rt.mf.Mode
	if mode == "" {
		mode = modeOnDemand
	}
	s := Summary{
		ID: id, Name: name, Version: rt.rec.Version, Mode: mode,
		Enabled: rt.rec.Enabled, Status: rt.status, Reason: rt.reason,
		Permissions: append([]string{}, rt.rec.Permissions...),
		Actions:     []ActionInfo{},
	}
	if s.Permissions == nil {
		s.Permissions = []string{}
	}
	if full || rt.rec.Hash != "" {
		s.Hash = rt.rec.Hash
		s.InstalledAt = rt.rec.InstalledAt
	}
	for _, a := range rt.mf.Actions {
		if c.Remote && a.Risk == riskSpend {
			continue
		}
		info := ActionInfo{
			Name: a.Name, Title: a.Title, Risk: a.Risk,
			Timeout: a.Timeout.String(), Granted: !c.Remote,
		}
		if c.Remote && c.Granted != nil {
			info.Granted = c.Granted("plugin." + id + "." + a.Name)
		}
		for _, p := range a.Params {
			info.Params = append(info.Params, ParamInfo{
				Name: p.Name, Type: p.Type, Required: p.Required,
				Pattern: p.Pattern, Values: append([]string{}, p.Values...),
			})
		}
		s.Actions = append(s.Actions, info)
	}
	// Units carry no file contents. The phone's tools page shows them, and
	// plugin.changed already names them to every subscriber, so a remote
	// list includes them too. full still adds the hash for the local status.
	// A plugin with no units does not ask the patch view, so a list does not
	// read the Cursor install just to learn that.
	hasUnits := len(rt.mf.PatchUnits) > 0 || len(rt.rec.Units) > 0
	mf, running := rt.mf, rt.rec.Enabled && rt.status == statusRunning && rt.proc != nil && rt.proc.alive()
	rt.mu.Unlock()
	s.Capabilities = m.capabilityInfo(mf, s.Permissions, running)
	if hasUnits {
		if units := m.unitInfos(id); len(units) > 0 {
			s.Units = units
		}
	}
	return s, true
}

// Install copies dir into the plugin directory and records its tree hash.
// Replacing the same id is an upgrade. A directory that is already occupied
// by something else is refused. The copy refuses symlinks and trees over 64 MiB.
func (m *Manager) Install(dir string) (any, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, protocol.NewError(protocol.CodeBadRequest, "plugin directory: %v", err)
	}
	mf, err := LoadManifest(abs)
	if err != nil {
		return nil, protocol.NewError(protocol.CodeBadRequest, "%s", err.Error())
	}
	dest := filepath.Join(m.pluginsDir, mf.ID)
	if nested(abs, dest) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "refusing to copy a plugin onto itself")
	}
	m.mu.Lock()
	_, exists := m.rts[mf.ID]
	m.mu.Unlock()
	if !exists {
		if _, err := os.Lstat(dest); err == nil {
			return nil, protocol.NewError(protocol.CodeBadRequest, "plugin %s already has a directory that is not installed", mf.ID)
		}
	} else {
		m.stopRuntime(mf.ID)
	}
	if err := os.MkdirAll(m.pluginsDir, 0o700); err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "plugin directory: %v", err)
	}
	tmp := dest + ".installing"
	_ = os.RemoveAll(tmp)
	if err := copyTree(abs, tmp); err != nil {
		_ = os.RemoveAll(tmp)
		return nil, protocol.NewError(protocol.CodeBadRequest, "%s", err.Error())
	}
	if _, err := mf.ExecFile(tmp); err != nil {
		_ = os.RemoveAll(tmp)
		return nil, protocol.NewError(protocol.CodeBadRequest, "%s", err.Error())
	}
	sum, err := TreeHash(tmp)
	if err != nil {
		_ = os.RemoveAll(tmp)
		return nil, protocol.NewError(protocol.CodeBadRequest, "%s", err.Error())
	}
	_ = os.RemoveAll(dest)
	if err := os.Rename(tmp, dest); err != nil {
		_ = os.RemoveAll(tmp)
		return nil, protocol.NewError(protocol.CodeUnavailable, "plugin %s could not be installed", mf.ID)
	}
	rec := record{
		ID: mf.ID, Version: mf.Version, Hash: sum, Enabled: true,
		Permissions: sortedCopy(mf.Permissions), InstalledAt: m.now().UTC(),
	}
	m.mu.Lock()
	rt := m.rts[mf.ID]
	if rt == nil {
		rt = newRuntime(mf, rec, dest)
		rt.status = statusStopped
		m.rts[mf.ID] = rt
	} else {
		rt.mu.Lock()
		rt.rec = rec
		rt.mf = mf
		rt.dir = dest
		rt.status = statusStopped
		rt.reason = ""
		rt.gen++
		rt.mu.Unlock()
	}
	err = m.saveLocked()
	m.mu.Unlock()
	if err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "plugins.json was not updated")
	}
	m.syncActions()
	m.ensureLoop(mf.ID)
	_ = m.syncPatch(m.ctx)
	m.emitChanged(mf.ID)
	s, _ := m.summary(mf.ID, Caller{}, true)
	m.log.Info("plugin installed", "plugin", mf.ID, "version", mf.Version)
	return s, nil
}

// Remove deletes an installed plugin and its dynamic actions. Grants already
// written in devices.json are left for the owner to remove.
func (m *Manager) Remove(id string) error {
	if m.runtime(id) == nil {
		return protocol.NewError(protocol.CodeBadRequest, "no such plugin")
	}
	m.stopRuntime(id)
	_ = os.RemoveAll(filepath.Join(m.pluginsDir, id))
	m.mu.Lock()
	delete(m.rts, id)
	err := m.saveLocked()
	m.mu.Unlock()
	if err != nil {
		return protocol.NewError(protocol.CodeUnavailable, "plugins.json was not updated")
	}
	m.syncActions()
	if err := m.syncPatch(m.ctx); err != nil {
		m.log.Warn("plugin patch rebuild", "plugin", id, "err", cleanText(err.Error(), 200))
	}
	m.opt.event(EventChanged, map[string]any{"plugin": id, "status": "removed", "enabled": false})
	m.log.Info("plugin removed", "plugin", id)
	return nil
}

// Enable turns a plugin back on. It clears a crash loop and a broken
// handshake so the process is tried again. It does not clear tamper: the
// tree still has to match the recorded hash.
func (m *Manager) Enable(id string) error {
	rt := m.runtime(id)
	if rt == nil {
		return protocol.NewError(protocol.CodeBadRequest, "no such plugin")
	}
	m.mu.Lock()
	rt.mu.Lock()
	rt.rec.Enabled = true
	if rt.status == statusCrashed || rt.status == statusBroken || rt.status == statusDisabled {
		rt.status = statusStopped
		rt.reason = ""
	}
	rt.gen++
	rt.loop = false
	rt.mu.Unlock()
	err := m.saveLocked()
	m.mu.Unlock()
	if err != nil {
		return protocol.NewError(protocol.CodeUnavailable, "plugins.json was not updated")
	}
	m.reconcileOne(id)
	m.syncActions()
	m.ensureLoop(id)
	if err := m.syncPatch(m.ctx); err != nil {
		return err
	}
	m.emitChanged(id)
	m.log.Info("plugin enabled", "plugin", id)
	return nil
}

// Disable stops a plugin and drops its dynamic actions. The install stays.
func (m *Manager) Disable(id string) error {
	rt := m.runtime(id)
	if rt == nil {
		return protocol.NewError(protocol.CodeBadRequest, "no such plugin")
	}
	m.mu.Lock()
	rt.mu.Lock()
	rt.rec.Enabled = false
	rt.status = statusDisabled
	rt.reason = ""
	rt.gen++
	rt.loop = false
	p := rt.proc
	rt.proc = nil
	if rt.idle != nil {
		rt.idle.Stop()
		rt.idle = nil
	}
	rt.mu.Unlock()
	err := m.saveLocked()
	m.mu.Unlock()
	if p != nil {
		p.stop()
	}
	if err != nil {
		return protocol.NewError(protocol.CodeUnavailable, "plugins.json was not updated")
	}
	m.syncActions()
	if err := m.syncPatch(m.ctx); err != nil {
		return err
	}
	m.emitChanged(id)
	m.log.Info("plugin disabled", "plugin", id)
	return nil
}

// Invoke runs plugin.<id>.<action>. A remote spend action is an unknown
// action and does not start the process. A remote caller without the grant
// is refused before the process starts.
func (m *Manager) Invoke(ctx context.Context, c Caller, action string, args json.RawMessage) (any, error) {
	id, name, ok := splitAction(action)
	if !ok {
		return nil, unknownAction(action)
	}
	m.reconcileOne(id)
	rt := m.runtime(id)
	if rt == nil {
		return nil, unknownAction(action)
	}
	rt.mu.Lock()
	act := rt.mf.action(name)
	status, enabled := rt.status, rt.rec.Enabled
	var timeout time.Duration
	risk := ""
	if act != nil {
		timeout = act.Timeout
		risk = act.Risk
		act = cloneAction(act)
	}
	rt.mu.Unlock()
	if act == nil {
		return nil, unknownAction(action)
	}
	if c.Remote && risk == riskSpend {
		return nil, unknownAction(action)
	}
	// before the plugin's state: a device without the grant learns nothing of it
	if c.Remote && (c.Granted == nil || !c.Granted(action)) {
		return nil, protocol.NewError(protocol.CodeUnauthorized, "not granted")
	}
	if status == statusTampered {
		return nil, protocol.NewError(protocol.CodeUnavailable, "plugin %s is tampered", id)
	}
	if !enabled || status == statusDisabled {
		return nil, protocol.NewError(protocol.CodeUnavailable, "plugin %s is disabled", id)
	}
	if status == statusCrashed {
		return nil, protocol.NewError(protocol.CodeUnavailable, "plugin %s crashed", id)
	}
	if status == statusBroken {
		return nil, protocol.NewError(protocol.CodeUnavailable, "plugin %s failed its handshake", id)
	}
	clean, err := act.checkArgs(args)
	if err != nil {
		return nil, protocol.NewError(protocol.CodeBadRequest, "%s", err.Error())
	}
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	select {
	case rt.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-m.ctx.Done():
		return nil, m.ctx.Err()
	}
	m.beginCall(id)
	actionCtx, actionCancel := context.WithTimeout(m.ctx, timeout)
	p, err := m.boot(id)
	if err != nil {
		actionCancel()
		m.endCall(id)
		<-rt.sem
		return nil, mapBootErr(id, err)
	}
	resCh := make(chan callResult, 1)
	go func() {
		raw, callErr := p.call(actionCtx, "invoke", map[string]any{
			"action": name,
			"args":   clean,
			"caller": map[string]any{"remote": c.Remote, "device": c.Device},
		})
		resCh <- callResult{result: raw, err: callErr}
	}()
	timer := time.NewTimer(m.opt.syncAfter())
	select {
	case res := <-resCh:
		if !timer.Stop() {
			<-timer.C
		}
		actionCancel()
		m.endCall(id)
		<-rt.sem
		return m.actionValue(id, name, res)
	case <-ctx.Done():
		if !timer.Stop() {
			<-timer.C
		}
		actionCancel()
		p.kill()
		m.endCall(id)
		<-rt.sem
		return nil, ctx.Err()
	case <-timer.C:
	}
	jid := newJobID()
	m.putJob(&job{
		id: jid, plugin: id, action: name, device: c.Device, remote: c.Remote,
		started: m.now(), state: jobRunning,
	})
	go func() {
		defer func() {
			actionCancel()
			m.endCall(id)
			<-rt.sem
		}()
		select {
		case res := <-resCh:
			m.completeJob(jid, id, name, res)
		case <-actionCtx.Done():
			p.kill()
			m.completeJob(jid, id, name, callResult{err: errTimeout})
		}
	}()
	return map[string]any{"job": jid, "running": true}, nil
}

// Job returns one background result. Only the device that started it, or a
// local caller, can read it. Anyone else gets the same error as a missing job.
func (m *Manager) Job(c Caller, id string) (any, error) {
	if !jobIDPat.MatchString(id) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "no such job")
	}
	m.mu.Lock()
	m.pruneJobsLocked(m.now())
	j := m.jobs[id]
	var view JobView
	ok := j != nil && j.visible(c)
	if ok {
		view = j.view()
	}
	m.mu.Unlock()
	if !ok {
		return nil, protocol.NewError(protocol.CodeBadRequest, "no such job")
	}
	return view, nil
}

func (m *Manager) actionValue(id, name string, res callResult) (any, error) {
	if res.err != nil {
		if errors.Is(res.err, context.DeadlineExceeded) || errors.Is(res.err, errTimeout) {
			return nil, protocol.NewError(protocol.CodeUnavailable, "plugin %s action %s timed out", id, name)
		}
		return nil, protocol.NewError(protocol.CodeUnavailable, "%s", cleanText(res.err.Error(), 200))
	}
	if len(res.result) > resultMax {
		return nil, protocol.NewError(protocol.CodeUnavailable, "plugin result is larger than 64 KiB")
	}
	if len(bytes.TrimSpace(res.result)) == 0 {
		return map[string]any{}, nil
	}
	return res.result, nil
}

func (m *Manager) completeJob(jid, id, name string, res callResult) {
	v, err := m.actionValue(id, name, res)
	if err != nil {
		var pe *protocol.Error
		if !errors.As(err, &pe) {
			pe = protocol.NewError(protocol.CodeUnavailable, "%s", cleanText(err.Error(), 200))
		}
		m.finishJob(jid, jobFailed, nil, pe)
		return
	}
	raw, _ := json.Marshal(v)
	if rm, ok := v.(json.RawMessage); ok {
		raw = rm
	}
	m.finishJob(jid, jobDone, raw, nil)
}

// Busy reports an invoke, a background job, or a Cursor patch rebuild
// that a node restart would cut.
func (m *Manager) Busy() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	if m.rebuilding {
		m.mu.Unlock()
		return true
	}
	for _, j := range m.jobs {
		if j.state == jobRunning {
			m.mu.Unlock()
			return true
		}
	}
	rts := make([]*instance, 0, len(m.rts))
	for _, rt := range m.rts {
		rts = append(rts, rt)
	}
	m.mu.Unlock()
	for _, rt := range rts {
		rt.mu.Lock()
		n := rt.inflight
		rt.mu.Unlock()
		if n > 0 {
			return true
		}
	}
	return false
}

func (m *Manager) beginCall(id string) {
	rt := m.runtime(id)
	if rt == nil {
		return
	}
	rt.mu.Lock()
	rt.inflight++
	if rt.idle != nil {
		rt.idle.Stop()
		rt.idle = nil
	}
	rt.mu.Unlock()
}

func (m *Manager) endCall(id string) {
	rt := m.runtime(id)
	if rt == nil {
		return
	}
	rt.mu.Lock()
	if rt.inflight > 0 {
		rt.inflight--
	}
	arm := rt.inflight == 0 && rt.mf.Mode == modeOnDemand && rt.proc != nil && rt.rec.Enabled
	rt.mu.Unlock()
	if arm {
		m.armIdle(id)
	}
}

func (m *Manager) armIdle(id string) {
	rt := m.runtime(id)
	if rt == nil {
		return
	}
	rt.mu.Lock()
	if rt.idle != nil {
		rt.idle.Stop()
	}
	if rt.mf.Mode != modeOnDemand || rt.inflight > 0 || rt.proc == nil {
		rt.idle = nil
		rt.mu.Unlock()
		return
	}
	rt.idle = time.AfterFunc(m.opt.idleAfter(), func() { m.idleStop(id) })
	rt.mu.Unlock()
}

func (m *Manager) idleStop(id string) {
	rt := m.runtime(id)
	if rt == nil {
		return
	}
	rt.mu.Lock()
	if rt.inflight > 0 || rt.mf.Mode != modeOnDemand {
		rt.mu.Unlock()
		return
	}
	p := rt.proc
	rt.proc = nil
	rt.idle = nil
	rt.mu.Unlock()
	if p == nil {
		return
	}
	ctx, cancel := context.WithTimeout(m.ctx, 2*time.Second)
	_, _ = p.call(ctx, "shutdown", map[string]any{})
	cancel()
	p.stop()
	m.log.Info("plugin idle", "plugin", id, "stderr_bytes", p.stderrBytes())
}

func (m *Manager) stopRuntime(id string) {
	rt := m.runtime(id)
	if rt == nil {
		return
	}
	rt.mu.Lock()
	rt.gen++
	rt.loop = false
	p := rt.proc
	rt.proc = nil
	if rt.idle != nil {
		rt.idle.Stop()
		rt.idle = nil
	}
	rt.mu.Unlock()
	if p != nil {
		p.stop()
	}
}

func (m *Manager) saveLocked() error {
	ids := make([]string, 0, len(m.rts))
	for id := range m.rts {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	idx := indexFile{Plugins: make([]record, 0, len(ids))}
	for _, id := range ids {
		rt := m.rts[id]
		rt.mu.Lock()
		rec := rt.rec
		rt.mu.Unlock()
		if rec.Permissions == nil {
			rec.Permissions = []string{}
		}
		idx.Plugins = append(idx.Plugins, rec)
	}
	if err := writeIndex(m.indexPath, idx); err != nil {
		return err
	}
	return nil
}

func (m *Manager) reconcile() {
	m.mu.Lock()
	ids := make([]string, 0, len(m.rts))
	for id := range m.rts {
		ids = append(ids, id)
	}
	m.mu.Unlock()
	for _, id := range ids {
		m.reconcileOne(id)
	}
}

func (m *Manager) reconcileOne(id string) {
	rt := m.runtime(id)
	if rt == nil {
		return
	}
	sum, err := TreeHash(rt.dir)
	rt.mu.Lock()
	bad := err != nil || sum != rt.rec.Hash
	was := rt.status
	var p *process
	if bad {
		if rt.status != statusTampered {
			rt.gen++
			rt.status = statusTampered
			rt.reason = "tree hash does not match the installed plugin"
			p = rt.proc
			rt.proc = nil
		}
	} else if rt.status == statusTampered || rt.mf.ID == "" {
		raw, rerr := os.ReadFile(filepath.Join(rt.dir, "plugin.toml"))
		mf, perr := Parse(raw)
		if rerr == nil && perr == nil && mf.ID == rt.rec.ID {
			rt.mf = mf
			rt.reason = ""
			if rt.rec.Enabled {
				rt.status = statusStopped
			} else {
				rt.status = statusDisabled
			}
		}
	}
	rt.mu.Unlock()
	if p != nil {
		p.stop()
	}
	if was != statusTampered && bad || was == statusTampered && !bad {
		m.syncActions()
		m.emitChanged(id)
		_ = m.syncPatch(m.ctx)
	}
}

func (m *Manager) syncActions() {
	want := map[string]bool{}
	m.mu.Lock()
	for _, rt := range m.rts {
		rt.mu.Lock()
		ok := rt.rec.Enabled && rt.status != statusTampered && rt.mf.ID != ""
		mf := rt.mf
		rt.mu.Unlock()
		if !ok {
			continue
		}
		for _, name := range mf.Grantable() {
			want[name] = true
		}
	}
	var added, removed []string
	for a := range m.registered {
		if !want[a] {
			removed = append(removed, a)
			delete(m.registered, a)
		}
	}
	for a := range want {
		if !m.registered[a] {
			added = append(added, a)
			m.registered[a] = true
		}
	}
	m.mu.Unlock()
	if len(added)+len(removed) > 0 && m.opt.OnActions != nil {
		sort.Strings(added)
		sort.Strings(removed)
		m.opt.OnActions(added, removed)
	}
}

func (m *Manager) emitChanged(id string) {
	rt := m.runtime(id)
	if rt == nil {
		return
	}
	rt.mu.Lock()
	data := map[string]any{"plugin": id, "status": rt.status, "enabled": rt.rec.Enabled}
	rt.mu.Unlock()
	if units := m.unitBrief(id); len(units) > 0 {
		data["units"] = units
	}
	m.opt.event(EventChanged, data)
}

// unitBrief is plugin.changed's unit list: ids and states, never file contents.
func (m *Manager) unitBrief(id string) []map[string]any {
	infos := m.unitInfos(id)
	if len(infos) == 0 {
		return nil
	}
	out := make([]map[string]any, 0, len(infos))
	for _, u := range infos {
		state := "off"
		switch {
		case u.Reason != "":
			state = u.Reason
		case u.Enabled && u.Applied:
			state = "applied"
		case u.Enabled:
			state = "enabled"
		}
		out = append(out, map[string]any{"unit": u.Unit, "state": state})
	}
	return out
}

func (m *Manager) setStatus(id, status, reason string) {
	rt := m.runtime(id)
	if rt == nil {
		return
	}
	rt.mu.Lock()
	changed := rt.status != status || rt.reason != reason
	rt.status = status
	rt.reason = reason
	rt.mu.Unlock()
	if changed {
		m.syncActions()
		m.emitChanged(id)
		_ = m.syncPatch(m.ctx)
	}
}

func splitAction(action string) (string, string, bool) {
	if !capability.IsDynamic(capability.Action(action)) {
		return "", "", false
	}
	rest := strings.TrimPrefix(action, "plugin.")
	id, name, ok := strings.Cut(rest, ".")
	return id, name, ok
}

func unknownAction(action string) error {
	return protocol.NewError(protocol.CodeBadRequest, "unknown action %q", action)
}

func mapBootErr(id string, err error) error {
	switch {
	case errors.Is(err, errTampered):
		return protocol.NewError(protocol.CodeUnavailable, "plugin %s is tampered", id)
	case errors.Is(err, errStopped):
		return protocol.NewError(protocol.CodeUnavailable, "plugin %s is disabled", id)
	default:
		return protocol.NewError(protocol.CodeUnavailable, "plugin %s failed its handshake", id)
	}
}

func newJobID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "job_" + hex.EncodeToString(b[:])
}

func sortedCopy(in []string) []string {
	out := append([]string{}, in...)
	sort.Strings(out)
	if out == nil {
		return []string{}
	}
	return out
}

func cloneAction(a *Action) *Action {
	if a == nil {
		return nil
	}
	cp := *a
	cp.Params = append([]Param{}, a.Params...)
	return &cp
}

func nested(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if samePluginPath(a, b) {
		return true
	}
	sep := string(filepath.Separator)
	la, lb := a+sep, b+sep
	if runtime.GOOS == "windows" {
		la, lb = strings.ToLower(la), strings.ToLower(lb)
	}
	return strings.HasPrefix(la, lb) || strings.HasPrefix(lb, la)
}

func samePluginPath(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}
