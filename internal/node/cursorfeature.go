package node

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/featureop"
	"github.com/Miks221/tether-public/internal/cursor/launch"
	"github.com/Miks221/tether-public/internal/cursor/patchfile"
	"github.com/Miks221/tether-public/internal/plugin"
	"github.com/Miks221/tether-public/internal/protocol"
)

// featureHooks is test-only. Production leaves it nil: the catalog is the
// adapter's, and the signer is featureop.Exec.
type featureHooks struct {
	catalog func(version string) []adapters.Feature
	run     featureop.Command
	goos    string
	// beforeLock runs when an automatic reapply is about to wait for the
	// install lock.
	beforeLock func()
	// beforeWait runs when a held or generating reapply is about to wait
	// for the install lock so it can record that wait.
	beforeWait func()
	// afterRestart runs once cursor.patch.feature has restarted Cursor.
	afterRestart func()
}

// featureSwitch is the ticked points and the extension switch over them.
type featureSwitch struct {
	names []string
	ext   bool
}

func switchOf(f patchfile.File) featureSwitch {
	return featureSwitch{names: append([]string{}, f.Features...), ext: f.Extension}
}

// effective is what a rebuild writes: the ticks while the switch is on.
func (s featureSwitch) effective() []string {
	if !s.ext {
		return nil
	}
	return append([]string{}, s.names...)
}

type featureRT struct {
	mu      sync.Mutex
	pending *featureSwitch
	inputs  []adapters.Feature
	planned featureSwitch
	last    []adapters.FeatureState
	// reported is true once this rebuild's adapter call returned states.
	reported bool
	need     bool
	hooks    *featureHooks
	// restarted is a restart that loaded a feature write whose applied
	// status is not saved yet.
	restarted *restartNote
	// owedOn is a wait (generating or held) that was not saved. featureRetry
	// writes it. A wait never saved is not tried again on its own.
	owedOn  bool
	owedWhy string
	owedVer string
	// writing counts automatic reapplies in reapplyLocked.
	writing int
}

// restartNote is a confirmed restart: the features it loaded, and the
// bridge.key the write that set them pending-restart left. Another write
// in between rotates the key, and its pending-restart is not this one.
type restartNote struct {
	names []string
	key   [sha256.Size]byte
}

var featureRTMap sync.Map

func (n *Node) frt() *featureRT {
	v, _ := featureRTMap.LoadOrStore(n, &featureRT{})
	return v.(*featureRT)
}

func (n *Node) setFeatureHooks(h *featureHooks) {
	rt := n.frt()
	rt.mu.Lock()
	rt.hooks = h
	rt.mu.Unlock()
}

func (n *Node) featureOS() string {
	rt := n.frt()
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.hooks != nil && rt.hooks.goos != "" {
		return rt.hooks.goos
	}
	return runtime.GOOS
}

func (n *Node) featureLockHook() func() {
	rt := n.frt()
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.hooks == nil {
		return nil
	}
	return rt.hooks.beforeLock
}

func (n *Node) featureWaitHook() func() {
	rt := n.frt()
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.hooks == nil {
		return nil
	}
	return rt.hooks.beforeWait
}

func (n *Node) setOwedWait(why, version string) {
	rt := n.frt()
	rt.mu.Lock()
	rt.owedOn, rt.owedWhy, rt.owedVer = true, why, version
	rt.mu.Unlock()
}

func (n *Node) clearOwedWait() {
	rt := n.frt()
	rt.mu.Lock()
	rt.owedOn = false
	rt.mu.Unlock()
}

func (n *Node) owedWait() (why, version string, on bool) {
	rt := n.frt()
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.owedWhy, rt.owedVer, rt.owedOn
}

func (n *Node) setAutoWriting(on bool) {
	rt := n.frt()
	rt.mu.Lock()
	if on {
		rt.writing++
	} else {
		rt.writing--
	}
	rt.mu.Unlock()
}

func (n *Node) autoWriting() bool {
	rt := n.frt()
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.writing > 0
}

func (n *Node) featureRestartHook() func() {
	rt := n.frt()
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.hooks == nil {
		return nil
	}
	return rt.hooks.afterRestart
}

func (n *Node) signRun() featureop.Command {
	rt := n.frt()
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.hooks != nil && rt.hooks.run != nil {
		return rt.hooks.run
	}
	return featureop.Exec
}

func (n *Node) setPendingFeatures(sw featureSwitch) {
	cp := featureSwitch{names: append([]string{}, sw.names...), ext: sw.ext}
	rt := n.frt()
	rt.mu.Lock()
	rt.pending = &cp
	rt.mu.Unlock()
}

