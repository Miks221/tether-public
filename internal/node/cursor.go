package node

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/adapters/moltenlogin"
	"github.com/Miks221/tether-public/internal/cursor/featureop"
	"github.com/Miks221/tether-public/internal/cursor/launch"
	"github.com/Miks221/tether-public/internal/plugin"
	"github.com/Miks221/tether-public/internal/protocol"
)

// Cursor is the process control the node needs; *launch.Launcher implements it.
type Cursor interface {
	Find() (launch.Process, bool, error)
	Launch(ctx context.Context, extra ...string) (launch.Process, error)
	Restart(ctx context.Context) (launch.Process, error)
	Open(ctx context.Context, path string) error
	OpenURL(ctx context.Context, url string) error
	Version() string
	DebugPort() int
}

const (
	defaultCursorPoll    = 2 * time.Second
	defaultLaunchBackoff = 5 * time.Second
	maxLaunchBackoff     = 60 * time.Second
	stableRun            = 30 * time.Second // running this long resets the crash backoff
)

// SetCursor replaces the process control (tests).
func (n *Node) SetCursor(c Cursor) {
	n.mu.Lock()
	n.cur = c
	n.mu.Unlock()
}

func (n *Node) cursorCtl() Cursor {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.cur
}

func (n *Node) registerCursor() {
	n.Handle(string(capability.CursorStatus), n.cursorStatus)
	n.Handle(string(capability.CursorRestart), n.cursorRestart)
	n.Handle(string(capability.CursorOpen), n.cursorOpen)
	n.Handle(string(capability.CursorPatch), n.cursorPatch)
	n.Handle(string(capability.CursorPatchFeature), n.cursorPatchFeature)
}

// PatchResult is the result of cursor.patch. NeedsReload: the files changed
// and Cursor only loads them when its windows reload (cursor.restart).
type PatchResult struct {
	Op          string `json:"op"`
	Verified    bool   `json:"verified"`
	NeedsReload bool   `json:"needs_reload"`
	adapters.Report
}

