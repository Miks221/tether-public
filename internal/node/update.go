package node

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"runtime"
	"sync"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/update"
)

// updateView is what cursor.status and node.update.check return, and what
// update.changed carries. It is not written to the event store.
type updateView struct {
	Current      string `json:"current"`
	Serial       int64  `json:"serial"`
	Latest       string `json:"latest,omitempty"`
	LatestSerial int64  `json:"latest_serial,omitempty"`
	Available    bool   `json:"available"`
	Auto         bool   `json:"auto"`
	State        string `json:"state"`
	CheckedAt    string `json:"checked_at,omitempty"`
	Error        string `json:"error,omitempty"`
}

// updater is the node's self-update. The check loop starts in Start, so a
// node that is only constructed does not look for a release.
type updater struct {
	n            *Node
	mu           sync.Mutex
	state        string
	auto         bool
	highest      int64
	checkedAt    string
	lastError    string
	latest       string
	latestSerial int64
	available    bool
	base         string
	file         update.File
	pending      *update.Pending
	failed       int64
	tried        int64
	applying     bool
	lastRefresh  time.Time
	pushed       updateView
	havePushed   bool
	exe          string
	run          update.Command
	bases        []string
	poll         time.Duration
	firstWait    time.Duration
	stable       time.Duration
	refreshEvery time.Duration
	checking     bool
	held         string
	waitCancel   context.CancelFunc
	applyGen     int
	pastIdle     bool
}

func newUpdater(n *Node) *updater {
	u := &updater{
		n: n, poll: 5 * time.Second, firstWait: 2 * time.Minute,
		stable: 2 * time.Minute, refreshEvery: time.Minute, state: "idle",
	}
	switch {
	case !n.cfg.Update.On():
		u.state = "disabled"
	case !update.HasKeys():
		u.state = "unsigned-build"
	}
	st, err := update.Load(n.cfg.UpdatePath())
	if err != nil {
		n.log.Warn("update state", "word", "unreadable")
		return u
	}
	u.auto = st.Auto
	u.highest = st.HighestSerial
	u.checkedAt = st.CheckedAt
	u.lastError = st.LastError
	u.pending = st.Pending
	u.failed = st.FailedSerial
	if st.LastError != "" && u.state == "idle" {
		u.state = "failed"
	}
	return u
}

func (n *Node) registerUpdate() {
	n.Handle(string(capability.NodeUpdateCheck), n.updateCheck)
	n.Handle(string(capability.NodeUpdateApply), n.updateApply)
	n.Handle(string(capability.NodeUpdateAuto), n.updateAuto)
}

func (n *Node) updateCheck(_ context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		Refresh bool `json:"refresh"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if a.Refresh {
		n.upd.startRefresh()
	}
	return n.upd.snapshot(), nil
}

func (n *Node) updateApply(_ context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		Wait string `json:"wait"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	wait := 30 * time.Minute
	if a.Wait != "" {
		d, err := time.ParseDuration(a.Wait)
		if err != nil || d < 0 {
			return nil, protocol.NewError(protocol.CodeBadRequest, "wait must be a duration")
		}
		wait = d
	}
	if ok, why := n.upd.beginApply(); !ok {
		if why == "uptodate" {
			return nil, protocol.NewError(protocol.CodeBadRequest, "up to date")
		}
		return n.upd.snapshot(), nil
	}
	go n.upd.apply(n.ctx, wait)
	return n.upd.snapshot(), nil
}