func (n *Node) clearPendingFeatures() {
	rt := n.frt()
	rt.mu.Lock()
	rt.pending = nil
	rt.mu.Unlock()
}

func (n *Node) desiredSwitch(f patchfile.File) featureSwitch {
	rt := n.frt()
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.pending != nil {
		return featureSwitch{names: append([]string{}, rt.pending.names...), ext: rt.pending.ext}
	}
	return switchOf(f)
}

func (n *Node) setFeatureInputs(in []adapters.Feature) {
	rt := n.frt()
	rt.mu.Lock()
	rt.inputs = in
	rt.mu.Unlock()
}

func (n *Node) featureInputs() []adapters.Feature {
	rt := n.frt()
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.inputs
}

func (n *Node) setLastFeatureStates(s []adapters.FeatureState) {
	rt := n.frt()
	rt.mu.Lock()
	rt.last = s
	rt.reported = true
	rt.mu.Unlock()
}

// clearFeatureReport starts a rebuild with no report: one that ends
// without reaching the adapter leaves the statuses alone.
func (n *Node) clearFeatureReport() {
	rt := n.frt()
	rt.mu.Lock()
	rt.last = nil
	rt.reported = false
	rt.mu.Unlock()
}

// featureReport is this rebuild's feature states; ok is false when it did
// not reach the adapter.
func (n *Node) featureReport() ([]adapters.FeatureState, bool) {
	rt := n.frt()
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return append([]adapters.FeatureState{}, rt.last...), rt.reported
}

func (n *Node) featureCatalog(version string) []adapters.Feature {
	rt := n.frt()
	rt.mu.Lock()
	cat := rt.hooks
	rt.mu.Unlock()
	var list []adapters.Feature
	if cat != nil && cat.catalog != nil {
		list = cat.catalog(version)
	} else if a, ok := adapters.For(version); ok && a.Features != nil {
		list = a.Features()
	}
	if n.featureOS() == "windows" {
		return nil
	}
	return list
}

func (n *Node) enabledFeatures(version string, names []string) []adapters.Feature {
	want := map[string]bool{}
	for _, name := range names {
		want[name] = true
	}
	var out []adapters.Feature
	for _, f := range n.featureCatalog(version) {
		if want[f.Name] {
			out = append(out, f)
		}
	}
	return out
}

func (n *Node) loadPatchFile() (patchfile.File, error) {
	return patchfile.Load(n.cfg.CursorPatchPath())
}

func (n *Node) savePatchFile(f patchfile.File) error {
	return patchfile.Save(n.cfg.CursorPatchPath(), f)
}

// Runtime decisions include shared capabilities. The returned view is for
// reads only: saving it would turn a borrowed feature into an owner's tick.
func (n *Node) effectiveView(f patchfile.File) patchfile.File {
	if n.plugins != nil && f.Extension {
		f.Features = n.plugins.PatchPlan().Effective(f.Features, true)
	}
	return f
}

func (n *Node) pluginFeatureStates() map[string]string {
	f, err := n.loadPatchFile()
	if err != nil || !f.Extension || !n.readPatchView().BridgeApplied {
		return nil
	}
	out := map[string]string{}
	_, version, _ := n.adapterInstaller()
	for _, feat := range n.featureCatalog(version) {
		state := f.Status[feat.Name]
		if state == "" {
			state = "pending"
		}
		out[feat.Name] = state
	}
	return out
}

// lockInstall waits for the install lock that the command line takes too.
// cursor-patch.json is read and written only while it is held.
func (n *Node) lockInstall(ctx context.Context) (*featureop.Lock, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	return featureop.LockInstall(ctx, n.cursorAppDir(), n.cfg.Paths.State)
}

func (n *Node) tryLockInstall() (*featureop.Lock, bool, error) {
	return featureop.TryLockInstall(n.cursorAppDir(), n.cfg.Paths.State)
}

// lockAndRecover takes the install lock and, before anything reads
// cursor-patch.json, puts back a snapshot an interrupted write left: the
// switch and the package then agree, and the caller decides from that.
// A confirmed restart waiting for its applied status is settled too.
func (n *Node) lockAndRecover(ctx context.Context) (*featureop.Lock, error) {
	lk, err := n.lockInstall(ctx)
	if err != nil {
		return nil, err
	}
	if err := n.recoverHeld(lk); err != nil {
		lk.Release()
		return nil, err
	}
	n.settleRestarted()
	return lk, nil
}