// cursorPatch verifies or applies the bridge patch of the install the node
// manages, like `tether cursor patch verify|apply` without --app. Apply
// rotates bridge.key; the bridge of a Cursor that has not reloaded keeps the
// old key and stays out until cursor.restart.
func (n *Node) cursorPatch(ctx context.Context, c Caller, args json.RawMessage) (any, error) {
	var a struct {
		Op string `json:"op"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if a.Op != "verify" && a.Op != "apply" {
		return nil, protocol.NewError(protocol.CodeBadRequest, "op must be verify or apply")
	}
	n.patchMu.Lock()
	defer n.patchMu.Unlock()
	// Apply takes the install lock and puts back a snapshot an interrupted
	// write left before it reads product.json to pick the adapter.
	var lk *featureop.Lock
	if a.Op == "apply" {
		n.patching.Add(1)
		defer n.patching.Add(-1)
		var err error
		if lk, err = n.lockAndRecover(ctx); err != nil {
			n.log.Warn("cursor patch apply failed", "device", c.Device, "err", err.Error())
			return nil, protocol.NewError(protocol.CodeUnavailable, "patch not applied: %v; run apply again", err)
		}
		defer lk.Release()
	}
	in, version, reason := n.adapterInstaller()
	if in == nil {
		if reason == "no-adapter" {
			return nil, protocol.NewError(protocol.CodeUnsupported, "no adapter for Cursor %s", logVersion(version))
		}
		return nil, protocol.NewError(protocol.CodeUnavailable, "no Cursor install at cursor.executable")
	}
	res := PatchResult{Op: a.Op}
	if a.Op == "apply" {
		if n.plugins != nil {
			n.plugins.EnterPatch()
		}
		err := n.rebuildLocked(ctx, lk, true, nil)
		if err == nil && n.plugins != nil && n.plugins.TakeDirty() {
			err = n.rebuildLocked(ctx, lk, false, nil)
		}
		if n.plugins != nil {
			n.plugins.LeavePatch()
		}
		n.recheckAdapter()
		if err != nil {
			n.log.Warn("cursor patch apply failed", "device", c.Device, "err", err.Error())
			return nil, protocol.NewError(protocol.CodeUnavailable, "patch not applied: %v; run apply again", err)
		}
		n.log.Info("cursor patched", "device", c.Device, "version", logVersion(version))
		res.NeedsReload = true
	}
	key, _ := config.ReadKeyFile(n.cfg.BridgeKeyPath())
	res.Report = in.Verify(key)
	res.Verified = key != nil && res.Report.OK()
	return res, nil
}

// CursorStatus is the result of cursor.status.
type CursorStatus struct {
	Running                  bool          `json:"running"`
	PID                      int           `json:"pid,omitempty"`
	Version                  string        `json:"version"`
	DebugPort                int           `json:"debug_port"`
	Adapter                  AdapterStatus `json:"adapter"`
	BridgeConnected          bool          `json:"bridge_connected"`
	Generating               bool          `json:"generating"`
	ActiveConversation       string        `json:"active_conversation,omitempty"`
	ActiveConversationSource string        `json:"active_conversation_source,omitempty"` // bridge | db-latest
	Elevated                 bool          `json:"elevated,omitempty"`                   // Windows: the node, and every Cursor it starts, runs as administrator
	Relay                    RelayStatus   `json:"relay"`
	// Hosts counts, per host (cursor, codex, kiro, dsh), the conversations
	// that work and those that wait for an answer; hosts.changed pushes it.
	Hosts map[string]hostCounts `json:"hosts"`
	// AutoResume is this computer's auto-resume switch (policy.go);
	// policy.changed pushes it.
	AutoResume PolicyStatus      `json:"auto_resume"`
	Execution  map[string]string `json:"execution"`
	// SubagentVariants is the subagent models switch and how many agent
	// windows apply it (subagents.go).
	SubagentVariants SubagentStatus `json:"subagent_variants"`
	// Hold is the maintenance hold (cursorhold.go), only while it lasts.
	Hold *HoldStatus `json:"hold,omitempty"`
	// Update is the self-update view; update.changed pushes it.
	Update updateView `json:"update"`
	// Approval is this computer's sensitive-change switch and how many
	// requests wait for a phone (approval.go).
	Approval ApprovalStatus `json:"approval"`
	// Attach is how large a picture the node takes and which hosts a send
	// can carry pictures to (attach.go); nil when uploads are unavailable.
	Attach *AttachStatus `json:"attach,omitempty"`
	// Surface is the Agents Window form the node believes Cursor shows, and
	// Molten whether Molten's control plane takes writes (cursormolten.go);
	// cursor.surface pushes both.
	Surface string       `json:"surface"`
	Molten  MoltenStatus `json:"molten"`
	// PatchFeatures is every public point (adapters.PublicFeatureNames):
	// off, held, applied, pending-restart, unsupported-build, failed or
	// needs-<point>. PatchExtension is the switch over them. Both are
	// omitted when cursor-patch.json cannot be read. Resign is ready,
	// missing, ambiguous, unreadable or off, and never the identity string.
	PatchFeatures  map[string]string `json:"patch_features,omitempty"`
	PatchExtension *bool             `json:"patch_extension,omitempty"`
	Resign         string            `json:"resign,omitempty"`
	// MoltenLogin is which molten-login roles are connected. The three
	// keys are always present.
	MoltenLogin map[string]bool `json:"molten_login"`
	// Grants is this caller's by-name actions the page checks before it
	// offers a stop or an approval answer. A local caller has both.
	Grants map[string]bool `json:"grants,omitempty"`
	// ComposerQueue is Cursor's queue settings as this node applies them.
	// Default is a new message while a turn streams; Manual is the
	// highlighted queue-row button. Both are Cursor's defaults when the
	// settings file cannot be read.
	ComposerQueue ComposerQueueStatus `json:"composer_queue"`
}

// ComposerQueueStatus is cursor.status's composer_queue.
type ComposerQueueStatus struct {
	Default string `json:"default"`
	Manual  string `json:"manual"`
}

// ApprovalStatus is cursor.status's approval field. Setting is default/on/off;
// Effective is whether managed actions wait; Qualified is the count of
// devices that may approve (no ids). On is Effective, for older readers.
type ApprovalStatus struct {
	Setting   string `json:"setting"`
	Effective bool   `json:"effective"`
	Qualified int    `json:"qualified"`
	Pending   int    `json:"pending"`
	On        bool   `json:"on"`
}

// AdapterStatus describes the Cursor-version adapter (patch control plane).
// Verified and Patched are the last adapter check (see checkAdapter).
type AdapterStatus struct {
	Version  string `json:"version"`
	Verified bool   `json:"verified"`
	Patched  bool   `json:"patched"`
}

// adapterCheck is what the adapter's own Verify last reported for the Cursor
// install the node manages. Verify hashes every file product.json lists, so
// it runs at start and whenever a bridge connects, never per cursor.status.
type adapterCheck struct {
	patched  bool // the install loads this adapter's bridge script
	verified bool // and Verify, given bridge.key, found no problem
}

// watchAdapter runs the first check at start and one more after each
// recheckAdapter; requests that arrive during a check fold into one.
func (n *Node) watchAdapter() {
	defer n.bg.Done()
	for {
		n.checkAdapter()
		select {
		case <-n.ctx.Done():
			return
		case <-n.adapterKick:
			if n.ctx.Err() != nil {
				return
			}
		}
	}
}

// recheckAdapter asks watchAdapter for another check; it never waits.
func (n *Node) recheckAdapter() {
	select {
	case n.adapterKick <- struct{}{}:
	default: // one is already pending
	}
}

// checkAdapter verifies the install and caches the result. Without bridge.key
// the tag still counts as patched, but the install is not verified. The
// cache is stored before the log line, so a reader of the log sees it.
func (n *Node) checkAdapter() {
	if n.patchMu.TryLock() {
		if lk, held, err := n.tryLockInstall(); err != nil {
			n.log.Warn("cursor install lock failed", "err", err.Error())
		} else if !held {
			// A snapshot that could not be put back leaves the switch and the
			// package apart; nothing is settled from them until it is.
			if err := n.recoverHeld(lk); err != nil {
				n.log.Warn("cursor bundle snapshot restore failed", "err", err.Error())
			} else {
				n.settleFeatureAttempt()
				n.settleRestarted()
			}
			lk.Release()
		}
		n.patchMu.Unlock()
	}
	in, version, reason := n.adapterInstaller()
	if in == nil {
		n.mu.Lock()
		n.adapter = adapterCheck{}
		n.mu.Unlock()
		args := []any{"reason", reason}
		if version != "" {
			args = append(args, "version", logVersion(version))
		}
		n.log.Debug("cursor adapter not checked", args...)
		return
	}
	key, _ := config.ReadKeyFile(n.cfg.BridgeKeyPath()) // nil when missing or malformed
	rep := in.Verify(key)
	res := adapterCheck{patched: rep.Patched, verified: key != nil && rep.OK()}
	n.mu.Lock()
	n.adapter = res
	n.mu.Unlock()
	n.log.Info("cursor adapter checked", "version", logVersion(version), "patched", res.patched, "verified", res.verified,
		"problems", len(rep.Problems), "bridge_key", key != nil)
	n.featureAfterCheck(version, n.noteStaleBackup(rep))
}

// adapterInstaller is the installer for the Cursor install the node manages,
// found the way `tether cursor patch verify` finds it without --app: the
// resources/app of cursor.executable (else the platform default) and the
// adapter of the version its product.json names. Without one, reason is
// no-install or no-adapter.
func (n *Node) adapterInstaller() (in adapters.Installer, version, reason string) {
	app := launch.AppDir(launch.Resolve(n.cfg.Cursor.Executable))
	if abs, err := filepath.Abs(app); err == nil {
		app = abs
	}
	raw, err := os.ReadFile(filepath.Join(app, "product.json"))
	if err != nil {
		return nil, "", "no-install"
	}
	var p struct {
		Version string `json:"version"`
	}
	if json.Unmarshal(raw, &p) != nil || p.Version == "" {
		return nil, "", "no-install"
	}
	a, ok := adapters.For(p.Version)
	if !ok || a.NewInstaller == nil {
		return nil, p.Version, "no-adapter"
	}
	return a.NewInstaller(app, filepath.Join(n.cfg.PatchBackupDir(), a.Version)), p.Version, ""
}

// rebuildFromPlugin is the manager's hook. It holds patchMu so a unit set
// and cursor.patch apply cannot write the install at the same time.
func (n *Node) rebuildFromPlugin(ctx context.Context) error {
	n.patchMu.Lock()
	defer n.patchMu.Unlock()
	if err := n.cursorHeldError(); err != nil {
		return err
	}
	view := n.readPatchView()
	plan := n.plugins.PatchPlan()
	f, err := n.loadPatchFile()
	if err != nil {
		return err
	}
	if !n.cfg.Cursor.PatchBridge || !view.BridgeApplied || (!f.Extension && len(plan.Units) == 0 && len(view.Applied) == 0) {
		n.plugins.NotePatched(plan)
		return nil
	}
	n.patching.Add(1)
	defer n.patching.Add(-1)
	return n.rebuild(ctx, false)
}

// rebuild replays tether's bridge and the contributing patch units.
// explicit rotates the bridge key; a plugin state change keeps it.
// A feature write on macOS resigns with the configured identity or does
// not write.
func (n *Node) rebuild(ctx context.Context, explicit bool) error {
	return n.rebuildWith(ctx, explicit, nil)
}

// rebuildWith replays the bridge. commit runs after a successful resign
// and before the snapshot is deleted. A nil commit saves the feature list,
// the statuses this write reports and Resigned (commitFeatureResult).
func (n *Node) rebuildWith(ctx context.Context, explicit bool, commit func() error) error {
	lk, err := n.lockAndRecover(ctx)
	if err != nil {
		return err
	}
	defer lk.Release()
	return n.rebuildLocked(ctx, lk, explicit, commit)
}

// rebuildLocked is rebuildWith for a caller that holds the install lock
// and has already put back any snapshot under it (lockAndRecover). The
// switch file is read here, so the plan matches the restored package;
// Guard's own recovery then finds nothing.
func (n *Node) rebuildLocked(ctx context.Context, lk *featureop.Lock, explicit bool, commit func() error) error {
	var plan plugin.PatchPlan
	if n.plugins != nil {
		plan = n.plugins.PatchPlan()
	}
	g, err := n.planFeatureGuard(plan)
	if err != nil {
		n.setFeatureInputs(nil)
		return err
	}
	defer n.setFeatureInputs(nil)
	g.Lock = lk
	g.Warn = func(err error) { n.log.Warn("cursor bundle snapshot left in place", "err", err.Error()) }
	if commit == nil {
		commit = func() error { return n.commitFeatureResult(explicit) }
	}
	var hold *adapters.PendingKey
	var login moltenlogin.Plan
	g.Commit = func() error {
		if hold != nil {
			if err := hold.Commit(); err != nil {
				return err
			}
		}
		if err := login.Apply(n.cfg.MoltenLoginKeyPath()); err != nil {
			if hold != nil {
				hold.Abort()
			}
			return err
		}
		if err := commit(); err != nil {
			if hold != nil {
				hold.Abort()
			}
			return err
		}
		return nil
	}
	g.Release = func() {
		if hold != nil {
			hold.Release()
		}
		if login.Write || login.Delete {
			n.dropMolten()
		}
	}
	err = featureop.Guard(ctx, g, func() error {
		var ierr error
		hold, ierr = n.rebuildInner(ctx, explicit, &login, plan.Units)
		return ierr
	})
	if err == nil && n.plugins != nil {
		n.plugins.NotePatched(plan)
	}
	if err != nil && hold != nil {
		hold.Abort()
	}
	return err
}

func (n *Node) rebuildInner(ctx context.Context, explicit bool, login *moltenlogin.Plan, units []adapters.Unit) (*adapters.PendingKey, error) {
	n.clearFeatureReport()
	in, version, reason := n.rebuildInstaller()
	if in == nil {
		if !explicit && len(units) == 0 {
			return nil, nil
		}
		if reason == "no-adapter" {
			return nil, fmt.Errorf("no adapter for this Cursor version")
		}
		return nil, fmt.Errorf("no Cursor install")
	}
	opt := adapters.RebuildOptions{
		Units:     units,
		Features:  n.featureInputs(),
		FeatureOS: n.featureOS(),
		StateDir:  filepath.Join(n.cfg.Paths.State, "plugins"),
		Transform: func(ctx context.Context, id, unit string, files []adapters.TransformFile) error {
			if n.plugins == nil {
				return fmt.Errorf("plugin %s is not available", id)
			}
			return n.plugins.TransformUnit(ctx, id, unit, files)
		},
	}
	plan, err := n.stageLogin(in, version, &opt, explicit)
	if err != nil {
		return nil, err
	}
	if login != nil {
		*login = plan
	}
	url := "ws://" + n.cfg.Listen.Local + "/bridge"
	if explicit {
		if n.featureNeed() {
			rep, hold, err := adapters.ApplyFreshHeld(ctx, in, url, n.cfg.BridgeKeyPath(), opt)
			n.setLastFeatureStates(rep.Features)
			return hold, err
		}
		rep, err := adapters.ApplyFreshOptions(ctx, in, url, n.cfg.BridgeKeyPath(), opt)
		n.setLastFeatureStates(rep.Features)
		return nil, err
	}
	key, err := config.ReadKeyFile(n.cfg.BridgeKeyPath())
	if err != nil {
		if len(units) == 0 && len(opt.Features) == 0 && !in.Backed() {
			return nil, nil
		}
		return nil, fmt.Errorf("bridge patch not applied")
	}
	opt.BridgeURL = url
	opt.Key = key
	rep, err := in.Rebuild(ctx, opt)
	n.setLastFeatureStates(rep.Features)
	return nil, err
}

func (n *Node) readPatchView() plugin.PatchView {
	in, version, _ := n.adapterInstaller()
	if in == nil {
		return plugin.PatchView{CursorVersion: version}
	}
	key, _ := config.ReadKeyFile(n.cfg.BridgeKeyPath())
	rep := in.Verify(key)
	return plugin.PatchView{
		CursorVersion: rep.Version,
		BridgeApplied: rep.Patched && rep.Status != "cursor-updated",
		Status:        rep.Status,
		Applied:       append([]string{}, rep.Units...),
	}
}

// statusLatestWait bounds how long cursor.status waits on the history when
// no window reports the conversation in front: right after a start the
// index may still be loading, and that load goes on without the status.
var statusLatestWait = 2 * time.Second

func (n *Node) cursorStatus(ctx context.Context, caller Caller, _ json.RawMessage) (any, error) {
	c := n.cursorCtl()
	p, running, err := c.Find() // live probe; transitions stay with the watch loop
	if err != nil {
		n.log.Warn("cursor status", "err", err.Error())
	}
	adapter := n.cfg.Cursor.Version
	if adapter == "" {
		adapter = c.Version()
	}
	st := CursorStatus{
		Running: running, Version: c.Version(), DebugPort: c.DebugPort(),
		Adapter: AdapterStatus{Version: adapter}, BridgeConnected: n.br.Connected(),
		Grants: map[string]bool{
			string(capability.CodexInterrupt):           !caller.Remote || n.deviceHas(caller.Device, capability.CodexInterrupt),
			string(capability.CursorInterrupt):          !caller.Remote || n.deviceHas(caller.Device, capability.CursorInterrupt),
			string(capability.CursorInteractionRespond): !caller.Remote || n.deviceHas(caller.Device, capability.CursorInteractionRespond),
		},
	}
	if running {
		st.PID = p.PID
	}
	n.mu.Lock()
	for _, m := range []map[string]bool{n.generating, n.uiGenerating, n.runningSetLocked()} {
		for conv := range m {
			st.Generating = st.Generating || n.generatingLocked(conv)
		}
	}
	st.Adapter.Patched, st.Adapter.Verified = n.adapter.patched, n.adapter.verified
	st.Elevated = n.elevated
	n.mu.Unlock()
	// A Molten session the daemon lists as running is generating, the same
	// as conversations.list. The hook and window maps above do not see it.
	if !st.Generating {
		st.Generating = n.moltenListedGenerating()
	}
	actx, cancel := context.WithTimeout(ctx, statusLatestWait)
	st.ActiveConversation, st.ActiveConversationSource = n.activeConversation(actx)
	cancel()
	if r := n.relayNow(); r != nil {
		st.Relay = r.status()
	}
	st.Hosts = n.hostSummary()
	st.Update = n.upd.snapshot()
	st.AutoResume = n.policyStatus()
	st.Execution = n.executionStatus()
	st.SubagentVariants = n.subagentStatus()
	st.Approval = n.approvalView()
	st.Attach = n.attachStatus()
	st.Surface, st.Molten = n.moltenStatus()
	if h := n.holdStatus(); h.Held {
		st.Hold = &h
	}
	st.PatchFeatures, st.PatchExtension, st.Resign = n.patchFeatureView(ctx)
	st.MoltenLogin = n.moltenRoles()
	q := n.composerQueue()
	st.ComposerQueue = ComposerQueueStatus{Default: q.Default, Manual: q.Manual}
	return st, nil
}

func (n *Node) cursorRestart(ctx context.Context, _ Caller, _ json.RawMessage) (any, error) {
	if err := n.cursorHeldError(); err != nil {
		return nil, err
	}
	p, err := n.cursorCtl().Restart(ctx)
	if err != nil {
		n.log.Warn("cursor restart failed", "err", err.Error())
		return nil, protocol.NewError(protocol.CodeUnavailable, "cursor restart failed")
	}
	n.mu.Lock()
	n.dropHooksLocked() // the main process they came from is gone
	n.cursorKnown, n.cursorRunning, n.cursorPID, n.cursorStarted, n.launchedAt = true, true, p.PID, p.Started, n.now()
	n.mu.Unlock()
	n.log.Info("cursor restarted", "pid", p.PID)
	n.EmitData(protocol.EventCursorStarted, "", map[string]any{"pid": p.PID, "restarted": true})
	n.noteHost(hostCursor)
	return map[string]any{"restarted": true, "pid": p.PID}, nil
}

// cursorOpen starts a new agent in the folder (default: [workspace]
// default) in Cursor's agent window, starting Cursor first when it is not
// running; a folder never gets a classic window of its own.
func (n *Node) cursorOpen(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
	dir, err := n.openPath(args)
	if err != nil {
		return nil, err
	}
	if err := launch.CheckOpenPath(dir); err != nil || !isDir(dir) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "path must be an existing absolute local folder")
	}
	if w := n.br.glass(); w == nil {
		c := n.cursorCtl()
		if _, running, err := c.Find(); err == nil && !running {
			if err := n.cursorHeldError(); err != nil {
				return nil, err
			}
			if _, err := c.Launch(ctx); err != nil {
				n.log.Warn("cursor open: launch", "err", err.Error())
				return nil, protocol.NewError(protocol.CodeUnavailable, "could not start Cursor")
			}
			n.br.waitGlass(ctx, bridgeOpenTimeout)
		}
	} else if !w.snapshot().GlassReady {
		n.br.waitGlass(ctx, bridgeOpenTimeout)
	}
	w := n.br.glass()
	if w == nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "no Cursor agent window connected; folders open only as a new agent there")
	}
	n.beginCreate()
	n.beginBusy()
	_, err = n.br.call(ctx, w, "new_agent", map[string]string{"folder": fileURI(dir)}, bridgeCallTimeout)
	n.endBusy()
	n.endCreate()
	if err != nil {
		n.log.Warn("cursor open failed", "err", err.Error())
		return nil, bridgeError("open", err)
	}
	return map[string]any{"done": true, "path": dir}, nil
}

// watchCursor polls the main process, announces cursor.started / exited, and
// relaunches Cursor when cursor.watch is on. Repeated quick exits back off
// exponentially (5 s .. 60 s).
func (n *Node) watchCursor() {
	t := time.NewTicker(n.cursorPoll)
	defer t.Stop()
	var failures int
	var notBefore time.Time
	for {
		n.syncCursorHold()
		n.featureRetry()
		c := n.cursorCtl()
		p, running, err := c.Find()
		if err != nil {
			n.log.Warn("cursor probe", "err", err.Error())
		} else {
			exited, quick := n.observeCursor(p, running)
			if exited && quick {
				failures++
				notBefore = n.now().Add(n.backoff(failures))
			}
			if running && n.runningFor() >= stableRun {
				failures = 0
			}
			if !running && n.cfg.Cursor.Watch && !n.now().Before(notBefore) && !n.historyHeld() {
				lp, err := c.Launch(n.ctx)
				if err != nil {
					failures++
					notBefore = n.now().Add(n.backoff(failures))
					n.log.Warn("cursor launch failed", "err", err.Error(), "retry_in_s", int(n.backoff(failures)/time.Second))
				} else {
					n.mu.Lock()
					n.launchedAt = n.now()
					n.mu.Unlock()
					n.log.Info("cursor launched", "pid", lp.PID)
					n.observeCursor(lp, true)
				}
			}
		}
		select {
		case <-n.ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (n *Node) backoff(failures int) time.Duration {
	d := n.launchBackoff
	for i := 1; i < failures && d < maxLaunchBackoff; i++ {
		d *= 2
	}
	if d > maxLaunchBackoff {
		d = maxLaunchBackoff
	}
	return d
}

// runningFor is how long Cursor has been up since the node last saw it start.
func (n *Node) runningFor() time.Duration {
	n.mu.Lock()
	defer n.mu.Unlock()
	if !n.cursorRunning || n.cursorSince.IsZero() {
		return 0
	}
	return n.now().Sub(n.cursorSince)
}

// observeCursor records the probe result and emits transition events. It
// reports whether Cursor just exited and whether that came soon after a
// launch by this node. A main process that went away (exited, or another
// one runs) takes its turns with it: what hooks said runs is dropped.
func (n *Node) observeCursor(p launch.Process, running bool) (exited, quick bool) {
	n.mu.Lock()
	was, known := n.cursorRunning, n.cursorKnown
	gone := known && was && (!running || p.PID != n.cursorPID || !p.Started.Equal(n.cursorStarted))
	if gone {
		n.dropHooksLocked()
	}
	n.cursorKnown, n.cursorRunning = true, running
	if running {
		n.cursorPID, n.cursorStarted = p.PID, p.Started
	}
	if running && (!was || !known) {
		n.cursorSince = n.now()
	}
	launchedAt := n.launchedAt
	n.mu.Unlock()
	if running && (!was || !known) {
		n.kickHistory() // followHistory warms or follows now
	}
	if gone || running && (!was || !known) {
		n.kickMolten() // another main process: its renderers and its log
	}
	if gone {
		defer n.noteHost(hostCursor) // after cursor.started / cursor.exited
	}
	if !known || was == running {
		return false, false
	}
	if running {
		n.EmitData(protocol.EventCursorStarted, "", map[string]any{"pid": p.PID})
		return false, false
	}
	n.EmitData(protocol.EventCursorExited, "", map[string]any{})
	return true, !launchedAt.IsZero() && n.now().Sub(launchedAt) < stableRun
}

func (n *Node) cursorIsRunning() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.cursorRunning
}

// cursorDown reports a probe that has seen Cursor not running; before the
// first probe nothing is known and it stays false.
func (n *Node) cursorDown() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.cursorKnown && !n.cursorRunning
}