func (n *Node) updateAuto(_ context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		On bool `json:"on"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if err := update.SetAuto(n.cfg.UpdatePath(), a.On); err != nil {
		n.log.Warn("update state", "word", "unreadable")
		return nil, protocol.NewError(protocol.CodeUnavailable, "update state unreadable")
	}
	n.upd.mu.Lock()
	n.upd.auto = a.On
	n.upd.mu.Unlock()
	n.upd.publish()
	if a.On {
		n.upd.maybeAuto(n.ctx)
	}
	return n.upd.snapshot(), nil
}

// watchUpdate checks two minutes after start, then on the configured
// interval, and clears a pending swap after this process has been the new
// serial for two minutes.
func (n *Node) watchUpdate() {
	defer n.bg.Done()
	u := n.upd
	first := time.NewTimer(u.firstWait)
	stable := time.NewTimer(u.stable)
	defer first.Stop()
	defer stable.Stop()
	var tick *time.Ticker
	var tickC <-chan time.Time
	for {
		select {
		case <-n.ctx.Done():
			if tick != nil {
				tick.Stop()
			}
			return
		case <-stable.C:
			u.settle()
		case <-first.C:
			u.startPeriodic()
			every := n.cfg.Update.Every()
			if every <= 0 {
				every = 6 * time.Hour
			}
			tick = time.NewTicker(every)
			tickC = tick.C
		case <-tickC:
			u.startPeriodic()
		}
	}
}

func (u *updater) settle() {
	path := u.n.cfg.UpdatePath()
	st, err := update.Load(path)
	if err != nil || st.Pending == nil || update.CurrentSerial() != st.Pending.Serial {
		return
	}
	ok, err := update.ClearPending(path, st.Pending.Serial, update.Stamp(u.n.now()))
	if err != nil || !ok {
		return
	}
	u.mu.Lock()
	u.pending = nil
	if u.failed == st.Pending.Serial {
		u.failed = 0
	}
	u.mu.Unlock()
	u.n.log.Info("update settled", "serial", st.Pending.Serial)
	u.publish()
}

func (u *updater) startRefresh() {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.quiet() || u.busyLocked() {
		return
	}
	if !u.lastRefresh.IsZero() && u.n.now().Sub(u.lastRefresh) < u.refreshEvery {
		return
	}
	u.lastRefresh = u.n.now()
	u.armCheck()
	go u.runCheck(u.n.ctx)
}

func (u *updater) startPeriodic() {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.quiet() || u.busyLocked() {
		return
	}
	u.armCheck()
	go u.runCheck(u.n.ctx)
}

func (u *updater) quiet() bool {
	return u.state == "disabled" || u.state == "unsigned-build" || !update.HasKeys() || !u.n.cfg.Update.On()
}

func (u *updater) busyLocked() bool {
	return u.applying || u.checking || u.state == "checking" || u.state == "downloading" || u.state == "restarting"
}

// armCheck starts a check without dropping waiting-idle or staged: those
// waits keep their state while latest is refreshed.
func (u *updater) armCheck() {
	if u.state == "waiting-idle" || u.state == "staged" {
		u.held = u.state
	} else {
		u.held = ""
		u.state = "checking"
	}
	u.checking = true
}

func (u *updater) finishCheck(failed bool) {
	u.mu.Lock()
	u.checking = false
	held := u.held
	u.held = ""
	switch {
	case u.state == "downloading" || u.state == "restarting" || u.state == "waiting-idle" || u.state == "staged":
	case held == "waiting-idle" || held == "staged":
		u.state = held
	case failed:
		u.state = "failed"
	default:
		u.state = "idle"
	}
	u.mu.Unlock()
}

func (u *updater) runCheck(ctx context.Context) {
	out, err := update.Check(ctx, u.baseList(), update.Platform(), u.highestSeen(), update.PublisherKeys(), nil)
	word := ""
	if err != nil {
		word = update.WordOf(err)
		if word == "" {
			word = "network"
		}
	}
	if noteErr := update.Note(u.n.cfg.UpdatePath(), out.Highest, update.Stamp(u.n.now()), word); noteErr != nil {
		u.n.log.Warn("update state", "word", "unreadable")
		u.mu.Lock()
		u.lastError = "unreadable"
		u.mu.Unlock()
		u.finishCheck(true)
		u.publish()
		return
	}
	u.mu.Lock()
	if out.Highest > u.highest {
		u.highest = out.Highest
	}
	u.checkedAt = update.Stamp(u.n.now())
	u.lastError = word
	if err != nil {
		host := out.Host
		u.mu.Unlock()
		u.n.log.Info("update check", "word", word, "host", host)
		u.finishCheck(true)
		u.publish()
		return
	}
	u.latest = out.Manifest.Version
	u.latestSerial = out.Manifest.Serial
	u.base = out.Base
	u.file = out.File
	u.available = u.offerLocked(out.Manifest.Serial)
	serial := out.Manifest.Serial
	version := out.Manifest.Version
	host := out.Host
	u.mu.Unlock()
	u.n.log.Info("update check", "version", version, "serial", serial, "host", host)
	u.finishCheck(false)
	u.publish()
	u.maybeAuto(ctx)
}

func (u *updater) offerLocked(latest int64) bool {
	if !newerSerial(latest, update.CurrentSerial()) {
		return false
	}
	if u.pending != nil && latest <= u.pending.Serial {
		return false
	}
	return true
}

func (u *updater) highestSeen() int64 {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.highest
}

func (u *updater) baseList() []string {
	if u.bases != nil {
		return append([]string(nil), u.bases...)
	}
	out := append([]string{}, u.n.cfg.Update.Mirrors...)
	origin := u.n.cfg.Update.URL
	if origin == "" {
		origin = update.DefaultURL()
	}
	if origin != "" {
		out = append(out, origin)
	}
	return out
}

func newerSerial(latest, current int64) bool {
	if current == 0 {
		return latest > 0
	}
	return latest > current
}

func (u *updater) maybeAuto(ctx context.Context) {
	u.mu.Lock()
	serial := u.latestSerial
	skip := !u.auto || serial == 0 || serial == u.failed || serial == u.tried || !u.offerLocked(serial)
	u.mu.Unlock()
	if skip {
		return
	}
	u.startApply(ctx, 30*time.Minute)
}

func (u *updater) startApply(ctx context.Context, wait time.Duration) {
	if ok, _ := u.beginApply(); ok {
		go u.apply(ctx, wait)
	}
}

// beginApply claims the single apply. why is "uptodate" when there is
// nothing newer, and "" when one is already running. waiting-idle and
// staged allow a newer serial to replace the one that is already on disk.
func (u *updater) beginApply() (bool, string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.state == "disabled" || u.state == "unsigned-build" {
		return false, u.state
	}
	waiting := u.state == "waiting-idle" || u.state == "staged"
	if u.checking || u.state == "checking" || u.state == "downloading" || u.state == "restarting" {
		return false, ""
	}
	if !waiting && u.applying {
		return false, ""
	}
	if !u.available || u.base == "" || u.file.Name == "" {
		if waiting {
			return false, ""
		}
		return false, "uptodate"
	}
	if waiting {
		if u.pending == nil || u.pending.Serial == update.CurrentSerial() || u.latestSerial <= u.pending.Serial {
			return false, ""
		}
	}
	if u.state == "staged" {
		u.pastIdle = true
	}
	if !waiting {
		u.pastIdle = false
	}
	if u.waitCancel != nil {
		u.waitCancel()
		u.waitCancel = nil
	}
	u.applying = true
	u.applyGen++
	u.tried = u.latestSerial
	u.state = "downloading"
	return true, ""
}

func (u *updater) apply(ctx context.Context, wait time.Duration) {
	u.mu.Lock()
	gen := u.applyGen
	u.mu.Unlock()
	var cancel context.CancelFunc
	defer func() {
		if cancel != nil {
			cancel()
		}
		u.mu.Lock()
		if u.applyGen == gen {
			u.applying = false
			u.waitCancel = nil
		}
		u.mu.Unlock()
	}()
	exe, err := u.exePath()
	if err != nil {
		u.failApply("probe")
		return
	}
	u.mu.Lock()
	if u.applyGen != gen {
		u.mu.Unlock()
		return
	}
	keepPrev := u.pending != nil && u.pending.Serial != update.CurrentSerial()
	base, file, serial, ver := u.base, u.file, u.latestSerial, u.latest
	u.mu.Unlock()
	err = update.Apply(ctx, update.ApplyRequest{
		Exe: exe, Base: base, File: file, Serial: serial, Version: ver,
		From: u.n.version, State: u.n.cfg.UpdatePath(),
		Identity: u.n.cfg.Update.CodesignIdentity, Run: u.run,
		KeepPrev: keepPrev,
	})
	if err != nil {
		word := update.WordOf(err)
		if word == "" {
			word = "bad-download"
		}
		u.n.log.Warn("update apply", "word", word, "serial", serial)
		u.failApply(word)
		u.mu.Lock()
		staged := u.applyGen == gen && u.pending != nil && u.pending.Serial != update.CurrentSerial()
		u.mu.Unlock()
		if !staged {
			return
		}
		wait = 0
	} else {
		u.mu.Lock()
		if u.applyGen != gen {
			u.mu.Unlock()
			return
		}
		u.pending = &update.Pending{Serial: serial, FromVersion: ver}
		u.available = u.offerLocked(u.latestSerial)
		u.lastError = ""
		u.mu.Unlock()
	}
	u.mu.Lock()
	if u.applyGen != gen {
		u.mu.Unlock()
		return
	}
	u.applying = false
	if u.pastIdle {
		u.state = "staged"
	} else if u.state != "staged" {
		u.state = "waiting-idle"
	}
	var waitCtx context.Context
	waitCtx, cancel = context.WithCancel(ctx)
	u.waitCancel = cancel
	u.mu.Unlock()
	u.publish()
	if !u.waitIdle(waitCtx, wait, gen) {
		return
	}
	u.mu.Lock()
	if u.applyGen != gen {
		u.mu.Unlock()
		return
	}
	u.state = "restarting"
	u.mu.Unlock()
	u.publish()
	u.n.restartForUpdate()
}

func (u *updater) failApply(word string) {
	if err := update.Note(u.n.cfg.UpdatePath(), 0, update.Stamp(u.n.now()), word); err != nil {
		u.n.log.Warn("update state", "word", "unreadable")
	}
	u.mu.Lock()
	u.lastError = word
	if u.pending != nil && u.pending.Serial != update.CurrentSerial() {
		u.state = "staged"
	} else {
		u.state = "failed"
	}
	u.mu.Unlock()
	u.publish()
}

func (u *updater) exePath() (string, error) {
	if u.exe != "" {
		return u.exe, nil
	}
	if u.n.exit != nil {
		return "", os.ErrNotExist
	}
	return update.CurrentExe()
}

func (u *updater) waitIdle(ctx context.Context, wait time.Duration, gen int) bool {
	deadline := time.Now().Add(wait)
	step := u.poll
	if step <= 0 {
		step = 5 * time.Second
	}
	u.mu.Lock()
	afterDeadline := u.pastIdle
	u.mu.Unlock()
	for {
		u.mu.Lock()
		if u.applyGen != gen {
			u.mu.Unlock()
			return false
		}
		u.mu.Unlock()
		hard, soft := u.n.updateBusy()
		if afterDeadline {
			if !hard {
				return true
			}
		} else if !hard && !soft {
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		if !afterDeadline && (wait == 0 || time.Until(deadline) <= 0) {
			afterDeadline = true
			u.mu.Lock()
			u.pastIdle = true
			if u.state == "waiting-idle" {
				u.state = "staged"
			}
			u.mu.Unlock()
			u.publish()
			continue
		}
		sleep := step
		if !afterDeadline {
			remain := time.Until(deadline)
			if remain <= 0 {
				continue
			}
			if remain < sleep {
				sleep = remain
			}
		}
		timer := time.NewTimer(sleep)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
}

func (u *updater) snapshot() updateView {
	u.mu.Lock()
	defer u.mu.Unlock()
	v := updateView{
		Current: u.n.version, Serial: update.CurrentSerial(),
		Latest: u.latest, LatestSerial: u.latestSerial, Available: u.offerLocked(u.latestSerial),
		Auto: u.auto, State: u.state, CheckedAt: u.checkedAt, Error: u.lastError,
	}
	if v.State == "" {
		v.State = "idle"
	}
	return v
}

func (u *updater) publish() {
	view := u.snapshot()
	u.mu.Lock()
	if u.havePushed && reflect.DeepEqual(view, u.pushed) {
		u.mu.Unlock()
		return
	}
	u.pushed = view
	u.havePushed = true
	u.mu.Unlock()
	ev, err := protocol.NewEvent(protocol.EventUpdateChanged, "", u.n.now().UnixMilli(), map[string]any{"update": view})
	if err != nil {
		return
	}
	u.n.Hub.Publish(ev)
}

// updateBusy splits host generation (soft) from tether's own in-flight
// work (hard). Restarting the node does not interrupt generation in the
// hosts; it must not cut a popped queue item, a host send, a deeplink, a
// new-conversation create, Cursor creating, an account switch, a Cursor
// patch apply, a plugin job, or an approval replay. Waiting for an answer
// does not count.
func (n *Node) updateBusy() (hard, soft bool) {
	n.mu.Lock()
	hard = n.busyOps > 0 || n.creates > 0
	n.mu.Unlock()
	if !hard && n.patching.Load() > 0 {
		hard = true
	}
	if !hard && accountBusy() {
		hard = true
	}
	if !hard && n.hq != nil && n.hq.inFlight() {
		hard = true
	}
	if !hard && n.br != nil && n.br.creating() {
		hard = true
	}
	if !hard && n.plugins != nil && n.plugins.Busy() {
		hard = true
	}
	sum := n.hostSummary()
	for _, id := range hostIDs {
		if sum[id].Generating > 0 {
			soft = true
			break
		}
	}
	return hard, soft
}

func (n *Node) beginBusy() {
	n.mu.Lock()
	n.busyOps++
	n.mu.Unlock()
}

func (n *Node) endBusy() {
	n.mu.Lock()
	if n.busyOps > 0 {
		n.busyOps--
	}
	n.mu.Unlock()
}

func (n *Node) beginCreate() {
	n.mu.Lock()
	n.creates++
	n.mu.Unlock()
}

func (n *Node) endCreate() {
	n.mu.Lock()
	if n.creates > 0 {
		n.creates--
	}
	n.mu.Unlock()
}

// restartForUpdate leaves this process. A test's Exit runs instead. A
// node the daemon started exits 78 so the daemon can re-exec; a node
// started on its own re-execs itself and does not roll back.
func (n *Node) restartForUpdate() {
	if n.exit != nil {
		n.exit(update.ExitRestart)
		return
	}
	if os.Getenv("TETHER_SUPERVISED") == "1" {
		os.Exit(update.ExitRestart)
	}
	exe, err := n.upd.exePath()
	if err != nil || update.Replace(exe, os.Args, os.Environ()) != nil {
		os.Exit(update.ExitRestart)
	}
	if runtime.GOOS == "windows" {
		os.Exit(0)
	}
}

func (n *Node) noteSeen(id string) {
	if id == "" {
		return
	}
	n.seenMu.Lock()
	defer n.seenMu.Unlock()
	if n.seen == nil {
		n.seen = map[string]time.Time{}
	}
	if _, ok := n.seen[id]; !ok && len(n.seen) >= 1024 {
		for k := range n.seen {
			delete(n.seen, k)
			break
		}
	}
	n.seen[id] = n.now()
}

func (n *Node) lastSeen(id string) (time.Time, bool) {
	n.seenMu.Lock()
	defer n.seenMu.Unlock()
	t, ok := n.seen[id]
	return t, ok
}