// tryLockAndRecover is lockAndRecover without waiting. lk is nil while
// another write holds the lock.
func (n *Node) tryLockAndRecover() (*featureop.Lock, error) {
	lk, held, err := n.tryLockInstall()
	if err != nil || held {
		return nil, err
	}
	if err := n.recoverHeld(lk); err != nil {
		lk.Release()
		return nil, err
	}
	n.settleRestarted()
	return lk, nil
}

// installLockNoRecover waits for the install lock and does not restore a
// snapshot or settle a restart. Recording a wait only writes
// cursor-patch.json; bundle recovery waits until the install is idle.
func (n *Node) installLockNoRecover(ctx context.Context) (*featureop.Lock, error) {
	return n.lockInstall(ctx)
}

// tryInstallLockNoRecover takes the install lock without waiting and does
// not restore a snapshot or settle a restart.
func (n *Node) tryInstallLockNoRecover() (*featureop.Lock, error) {
	lk, held, err := n.tryLockInstall()
	if err != nil || held {
		return nil, err
	}
	return lk, nil
}

// recoverHeld restores snapshots under a held lock. One it cannot read as
// this install's is left in place and logged, and does not stop the caller.
func (n *Node) recoverHeld(lk *featureop.Lock) error {
	err := featureop.RecoverHeld(lk, n.featureSides()...)
	if err != nil && featureop.OnlyUnknown(err) {
		n.log.Warn("cursor bundle snapshot left in place", "err", err.Error())
		return nil
	}
	return err
}

// tryUpdatePatchFile reads cursor-patch.json under the install lock, lets
// edit change it and saves it when edit reports a change. While another
// write holds the lock it does nothing; the next check tries again.
func (n *Node) tryUpdatePatchFile(edit func(*patchfile.File) bool) {
	lk, err := n.tryLockAndRecover()
	if err != nil || lk == nil {
		return
	}
	defer lk.Release()
	f, err := n.loadPatchFile()
	if err != nil || !edit(&f) {
		return
	}
	_ = n.savePatchFile(f)
}

type featurePreview interface {
	PreviewFeatures(version, goos string, features []adapters.Feature) ([]adapters.Feature, []adapters.FeatureState)
}

func (n *Node) planFeatureGuard(plan plugin.PatchPlan) (featureop.GuardRequest, error) {
	f, err := n.loadPatchFile()
	if err != nil {
		return featureop.GuardRequest{}, err
	}
	sw := n.desiredSwitch(f)
	names := plan.Effective(sw.names, sw.ext)
	in, version, _ := n.adapterInstaller()
	inputs := n.enabledFeatures(version, names)
	var apply []adapters.Feature
	if in != nil {
		if p, ok := in.(featurePreview); ok {
			apply, _ = p.PreviewFeatures(version, n.featureOS(), inputs)
		}
	}
	n.setFeatureInputs(inputs)
	app := n.cursorAppDir()
	bundle, _ := featureop.Bundle(app)
	g := featureop.GuardRequest{
		GOOS:      n.featureOS(),
		Bundle:    bundle,
		Identity:  f.SignIdentity,
		Resigned:  f.Resigned,
		WillWrite: featureop.ManagedWrite(n.featureOS(), len(apply) > 0, plan.Units, in),
		Order:     featureop.OrderFor(version),
		SnapDir:   n.cfg.Paths.State,
		Sides:     n.featureSides(),
		Run:       n.signRun(),
	}
	rt := n.frt()
	rt.mu.Lock()
	rt.need = featureop.Need(g.GOOS, g.WillWrite, g.Resigned)
	rt.planned = sw
	rt.mu.Unlock()
	return g, nil
}

// plannedFeatureNames is the effective list the current write was planned
// with: the points it writes into the package.
func (n *Node) plannedFeatureNames() []string {
	rt := n.frt()
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.planned.effective()
}

// setPlannedSwitch puts the ticks and the switch the current write was
// planned with into f. A commit that reads cursor-patch.json again saves
// these, the ones the package was written with.
func (n *Node) setPlannedSwitch(f *patchfile.File) {
	rt := n.frt()
	rt.mu.Lock()
	defer rt.mu.Unlock()
	f.Features = append([]string{}, rt.planned.names...)
	f.Extension = rt.planned.ext
}

// bridgeKeySum is the hash of bridge.key. gone is true when the file does
// not exist, which a revert leaves. ok is false when it could not be read.
func (n *Node) bridgeKeySum() (sum [sha256.Size]byte, gone, ok bool) {
	raw, err := os.ReadFile(n.cfg.BridgeKeyPath())
	if errors.Is(err, os.ErrNotExist) {
		return sum, true, true
	}
	if err != nil {
		return sum, false, false
	}
	return sha256.Sum256(raw), false, true
}

// noteRestarted records a confirmed restart that loaded names, written by
// the write that left bridge.key with sum key.
func (n *Node) noteRestarted(names []string, key [sha256.Size]byte) {
	rt := n.frt()
	rt.mu.Lock()
	rt.restarted = &restartNote{names: append([]string{}, names...), key: key}
	rt.mu.Unlock()
}

// dropRestartNote clears note unless a newer one replaced it.
func (n *Node) dropRestartNote(note *restartNote) {
	rt := n.frt()
	rt.mu.Lock()
	if rt.restarted == note {
		rt.restarted = nil
	}
	rt.mu.Unlock()
}

// restartNames are the features this write left on and pending-restart:
// the ones a restart now loads.
func restartNames(f patchfile.File) []string {
	var out []string
	for _, name := range f.Effective() {
		if f.Status != nil && f.Status[name] == adapters.FeaturePendingRestart {
			out = append(out, name)
		}
	}
	return out
}

// settleRestarted marks applied the features a confirmed restart loaded
// that are still on and still pending-restart from that same write. The
// caller holds the install lock. The note is kept for the next holder when
// bridge.key or cursor-patch.json cannot be read or the save fails; it is
// dropped once saved, or once another write has replaced bridge.key.
func (n *Node) settleRestarted() {
	rt := n.frt()
	rt.mu.Lock()
	note := rt.restarted
	rt.mu.Unlock()
	if note == nil {
		return
	}
	sum, gone, ok := n.bridgeKeySum()
	if !ok {
		return
	}
	if gone || sum != note.key {
		n.dropRestartNote(note)
		return
	}
	f, err := n.loadPatchFile()
	if err != nil {
		return
	}
	view := n.effectiveView(f)
	changed := false
	for _, name := range note.names {
		if view.Active(name) && f.Status != nil && f.Status[name] == adapters.FeaturePendingRestart {
			f.Status[name] = adapters.FeatureApplied
			changed = true
		}
	}
	if changed {
		if err := n.savePatchFile(f); err != nil {
			n.log.Warn("cursor feature status not saved", "err", err.Error())
			return
		}
	}
	n.dropRestartNote(note)
}

func (n *Node) featureNeed() bool {
	rt := n.frt()
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.need
}

// noteStaleBackup marks a report cursor-updated when another version's backup
// still describes this install. The adapter for the new version keeps its
// own backup directory, so its own Verify does not see the previous one.
func (n *Node) noteStaleBackup(rep adapters.Report) adapters.Report {
	if rep.Status == "cursor-updated" || !n.hasStaleBackup() {
		return rep
	}
	rep.Status = "cursor-updated"
	return rep
}

func (n *Node) hasStaleBackup() bool {
	_, in, ok := n.staleInstaller()
	return ok && in != nil
}

func (n *Node) staleInstaller() (string, adapters.Installer, bool) {
	app := n.cursorAppDir()
	for _, v := range adapters.Versions() {
		a, ok := adapters.For(v)
		if !ok || a.NewInstaller == nil {
			continue
		}
		in := a.NewInstaller(app, filepath.Join(n.cfg.PatchBackupDir(), a.Version))
		if !in.Backed() {
			continue
		}
		if in.Verify(nil).Status == "cursor-updated" {
			return v, in, true
		}
	}
	return "", nil, false
}

// rebuildInstaller is the installer that holds a stale backup, so an explicit
// rebuild voids it, or the installer for the version that is installed now.
func (n *Node) rebuildInstaller() (adapters.Installer, string, string) {
	cur, version, reason := n.adapterInstaller()
	if _, in, ok := n.staleInstaller(); ok {
		return in, version, ""
	}
	return cur, version, reason
}

func (n *Node) cursorAppDir() string {
	app := launch.AppDir(launch.Resolve(n.cfg.Cursor.Executable))
	if abs, err := filepath.Abs(app); err == nil {
		return abs
	}
	return app
}

func (n *Node) bridgePatched() bool {
	in, _, _ := n.adapterInstaller()
	if in == nil {
		return false
	}
	return in.Verify(nil).Patched
}

func (n *Node) featureBusy() (held bool, generating bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.heldLocked() {
		return true, false
	}
	for _, m := range []map[string]bool{n.generating, n.uiGenerating, n.runningSetLocked()} {
		for _, on := range m {
			if on {
				return false, true
			}
		}
	}
	return false, false
}

// noteFeatureWait records why the reapply for version waits. The switch is
// read under the install lock, without restoring a snapshot: a hold or a
// generating conversation must not put bundle bytes back. A reapply already
// done or started for version, or a list turned off meanwhile, records
// nothing. The lock is waited for: giving it up writes nothing, and a wait
// that was never written is not tried again. When the wait itself fails,
// featureRetry keeps the same why and version.
func (n *Node) noteFeatureWait(why, version string) {
	if h := n.featureWaitHook(); h != nil {
		h()
	}
	ctx := n.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	lk, err := n.installLockNoRecover(ctx)
	if err != nil {
		if n.ctx == nil || n.ctx.Err() == nil {
			n.setOwedWait(why, version)
			n.log.Warn("cursor feature reapply waits", "version", logVersion(version), "err", err.Error())
		}
		return
	}
	defer lk.Release()
	n.recordFeatureWait(why, version)
}

// recordFeatureWait saves why under the install lock the caller holds, or
// leaves it owed for featureRetry when the save fails.
func (n *Node) recordFeatureWait(why, version string) {
	if n.saveFeatureWait(why, version) {
		n.clearOwedWait()
		return
	}
	n.setOwedWait(why, version)
}

// saveFeatureWait writes why under the install lock the caller holds.
// false means the file could not be read or saved, so the wait is still owed.
// The version is the one installed now, read under the lock: a caller that
// read product.json before an update must not clear the reapply already
// recorded for the new version.
func (n *Node) saveFeatureWait(why, version string) bool {
	if _, cur, _ := n.adapterInstaller(); cur != "" {
		version = cur
	}
	f, err := n.loadPatchFile()
	if err != nil {
		return false
	}
	if len(n.effectiveView(f).Effective()) == 0 || f.AutoVersion == version || f.AutoAttempt == version ||
		(f.AutoWait == why && f.AutoVersion == "") {
		return true
	}
	f.AutoWait = why
	f.AutoVersion = ""
	return n.savePatchFile(f) == nil
}

// persistOwedWait saves a wait that noteFeatureWait could not. The lock is
// not waited for here: featureRetry runs from the cursor poll. Recovery
// waits until the install is idle.
func (n *Node) persistOwedWait() {
	why, version, on := n.owedWait()
	if !on {
		return
	}
	lk, err := n.tryInstallLockNoRecover()
	if err != nil || lk == nil {
		return
	}
	defer lk.Release()
	if n.saveFeatureWait(why, version) {
		n.clearOwedWait()
	}
}

// featureAfterCheck runs from checkAdapter. A cursor-updated install with a
// feature on is rebuilt once for that version. A hold or a generating
// conversation records the wait and does not write. What to write is
// decided from cursor-patch.json read under the install lock: a feature
// turned off meanwhile by the command line is not written, and is not
// marked failed. That read is taken under patchMu, before the install
// lock, and it skips the work only when no snapshot is left; with one,
// the decision waits for its recovery.
func (n *Node) featureAfterCheck(version string, rep adapters.Report) {
	if rep.Status != "cursor-updated" || version == "" {
		return
	}
	// The attempt flags are read under patchMu. The reapply sets them before
	// the package write returns, and it holds patchMu until that write is
	// done, so a read outside the lock can skip an attempt that is still
	// writing.
	n.patchMu.Lock()
	f, err := n.loadPatchFile()
	snap := featureop.SnapshotLeft(n.cursorAppDir(), n.cfg.Paths.State)
	n.patchMu.Unlock()
	skip := err != nil || len(n.effectiveView(f).Effective()) == 0 || f.AutoVersion == version || f.AutoAttempt == version
	if skip && !snap {
		return
	}
	if n.noteIfBusy(version) {
		return
	}
	n.patchMu.Lock()
	defer n.patchMu.Unlock()
	n.reapplyLocked(version)
}

// noteIfBusy records the wait for version when a hold or a generating
// conversation is on, and reports whether one is.
func (n *Node) noteIfBusy(version string) bool {
	held, generating := n.featureBusy()
	if !held && !generating {
		return false
	}
	why := "generating"
	if held {
		why = "held"
	}
	n.noteFeatureWait(why, version)
	return true
}

// reapplyLocked is the automatic reapply for version. The caller holds
// patchMu, and keeps it while the install lock is awaited: every writer
// takes patchMu before the install lock. A hold or a generating
// conversation is checked again under the install lock before recovery:
// it records the wait and no bundle bytes are written. The decision is
// read again from cursor-patch.json after recovery.
func (n *Node) reapplyLocked(version string) {
	n.setAutoWriting(true)
	defer n.setAutoWriting(false)
	ctx := n.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	if h := n.featureLockHook(); h != nil {
		h()
	}
	lk, err := n.lockInstall(ctx)
	if err != nil {
		n.log.Warn("cursor feature reapply waits", "version", logVersion(version), "err", err.Error())
		return
	}
	defer lk.Release()
	if held, generating := n.featureBusy(); held || generating {
		why := "generating"
		if held {
			why = "held"
		}
		n.recordFeatureWait(why, version)
		return
	}
	if err := n.recoverHeld(lk); err != nil {
		n.log.Warn("cursor feature reapply waits", "version", logVersion(version), "err", err.Error())
		return
	}
	n.settleRestarted()
	in, ver, _ := n.adapterInstaller()
	if in == nil || ver == "" {
		return
	}
	f, err := n.loadPatchFile()
	if err != nil || len(n.effectiveView(f).Effective()) == 0 || f.AutoVersion == ver || f.AutoAttempt == ver {
		return
	}
	key, _ := config.ReadKeyFile(n.cfg.BridgeKeyPath())
	again := n.noteStaleBackup(in.Verify(key))
	if again.Status != "cursor-updated" {
		return
	}
	f.AutoAttempt = ver
	f.AutoWait = ""
	if err := n.savePatchFile(f); err != nil {
		n.log.Warn("cursor feature reapply failed", "version", logVersion(ver), "err", err.Error())
		return
	}
	err = n.rebuildLocked(ctx, lk, true, func() error {
		cur, lerr := n.loadPatchFile()
		if lerr != nil {
			return lerr
		}
		cur.AutoVersion = ver
		n.setPlannedSwitch(&cur)
		n.storeFeatureResult(&cur, true)
		return n.savePatchFile(cur)
	})
	if err != nil {
		n.log.Warn("cursor feature reapply failed", "version", logVersion(ver), "err", err.Error())
		f, loadErr := n.loadPatchFile()
		if loadErr != nil {
			n.log.Warn("cursor feature reapply failed", "version", logVersion(ver), "err", loadErr.Error())
			return
		}
		for _, name := range n.effectiveView(f).Effective() {
			if f.Status == nil {
				f.Status = map[string]string{}
			}
			f.Status[name] = adapters.FeatureFailed
		}
		if serr := n.savePatchFile(f); serr != nil {
			n.log.Warn("cursor feature reapply failed", "version", logVersion(ver), "err", serr.Error())
		}
		return
	}
	n.recheckAdapter()
}

// featureSides are the files outside the bundle a guarded write changes:
// the patch backup, bridge.key and cursor-patch.json. The command line
// passes the same list.
func (n *Node) featureSides() []string {
	return []string{n.cfg.PatchBackupDir(), n.cfg.BridgeKeyPath(), n.cfg.CursorPatchPath(), n.cfg.MoltenLoginKeyPath()}
}

// settleFeatureAttempt marks an automatic reapply that started and did not
// finish. The same version is not written again. The caller holds the
// install lock.
func (n *Node) settleFeatureAttempt() {
	f, err := n.loadPatchFile()
	if err != nil || f.AutoAttempt == "" || f.AutoAttempt == f.AutoVersion {
		return
	}
	_, version, _ := n.adapterInstaller()
	if version == "" || f.AutoAttempt != version {
		return
	}
	if f.Status == nil {
		f.Status = map[string]string{}
	}
	changed := false
	for _, name := range n.effectiveView(f).Effective() {
		if f.Status[name] != adapters.FeatureFailed {
			f.Status[name] = adapters.FeatureFailed
			changed = true
		}
	}
	if changed {
		_ = n.savePatchFile(f)
	}
}

// featureRetry finishes an automatic reapply that waited for a hold or a
// generating conversation. With no AutoWait it does not take patchMu, so
// the poll does not crowd out checkAdapter's settle; it only waits out a
// reapply already inside reapplyLocked, which clears AutoWait before its
// write is done. A wait is decided and written under patchMu.
func (n *Node) featureRetry() {
	if _, _, owed := n.owedWait(); owed {
		n.persistOwedWait()
	}
	f, err := n.loadPatchFile()
	if err != nil || len(n.effectiveView(f).Effective()) == 0 {
		return
	}
	if f.AutoWait == "" {
		if n.autoWriting() {
			n.patchMu.Lock()
			n.patchMu.Unlock()
		}
		return
	}
	if held, generating := n.featureBusy(); held || generating {
		return
	}
	in, version, _ := n.adapterInstaller()
	if in == nil || version == "" {
		return
	}
	n.patchMu.Lock()
	defer n.patchMu.Unlock()
	f, err = n.loadPatchFile()
	if err != nil || len(n.effectiveView(f).Effective()) == 0 || f.AutoWait == "" || f.AutoVersion == version {
		return
	}
	if held, generating := n.featureBusy(); held || generating {
		return
	}
	key, _ := config.ReadKeyFile(n.cfg.BridgeKeyPath())
	rep := n.noteStaleBackup(in.Verify(key))
	if rep.Status != "cursor-updated" {
		n.tryUpdatePatchFile(func(f *patchfile.File) bool {
			if f.AutoWait == "" {
				return false
			}
			f.AutoWait = ""
			return true
		})
		return
	}
	n.reapplyLocked(version)
}

// storeFeatureResult sets the status of each feature from this write's
// report: one written into the package is pending-restart, one the preview
// left out keeps the reason it gave (unsupported or failed), and one the
// report does not name is unsupported. rotated is false for a rebuild that
// kept bridge.key; a feature already applied or pending-restart before it
// keeps that status, since the loaded bytes did not change. A rebuild that
// reported nothing leaves the statuses alone.
func (n *Node) storeFeatureResult(f *patchfile.File, rotated bool) {
	if states, ok := n.featureReport(); ok {
		if f.Status == nil {
			f.Status = map[string]string{}
		}
		seen := map[string]bool{}
		for _, st := range states {
			seen[st.Name] = true
			status := st.Status
			if status == adapters.FeatureApplied {
				prev := f.Status[st.Name]
				if rotated || (prev != adapters.FeatureApplied && prev != adapters.FeaturePendingRestart) {
					status = adapters.FeaturePendingRestart
				} else {
					status = prev
				}
			}
			f.Status[st.Name] = status
		}
		for _, name := range f.Features {
			switch {
			case !f.Extension:
				f.Status[name] = adapters.FeatureOff
			case !seen[name]:
				f.Status[name] = adapters.FeatureUnsupported
			}
		}
	}
	if n.featureNeed() {
		f.Resigned = true
	}
}

// commitFeatureResult is the commit of a rebuild that does not change the
// switch: cursor-patch.json is read again and saved, before the snapshot
// is deleted, with the feature list the package was written with, the
// statuses this write's report gives and Resigned when it resigned. An
// unchanged file is not rewritten.
func (n *Node) commitFeatureResult(rotated bool) error {
	f, err := n.loadPatchFile()
	if err != nil {
		return err
	}
	before := f.Clone()
	n.setPlannedSwitch(&f)
	n.storeFeatureResult(&f, rotated)
	if before.Equal(f) {
		return nil
	}
	return n.savePatchFile(f)
}

func (n *Node) cursorPatchFeature(ctx context.Context, c Caller, args json.RawMessage) (any, error) {
	var a struct {
		Name    string `json:"name"`
		On      bool   `json:"on"`
		Restart bool   `json:"restart"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	ext := a.Name == adapters.Extension
	if !ext && !adapters.PublicFeature(a.Name) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "%s or %s", adapters.PublicFeatureError(), adapters.Extension)
	}
	if !n.patchMu.TryLock() {
		return nil, protocol.NewError(protocol.CodeUnavailable, "busy")
	}
	defer n.patchMu.Unlock()
	if err := n.cursorHeldError(); err != nil {
		return nil, err
	}
	lk, err := n.lockAndRecover(ctx)
	if err != nil {
		return nil, n.featureError(err)
	}
	defer lk.Release()
	f, err := n.loadPatchFile()
	if err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "cursor-patch.json cannot be read")
	}
	sw := switchOf(f)
	if ext {
		sw.ext = a.On
	} else {
		sw.names = withoutName(f.Features, a.Name)
		if a.On {
			sw.names = append(sw.names, a.Name)
		}
	}
	// A tick under an off switch is only recorded; nothing is rebuilt.
	if !ext && !f.Extension {
		f.Features = sw.names
		if err := n.savePatchFile(f); err != nil {
			return nil, protocol.NewError(protocol.CodeUnavailable, "cursor-patch.json cannot be saved")
		}
		return featureAnswer(a.Name, f), nil
	}
	if a.On && !n.bridgePatched() {
		return nil, protocol.NewError(protocol.CodeUnavailable, "bridge patch not applied")
	}
	n.setPendingFeatures(sw)
	defer n.clearPendingFeatures()
	if err := n.rebuildLocked(ctx, lk, true, func() error {
		cur, lerr := n.loadPatchFile()
		if lerr != nil {
			return lerr
		}
		cur.Features = append([]string{}, sw.names...)
		cur.Extension = sw.ext
		n.storeFeatureResult(&cur, true)
		return n.savePatchFile(cur)
	}); err != nil {
		return nil, n.featureError(err)
	}
	f, err = n.loadPatchFile()
	if err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "cursor-patch.json cannot be read")
	}
	answer := func(f patchfile.File, restarted bool) map[string]any {
		if ext {
			return extensionAnswer(f, restarted)
		}
		return featureAnswer(a.Name, f)
	}
	written, gone, keyOK := n.bridgeKeySum()
	loaded := restartNames(n.effectiveView(f))
	lk.Release()
	if a.Restart {
		if _, err := n.cursorRestart(ctx, c, nil); err != nil {
			return answer(f, false), err
		}
		if h := n.featureRestartHook(); h != nil {
			h()
		}
		// The restart happened and loaded every feature this write left
		// pending-restart, not only a.Name. Applied is saved under the
		// install lock now, or by the next holder (checkAdapter, apply)
		// when another write holds it; the answer says restarted either
		// way. Without a readable bridge.key nothing ties a later status
		// to this write, so it stays pending-restart.
		if keyOK && !gone {
			n.noteRestarted(loaded, written)
		}
		after, err := n.tryLockAndRecover()
		if err != nil || after == nil {
			ans := answer(f, true)
			if !ext {
				ans["restarted"] = f.Active(a.Name)
			}
			n.recheckAdapter()
			return ans, nil
		}
		defer after.Release()
		if cur, lerr := n.loadPatchFile(); lerr == nil {
			f = cur
		}
	}
	n.recheckAdapter()
	return answer(f, a.Restart), nil
}

// extensionAnswer is cursor.patch.feature's answer for the switch: on or
// off, and whether Cursor was restarted to load it.
func extensionAnswer(f patchfile.File, restarted bool) map[string]any {
	st := "off"
	if f.Extension {
		st = "on"
	}
	return map[string]any{"name": adapters.Extension, "status": st, "restarted": restarted}
}

// featureError is the answer for a feature write that did not happen.
func (n *Node) featureError(err error) error {
	switch {
	case errors.Is(err, featureop.ErrNoOrder):
		return protocol.NewError(protocol.CodeUnavailable, "this Cursor version cannot be resigned")
	case errors.Is(err, featureop.ErrIdentity):
		return protocol.NewError(protocol.CodeUnavailable, "sign identity refused")
	case errors.Is(err, featureop.ErrSign):
		return protocol.NewError(protocol.CodeUnavailable, "resign did not verify")
	case errors.Is(err, featureop.ErrBusy):
		return protocol.NewError(protocol.CodeUnavailable, "busy")
	}
	n.log.Warn("cursor feature not applied", "err", err.Error())
	return protocol.NewError(protocol.CodeUnavailable, "patch not applied")
}

func featureAnswer(name string, f patchfile.File) map[string]any {
	st := featureWord(f, name)
	return map[string]any{"name": name, "status": st, "restarted": st == adapters.FeatureApplied && f.Active(name)}
}

// featureWord is one point's status for the phone and the command line: off
// when not ticked, held when ticked under an off switch, otherwise the
// status the last write saved.
func featureWord(f patchfile.File, name string) string {
	switch {
	case !f.Has(name):
		return adapters.FeatureOff
	case !f.Extension:
		return adapters.FeatureHeld
	}
	if st := f.Status[name]; st != "" {
		return st
	}
	return adapters.FeatureUnsupported
}

func withoutName(names []string, drop string) []string {
	out := make([]string, 0, len(names))
	for _, n := range names {
		if n != drop {
			out = append(out, n)
		}
	}
	return out
}

// patchFeatureView is cursor.status's points, the switch over them and the
// signature word. The points and the switch are nil when cursor-patch.json
// cannot be read.
func (n *Node) patchFeatureView(ctx context.Context) (map[string]string, *bool, string) {
	f, err := n.loadPatchFile()
	if err != nil {
		return nil, nil, "unreadable"
	}
	out := map[string]string{}
	for _, name := range adapters.PublicFeatureNames() {
		out[name] = featureWord(f, name)
	}
	ext := f.Extension
	return out, &ext, n.resignWord(ctx, f, nil)
}

func (n *Node) resignWord(ctx context.Context, f patchfile.File, loadErr error) string {
	if loadErr != nil {
		return "unreadable"
	}
	if n.featureOS() != "darwin" {
		return "off"
	}
	if !f.Resigned && len(n.effectiveView(f).Effective()) == 0 {
		return "off"
	}
	if !featureop.ValidIdentity(f.SignIdentity) {
		return "missing"
	}
	out, err := n.signRun()(ctx, "/usr/bin/security", []string{"find-identity", "-v", "-p", "codesigning"})
	if err != nil {
		return "missing"
	}
	switch featureop.CountQuoted(string(out), f.SignIdentity) {
	case 0:
		return "missing"
	case 1:
		return "ready"
	default:
		return "ambiguous"
	}
}
