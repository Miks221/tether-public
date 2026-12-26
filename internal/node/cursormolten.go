package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/cursor/launch"
	"github.com/Miks221/tether-public/internal/cursor/molten"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc"
	"github.com/Miks221/tether-public/internal/cursor/moltendb"
	"github.com/Miks221/tether-public/internal/protocol"
)

const (
	moltenRecognizeEvery = 5 * time.Second
	moltenLookEvery      = time.Second      // how often the loop looks for a window that came or went
	moltenPollBusy       = 2 * time.Second  // a Molten session is followed, runs, waits or has a queue
	moltenPollIdle       = 15 * time.Second // otherwise
	moltenListedMax      = 500              // sessions taken from one list answer
	moltenChildMax       = 8                // running subagents named on one parent
	moltenSentMax        = moltenListedMax  // remembered sends, so the map cannot grow without a list
	moltenSentKeep       = 15 * time.Minute // drop a remembered send this long after its t0
	moltenOmitPolls      = 3                // polls a busy session may be left out of the list before it goes

	// darwinSocketMax is the longest unix socket path macOS accepts.
	darwinSocketMax = 104

	eventCursorSurface = "cursor.surface" // data: {surface, molten: {control, reason?}}; not stored
)

// moltenCtl is the node's handle on the session library and the daemon of
// the Molten window, and what the daemon last said of its sessions.
type moltenCtl struct {
	mu         sync.Mutex
	reader     *moltendb.Reader
	readerRoot string
	client     *rpc.Client
	clientKey  string // version and root the client was made for

	checked bool
	ok      bool          // the last check: Molten takes writes
	reason  molten.Reason // why it does not
	up      bool          // it took writes at some point (the first time is logged)
	told    moltenTold    // what cursor.surface last said

	listed   bool                     // sess is a list answer read while Molten takes writes
	listedAt time.Time                // when that list was read; a reading older than moltenReadingFresh is not idle
	sess     map[string]daemonSession // replaced whole, never changed in place

	// surfaceHeld: queues held because Molten stopped taking writes. A stop
	// for another reason is not in here, so coming back does not release it.
	surfaceHeld map[string]bool
	// unsupportedNoted: the molten_unsupported queue event already went out.
	unsupportedNoted map[string]bool
	// sent is the last tether send that landed, per session. at is the clock
	// before that send's RPC, and turn is the turn id it returned.
	sent map[string]moltenSendMark

	// choices is the last model a Molten conversation was sent with. The
	// daemon does not keep requestedModel for the next turn.
	choices map[string]moltenChoice
	// prompts is the first prompt of a session tether just opened, shown
	// until the store has a user message. drafts is the assistant text last
	// told to a subscriber, so a follow does not repeat it.
	prompts map[string]string
	drafts  map[string]string
	// follows is the AttachSession reader a tether send opened for a session.
	// It stays up until that turn ends, the daemon ends the stream, the node
	// shuts down, or Molten stops taking writes. A sweep does not open one
	// and does not close one because nobody is watching.
	follows     map[string]*moltenFollow
	followSeq   int64             // order follows were opened, so the oldest can be dropped
	desktopSeen map[string]string // last submit generation; duplicate hooks do not reopen a reader
	// catalog is the last ListModels answer, kept briefly so a send does
	// not ask again while the picker is in use.
	catalog   []moltenModel
	catalogAt time.Time
	// childKey is the last set of running subagents told for a parent, so a
	// poll that did not change them sends nothing. childText is one child's
	// title and latest line, kept while its list timestamp does not move.
	childKey  map[string]string
	childText map[string]childText

	kickOnce sync.Once
	kick     chan struct{}
}

type moltenTold struct {
	surface molten.Surface
	ok      bool
	reason  molten.Reason
}

// daemonSession is what the daemon's list says of one session.
type daemonSession struct {
	gen, ask   bool   // the turn runs; the turn waits for input (it has not ended)
	idle       bool   // status is idle: not running, not waiting, and nothing queued
	turn       string // the turn that has not ended
	outcome    string // how the last finished turn ended
	updated    int64  // unix ms; 0 when not given
	queued     int
	queuedIDs  []string // the daemon's queued turns; cancel checks these, not the count
	hidden     bool     // a subagent's session or a side chat
	parent     string   // the parent session, when this row is a subagent
	side       bool     // a side chat; not a subagent's progress
	omitted    int      // polls in a row whose list left this busy session out
	modelID    string   // modelId, or requestedModel's model id when that is the one set
	modelKV    []moltenKV
	modelMax   bool
	modelKnown bool // this row was read for a model, including when it names none
}

// moltenSub is one subagent still running under a parent, as the phone shows
// it: the title and the latest line from the session store. Neither is logged.
type moltenSub struct {
	ID         string `json:"id"`
	Title      string `json:"title,omitempty"`
	Status     string `json:"status,omitempty"`
	Generating bool   `json:"generating"`
}

type childText struct {
	updated     int64
	title, line string
}

// moltenRoute is where a write to a conversation goes.
type moltenRoute int

const (
	routeGlass    moltenRoute = iota // the workbench bridge, as before Molten
	routeMolten                      // the Molten daemon
	routeReadOnly                    // nowhere: the conversation can only be read
)

// reasonNotImported: the old library's conversation was never imported into
// Molten, which shows Agents now; it stays read-only.
const reasonNotImported = "not-imported"

// moltenChildren is a Cursor control that lists the main process's
// children (*launch.Launcher).
type moltenChildren interface {
	Children(main launch.Process) ([]launch.ProcInfo, error)
}

// moltenBundleHook, when set, replaces the bundle a send resolves a model
// against. Tests use it for a Cursor that cannot name a model. It is nil
// outside those tests.
var moltenBundleHook func(*Node) *adapters.Bundle

// moltenBundle is the bundle of the Cursor version in use.
// A version that cannot be read is not "no Molten": the only registered
// bundle is used, and when several are registered the greatest by
// compareCursorVersion is used (one protocol has to be chosen). Recognition still
// walks every registered spec in that case. version is "" when it cannot be
// read. A known version with no registration is nil.
func (n *Node) moltenBundle() (*adapters.Bundle, string) {
	if moltenBundleHook != nil {
		if b := moltenBundleHook(n); b != nil {
			return b, n.cursorVersionNow()
		}
	}
	version := n.cursorVersionNow()
	regs := adapters.MoltenRegistrations()
	if version != "" {
		for i := range regs {
			if regs[i].Version == version {
				b := regs[i].Bundle
				return &b, version
			}
		}
		return nil, version
	}
	if len(regs) == 0 {
		return nil, ""
	}
	b := regs[len(regs)-1].Bundle
	return &b, ""
}

// moltenProtocolVersion is the version a daemon record is checked against.
// When Cursor's version cannot be read, that is the version of the bundle
// moltenBundle picked.
func moltenProtocolVersion(cursor string) string {
	if cursor != "" {
		return cursor
	}
	regs := adapters.MoltenRegistrations()
	if len(regs) == 0 {
		return ""
	}
	return regs[len(regs)-1].Version
}

// moltenListing: conversations.list and conversation.read know Molten.
func (n *Node) moltenListing() bool {
	b, _ := n.moltenBundle()
	return b != nil && n.cfg.Cursor.MoltenEnabled()
}

// moltenInstallRoot resolves the daemon root for this install and checks
// it. The path is returned even when CheckRootDir refuses it.
func (n *Node) moltenInstallRoot(b *adapters.Bundle) (string, error) {
	home := n.moltenHome()
	if home == "" {
		return "", molten.ErrNoRoot
	}
	root := molten.DefaultRoot(runtime.GOOS, home, b.Surface.Root, n.moltenDataFolder(b.Surface))
	if override := n.moltenOverride(); override != "" {
		var err error
		root, err = molten.CheckOverride(runtime.GOOS, home, b.Surface.Root, override)
		if err != nil {
			return root, err
		}
	}
	if err := molten.CheckRootDir(root); err != nil {
		return root, err
	}
	return root, nil
}

func (n *Node) moltenRoot(b *adapters.Bundle) (string, error) {
	root, err := n.moltenInstallRoot(b)
	if err != nil {
		return "", err
	}
	return root, nil
}

// moltenSocketTooLong: the daemon cannot listen on a socket path past the
// platform's limit, so none is dialed there.
func moltenSocketTooLong(goos, sock string) bool {
	return goos == "darwin" && len(sock) > darwinSocketMax
}

// moltenReader is the session library of the selected root, opened once
// per root; nil with the switch off, without a Molten bundle or a root.
func (n *Node) moltenReader() *moltendb.Reader {
	if !n.cfg.Cursor.MoltenEnabled() {
		return nil
	}
	b, _ := n.moltenBundle()
	if b == nil {
		return nil
	}
	root, err := n.moltenRoot(b)
	if err != nil {
		return nil
	}
	c := &n.mx.ctl
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.reader != nil && c.readerRoot == root {
		return c.reader
	}
	if c.reader != nil {
		_ = c.reader.Close()
		c.reader = nil
	}
	r, err := moltendb.New(root, b.Layout, n.log)
	if err != nil {
		return nil
	}
	c.reader, c.readerRoot = r, root
	return r
}

// moltenClient is the daemon client of the selected root, made once per
// version and root. A root that fails its checks gets none, nor one whose
// socket path is past the platform's limit.
func (n *Node) moltenClient() (*rpc.Client, molten.Reason) {
	b, version := n.moltenBundle()
	if b == nil {
		return nil, molten.ReasonNoSpec
	}
	version = moltenProtocolVersion(version)
	root, err := n.moltenRoot(b)
	if err != nil {
		return nil, molten.ReasonOf(err)
	}
	cfg := rpc.Config{Profile: b.Profile, Root: root, Version: version, Logger: n.log}
	if runtime.GOOS == "windows" {
		user, err := molten.PipeUserName()
		if err != nil {
			return nil, molten.ReasonDaemonMissing
		}
		cfg.Pipe = b.Surface.Root.Address(runtime.GOOS, root, user)
	} else if moltenSocketTooLong(runtime.GOOS, filepath.Join(root, b.Profile.Socket)) {
		return nil, molten.ReasonDaemonMissing
	}
	key := version + "\x00" + root
	c := &n.mx.ctl
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.client != nil && c.clientKey == key {
		return c.client, ""
	}
	if c.client != nil {
		_ = c.client.Close()
		c.client = nil
	}
	cl, err := rpc.New(cfg)
	if err != nil {
		return nil, molten.ReasonNoSpec
	}
	c.client, c.clientKey = cl, key
	return cl, ""
}

func (n *Node) closeMolten() {
	c := &n.mx.ctl
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.reader != nil {
		_ = c.reader.Close()
		c.reader = nil
	}
	if c.client != nil {
		_ = c.client.Close()
		c.client = nil
	}
}

// moltenMain is Cursor's main process and its children's command lines.
// A main process that changed while they were listed is looked up again,
// once.
func (n *Node) moltenMain() (main launch.Process, running bool, cmdlines []string) {
	c := n.cursorCtl()
	lc, _ := c.(moltenChildren)
	for range 2 {
		p, up, err := c.Find()
		if err != nil || !up {
			return launch.Process{}, false, nil
		}
		main, running = p, true
		if lc == nil {
			return main, true, nil
		}
		kids, err := lc.Children(p)
		if errors.Is(err, launch.ErrMainChanged) {
			continue
		}
		if err != nil {
			return main, true, nil
		}
		for _, k := range kids {
			cmdlines = append(cmdlines, k.CmdLine)
		}
		return main, true, cmdlines
	}
	return main, running, nil
}

func (n *Node) statePath() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.historyPathLocked()
}

// moltenSignals reads recognition's three signals now.
func (n *Node) moltenSignals(spec *molten.Spec) molten.Signals {
	var sig molten.Signals
	for _, c := range n.br.list() {
		if c.snapshot().Glass {
			sig.Glass = true
			break
		}
	}
	main, running, kids := n.moltenMain()
	sig.Renderer = molten.HasRenderer(spec, kids)
	start := main.Started
	if running && start.IsZero() {
		start = n.cursorMainStart()
	}
	sig.Log = molten.ReadHint(spec, molten.LogsRoot(runtime.GOOS, n.statePath()), start, running)
	return sig
}

// recognizeMolten recognizes the surface now and keeps it for the exit
// guard and cursor.status. With the switch off, or for a known version
// with no bundle, nothing runs: the guard's own rules hold then. A version
// that cannot be read is recognized against every registered spec; the
// strongest surface wins, in the same order as molten.Recognize.
func (n *Node) recognizeMolten() molten.Recognition {
	if !n.cfg.Cursor.MoltenEnabled() {
		return molten.Recognition{}
	}
	b, version := n.moltenBundle()
	if version != "" && b == nil {
		return molten.Recognition{}
	}
	e := n.mx
	e.mu.Lock()
	pinned, surf := e.pinned, e.surf
	e.mu.Unlock()
	if version != "" {
		if pinned {
			return pinnedRecognition(b.Surface, surf)
		}
		return n.keepRecognition(molten.Recognize(b.Surface, n.moltenSignals(b.Surface)))
	}
	specs, _ := n.moltenSpecs()
	if len(specs) == 0 {
		return molten.Recognition{}
	}
	if pinned {
		spec := specs[0]
		if b != nil && b.Surface != nil {
			spec = b.Surface
		}
		return pinnedRecognition(spec, surf)
	}
	var best molten.Recognition
	rank := -1
	for _, s := range specs {
		rec := molten.Recognize(s, n.moltenSignals(s))
		if r := moltenSurfaceRank(rec.Surface()); r > rank {
			best, rank = rec, r
		}
	}
	return n.keepRecognition(best)
}

// keepRecognition stores rec unless a test has pinned the surface.
func (n *Node) keepRecognition(rec molten.Recognition) molten.Recognition {
	e := n.mx
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.pinned {
		return pinnedRecognition(rec.Spec(), e.surf)
	}
	e.surf, e.surfSet, e.rec = rec.Surface(), true, rec
	return rec
}

// moltenSurfaceRank orders surfaces the way molten.Recognize does:
// renderer, then a Glass window, then a Molten log, then a built-in log.
func moltenSurfaceRank(s molten.Surface) int {
	switch s {
	case molten.SurfaceMolten:
		return 4
	case molten.SurfaceGlass:
		return 3
	case molten.SurfaceMoltenHint:
		return 2
	case molten.SurfaceGlassHint:
		return 1
	default:
		return 0
	}
}

// pinnedRecognition is a recognition that comes to surface s.
func pinnedRecognition(spec *molten.Spec, s molten.Surface) molten.Recognition {
	var sig molten.Signals
	switch s {
	case molten.SurfaceMolten:
		sig.Renderer = true
	case molten.SurfaceGlass:
		sig.Glass = true
	case molten.SurfaceMoltenHint:
		sig.Log = molten.LogHint{Verdict: molten.VerdictMolten, Current: true}
	case molten.SurfaceGlassHint:
		sig.Log = molten.LogHint{Verdict: molten.VerdictBuiltin}
	}
	return molten.Recognize(spec, sig)
}

// lastRecognition is the recognition kept last; unknown before the first.
func (n *Node) lastRecognition(spec *molten.Spec) molten.Recognition {
	e := n.mx
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.pinned || !e.surfSet {
		s := e.surf
		if !e.surfSet {
			s = molten.SurfaceUnknown
		}
		return pinnedRecognition(spec, s)
	}
	return e.rec
}

// moltenAdmit recognizes the surface now and checks the daemon: whether a
// write may go to Molten, and the first reason it may not.
func (n *Node) moltenAdmit(ctx context.Context) (bool, molten.Reason) {
	return n.admitWith(ctx, n.recognizeMolten())
}

// admitWith checks rec, then the daemon. A surface that cannot take writes
// never gets the daemon dialed.
func (n *Node) admitWith(ctx context.Context, rec molten.Recognition) (bool, molten.Reason) {
	a := molten.Admission{Enabled: n.cfg.Cursor.MoltenEnabled(), Seen: rec, DaemonOK: true}
	if ok, why := a.Check(); !ok {
		n.dropMoltenConn()
		return false, why
	}
	a.DaemonOK = false
	cl, why := n.moltenClient()
	switch {
	case cl == nil:
		a.DaemonReason = why
	default:
		err := cl.Ready(ctx)
		if err == nil {
			// Ready reuses a connection that has not yet noticed the peer
			// exit. The socket or pipe is checked on its own; a pid file
			// left behind is not a live daemon.
			err = cl.Endpoint(ctx)
		}
		if err != nil {
			_ = cl.Close()
			a.DaemonReason = molten.Reason(rpc.Reason(err))
			if a.DaemonReason == "" {
				a.DaemonReason = molten.ReasonDaemonMissing
			}
		} else {
			a.DaemonOK = true
		}
	}
	ok, why := a.Check()
	if !ok {
		n.dropMoltenConn()
	}
	return ok, why
}

// dropMoltenConn closes the cached daemon connection. A failed admission
// must not leave it for the next write: its error can still be empty after
// the socket or the pipe has gone.
func (n *Node) dropMoltenConn() {
	c := &n.mx.ctl
	c.mu.Lock()
	cl := c.client
	c.mu.Unlock()
	if cl != nil {
		_ = cl.Close()
	}
}

// moltenRoute decides, right before a write, where a write to conv goes: a
// Molten conversation only to the daemon, and only while Molten takes
// writes (or through the one workbench exception); a conversation of the
// old library is read-only while the Molten window shows Agents. The second
// result says why a write cannot go.
func (n *Node) moltenRoute(ctx context.Context, conv string) (moltenRoute, string) {
	rec := n.recognizeMolten()
	if !n.owned(conv) {
		if rec.Spec() != nil && (rec.Surface() == molten.SurfaceMolten || rec.Surface() == molten.SurfaceMoltenHint) {
			return routeReadOnly, reasonNotImported
		}
		return routeGlass, ""
	}
	if n.glassSubmitOK(conv) {
		return routeGlass, ""
	}
	if ok, why := n.admitWith(ctx, rec); !ok {
		n.noteMoltenControl(ok, why)
		return routeReadOnly, string(why)
	}
	return routeMolten, ""
}

// moltenStep is the loop's work, and what a test runs to see it: recognize,
// check the daemon, tell what changed, list the daemon's sessions.
func (n *Node) moltenStep(ctx context.Context) {
	n.moltenCheck(ctx)
	n.pollMolten(ctx)
	n.moltenFollowStreams(ctx)
}

func (n *Node) moltenCheck(ctx context.Context) {
	ok, why := n.moltenAdmit(ctx)
	n.noteMoltenControl(ok, why)
}

// noteMoltenControl keeps the outcome of a check, logs the control plane
// coming up (first time) and going away, sends cursor.surface when the
// surface or the outcome changed, and drops what the daemon said once it
// no longer takes writes.
func (n *Node) noteMoltenControl(ok bool, why molten.Reason) {
	surface := n.moltenSurface()
	c := &n.mx.ctl
	c.mu.Lock()
	c.checked, c.ok, c.reason = true, ok, why
	if !ok {
		for id := range c.follows {
			c.retireDesktopLocked(id)
		}
	}
	first := ok && !c.up
	c.up = c.up || ok
	lost := !ok && c.told.ok
	now := moltenTold{surface: surface, ok: ok, reason: why}
	changed := c.told != now
	c.told = now
	var dropped map[string]daemonSession
	if !ok && c.listed {
		// Sessions that were running stay until the next successful list,
		// so that list can see the running-to-idle edge and judge the
		// outcome. The list itself is not a current reading.
		dropped = c.sess
		kept := map[string]daemonSession{}
		for id, s := range c.sess {
			if !s.hidden && (s.gen || s.ask) {
				kept[id] = s
			}
		}
		c.sess, c.listed, c.listedAt = kept, false, time.Time{}
	}
	c.mu.Unlock()
	switch {
	case first:
		n.log.Info("molten control plane available")
	case lost:
		n.log.Info("molten control plane unavailable", "reason", string(why))
	}
	if changed {
		data := map[string]any{"surface": surface, "molten": moltenStatusOf(ok, why)}
		if ev, err := protocol.NewEvent(eventCursorSurface, "", n.now().UnixMilli(), data); err == nil {
			n.Hub.Publish(ev)
		}
	}
	if dropped != nil {
		for _, id := range sortedKeys(dropped) {
			if s := dropped[id]; s.gen || s.ask {
				n.EmitData(protocol.EventConversation, id, map[string]any{"type": "cursor_molten", "generating": false})
			}
		}
		n.noteHost(hostCursor)
	}
	if !ok {
		n.moltenControlLost()
		n.moltenDropCards()
	}
}

// pollMolten lists the daemon's sessions while Molten takes writes and
// tells what changed: a turn that started or ended, a session that began
// or stopped waiting for input. A failed list keeps the last one.
func (n *Node) pollMolten(ctx context.Context) {
	b, _ := n.moltenBundle()
	c := &n.mx.ctl
	c.mu.Lock()
	ok, cl := c.ok, c.client
	c.mu.Unlock()
	if !ok || cl == nil || b == nil {
		return
	}
	sess, err := listMolten(ctx, cl, b)
	if err != nil {
		return
	}
	c.mu.Lock()
	if !c.ok || c.client != cl {
		c.mu.Unlock()
		return
	}
	old := c.sess
	merged := mergeMoltenSessions(c.sess, sess, true)
	c.sess, c.listed, c.listedAt = merged, true, n.now()
	for id, f := range c.follows {
		if !f.desktop {
			continue
		}
		s, present := merged[id]
		if !present || s.hidden || old[id].gen && !s.gen && !s.ask || s.turn != "" && f.progress.turn != "" && s.turn != f.progress.turn {
			c.retireDesktopLocked(id)
		}
	}
	n.pruneMoltenSentLocked(c)
	c.mu.Unlock()
	n.moltenRefresh(ctx, cl, b, merged)
	n.tellMolten(old, merged)
	for id := range old {
		if _, still := merged[id]; !still {
			n.dropMoltenMemory(id)
		}
	}
}

// mergeMoltenSessions folds a fresh daemon list into the prior cache. A
// session that was generating or awaiting input keeps that state when the
// new list drops it or says it went idle. A list read for a send never ends
// a busy edge: only the poll judges it. On a poll, an idle row with a named
// outcome ends it, and a session left out of moltenOmitPolls lists in a row
// is gone.
func mergeMoltenSessions(prior, fresh map[string]daemonSession, poll bool) map[string]daemonSession {
	merged := make(map[string]daemonSession, len(fresh)+len(prior))
	for id, s := range fresh {
		if old, ok := prior[id]; ok && (old.gen || old.ask) && !s.gen && !s.ask && (!poll || s.outcome == "") {
			old.omitted = 0
			// Preserve the end edge, not stale desktop rows after a cancel or drain.
			old.queued, old.queuedIDs = s.queued, s.queuedIDs
			old.modelID, old.modelKV, old.modelMax, old.modelKnown = s.modelID, s.modelKV, s.modelMax, s.modelKnown
			merged[id] = old
			continue
		}
		merged[id] = s
	}
	for id, old := range prior {
		if _, ok := merged[id]; ok || old.hidden || (!old.gen && !old.ask) {
			continue
		}
		if poll {
			if old.omitted >= moltenOmitPolls {
				continue
			}
			old.omitted++
		}
		merged[id] = old
	}
	return merged
}

// storeMoltenList keeps a list read for a send or a dispatch, without
// judging turn ends. A session that was generating or waiting stays in the
// cache when this list says it is not, so the next poll still sees that
// edge and can hold an interrupted or failed end. Idle becoming busy, and
// a session that is still busy, are written through. A list read after
// control was lost is not stored: that snapshot is the running sessions
// kept so the next successful poll can see the edge.
func (n *Node) storeMoltenList(cl *rpc.Client, sess map[string]daemonSession) {
	c := &n.mx.ctl
	c.mu.Lock()
	if !c.ok || c.client != cl {
		c.mu.Unlock()
		return
	}
	old := c.sess
	merged := mergeMoltenSessions(old, sess, false)
	c.sess, c.listed, c.listedAt = merged, true, n.now()
	c.mu.Unlock()
	// A send or model read may observe the change before the next poll.
	n.noteMoltenQueues(old, merged)
}

var moltenTurnID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)

// listMolten asks the daemon for every workspace's sessions, archived ones
// left out. An answer without its sessions field has none.
func listMolten(ctx context.Context, cl *rpc.Client, b *adapters.Bundle) (map[string]daemonSession, error) {
	return listMoltenSessions(ctx, cl, b, false)
}

// listMoltenArchived is listMolten with archived sessions included. The poll
// does not use it: a model read does, for a conversation the active list omits.
func listMoltenArchived(ctx context.Context, cl *rpc.Client, b *adapters.Bundle) (map[string]daemonSession, error) {
	return listMoltenSessions(ctx, cl, b, true)
}

func listMoltenSessions(ctx context.Context, cl *rpc.Client, b *adapters.Bundle, archived bool) (map[string]daemonSession, error) {
	l, e := b.List, b.Enums
	var ans map[string]json.RawMessage
	req := map[string]any{l.AllWorkspaces: true, l.IncludeArchived: archived}
	if err := cl.Call(ctx, rpc.ListSessions(), req, &ans); err != nil {
		return nil, err
	}
	var rows []map[string]json.RawMessage
	if raw := ans[l.Sessions]; rawPresent(raw) {
		if err := json.Unmarshal(raw, &rows); err != nil {
			return nil, err
		}
	}
	out := make(map[string]daemonSession, min(len(rows), moltenListedMax))
	for i, row := range rows {
		if i == moltenListedMax {
			break
		}
		id := rawText(row[l.ID])
		if !validConv(id) {
			continue
		}
		status := rawText(row[l.Status])
		ids := rawIDs(row[l.QueuedTurns])
		parent := parentSessionID(row[l.Parent])
		side := rawPresent(row[l.SideChat])
		s := daemonSession{
			gen: status == e.SessionRunning, ask: status == e.SessionAwaitingInput, idle: status == e.SessionIdle,
			outcome: rawText(row[l.LastOutcome]), updated: rawMillis(row[l.UpdatedAt]),
			queued: len(ids), queuedIDs: ids, hidden: parent != "" || side, parent: parent, side: side,
		}
		if t := rawText(row[l.RunningTurn]); (s.gen || s.ask) && moltenTurnID.MatchString(t) {
			s.turn = t
		}
		s.modelID, s.modelKV, s.modelMax, s.modelKnown = moltenListedModel(b, row)
		out[id] = s
	}
	return out, nil
}

// tellMolten sends the events of what changed between two lists, then lets
// the host's flags tell the rest (conversations.changed, counts, activity).
func (n *Node) tellMolten(old, now map[string]daemonSession) {
	n.moltenNoteEnds(old, now)
	b, _ := n.moltenBundle()
	for _, id := range sortedKeys(now) {
		s, o := now[id], old[id]
		if s.hidden {
			if (o.gen || o.ask) && !o.hidden {
				n.EmitData(protocol.EventConversation, id, map[string]any{"type": "cursor_molten", "generating": false})
			}
			continue
		}
		switch {
		case s.gen && (!o.gen || o.turn != s.turn):
			n.noteRan(id)
			n.moltenSawRun(id)
			n.EmitData(protocol.EventConversation, id, map[string]any{"type": "cursor_molten", "generating": true, "running_turn_id": s.turn})
		case (o.gen || o.ask) && !s.gen && !s.ask:
			n.clearMoltenDraft(id)
			data := map[string]any{"type": "cursor_molten", "generating": false, "turn_ended": true}
			// A turn that ends while its subagents still run is not a stop.
			// The daemon's interrupted outcome is how that hand-off is labeled.
			if runningKids(now, id) == 0 {
				if r := outcomeWord(b, s.outcome); r != "" {
					data["reason"] = r
					if r == "interrupted" {
						n.noteMoltenStop(id, o.turn, r)
					}
				}
			}
			n.EmitData(protocol.EventConversation, id, data)
		case o.gen && !s.gen:
			n.EmitData(protocol.EventConversation, id, map[string]any{"type": "cursor_molten", "generating": false})
		}
	}
	for _, id := range sortedKeys(old) {
		if _, ok := now[id]; !ok && !old[id].hidden && (old[id].gen || old[id].ask) {
			n.EmitData(protocol.EventConversation, id, map[string]any{"type": "cursor_molten", "generating": false})
		}
	}
	n.noteMoltenQueues(old, now)
	n.noteMoltenChildren(now)
	n.noteHost(hostCursor)
	n.moltenAfterList(old, now)
}

// noteMoltenQueues tells clients when a session's queued turns changed.
// An unchanged list sends nothing and does not open the session library.
func (n *Node) noteMoltenQueues(old, now map[string]daemonSession) {
	seen := map[string]bool{}
	var changed []string
	for id, s := range now {
		seen[id] = true
		if s.queued > 0 || s.gen || s.ask {
			n.cp.invalidate(hostCursor, id)
		}
		if !sameIDs(old[id].queuedIDs, s.queuedIDs) {
			changed = append(changed, id)
		}
	}
	for id, s := range old {
		if !seen[id] && len(s.queuedIDs) > 0 {
			changed = append(changed, id)
		}
	}
	slices.Sort(changed)
	for _, id := range changed {
		n.emitQueue(id)
	}
}

func sameIDs(a, b []string) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	return slices.Equal(a, b)
}

// outcomeWord is how a turn ended, in tether's words.
func outcomeWord(b *adapters.Bundle, outcome string) string {
	if b == nil {
		return ""
	}
	switch outcome {
	case b.Enums.OutcomeCompleted:
		return "completed"
	case b.Enums.OutcomeInterrupted:
		return "interrupted"
	case b.Enums.OutcomeFailed:
		return "failed"
	}
	return ""
}

// moltenFlags puts what the daemon says of its sessions over the host's
// flags: a turn that waits for input asks, it does not work.
func (n *Node) moltenFlags(out map[string]convFlags) {
	c := &n.mx.ctl
	c.mu.Lock()
	sess, listed := c.sess, c.listed
	c.mu.Unlock()
	if !listed {
		return
	}
	for id, s := range sess {
		if s.hidden { // a subagent or a side chat is not a listed conversation
			continue
		}
		f := out[id]
		f.generating, f.asking = s.gen, s.ask || n.moltenHasLive(id)
		f.background = !f.asking && moltenSubagentGap(s, true)
		if f == (convFlags{}) {
			delete(out, id)
		} else {
			out[id] = f
		}
	}
}

// moltenSessions is the daemon's last list, while Molten takes writes.
func (n *Node) moltenSessions() (map[string]daemonSession, bool) {
	c := &n.mx.ctl
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sess, c.listed
}

// moltenPollEvery is how long the loop waits between two lists.
func (n *Node) moltenPollEvery() time.Duration {
	if n.moltenHasLiveAny() {
		return moltenPollBusy
	}
	c := &n.mx.ctl
	c.mu.Lock()
	following := len(c.follows) > 0
	c.mu.Unlock()
	if following {
		return moltenPollBusy
	}
	sess, listed := n.moltenSessions()
	if !listed || len(sess) == 0 {
		return moltenPollIdle
	}
	ids := make([]string, 0, len(sess))
	for id, s := range sess {
		if s.gen || s.ask || s.queued > 0 {
			return moltenPollBusy
		}
		ids = append(ids, id)
	}
	for _, conv := range n.Queue.Conversations() {
		if _, ok := sess[conv]; ok {
			return moltenPollBusy
		}
		if h := n.queueHostOf(conv); h != nil && h.name == hostCursorMolten {
			return moltenPollBusy
		}
	}
	if n.Hub.WatchingAny(ids) {
		return moltenPollBusy
	}
	return moltenPollIdle
}

func (c *moltenCtl) kicks() chan struct{} {
	c.kickOnce.Do(func() { c.kick = make(chan struct{}, 1) })
	return c.kick
}

// kickMolten asks the loop to recognize again now; it never waits.
func (n *Node) kickMolten() {
	select {
	case n.mx.ctl.kicks() <- struct{}{}:
	default:
	}
}

// moltenWindows says which windows are connected and which are Glass.
func (n *Node) moltenWindows() string {
	var b strings.Builder
	list := n.br.list()
	slices.SortFunc(list, func(x, y *bridgeConn) int { return x.id - y.id })
	for _, c := range list {
		b.WriteString(strconv.Itoa(c.id))
		if c.snapshot().Glass {
			b.WriteByte('g')
		}
		b.WriteByte(' ')
	}
	return b.String()
}

// watchMolten keeps the surface and the daemon's sessions current. It
// recognizes every moltenRecognizeEvery, and at once when a window comes or
// goes or the main process changes; it lists the sessions every
// moltenPollBusy or moltenPollIdle while Molten takes writes.
func (n *Node) watchMolten() {
	defer n.bg.Done()
	t := time.NewTicker(moltenLookEvery)
	defer t.Stop()
	kick := n.mx.ctl.kicks()
	var checked, polled time.Time
	windows, kicked := "", true
	for {
		now := time.Now()
		if w := n.moltenWindows(); kicked || w != windows || now.Sub(checked) >= moltenRecognizeEvery {
			windows, checked, kicked = w, now, false
			n.moltenCheck(n.ctx)
		}
		if now.Sub(polled) >= n.moltenPollEvery() {
			polled = now
			n.pollMolten(n.ctx)
		}
		n.moltenFollowStreams(n.ctx)
		select {
		case <-n.ctx.Done():
			return
		case <-t.C:
		case <-kick:
			polled = time.Time{}
			kicked = true
		}
	}
}

// MoltenStatus is cursor.status's molten: whether Molten's control plane
// takes writes and, when not, the first reason. Root is set when the daemon
// root itself was refused, including when Reason is an earlier condition.
type MoltenStatus struct {
	Control bool   `json:"control"`
	Reason  string `json:"reason,omitempty"`
	Root    string `json:"root,omitempty"`
}

func moltenStatusOf(ok bool, why molten.Reason) MoltenStatus {
	if ok {
		return MoltenStatus{Control: true}
	}
	return MoltenStatus{Reason: string(why)}
}

// moltenRootReason is the admission reason for a refused daemon root.
func (n *Node) moltenRootReason() molten.Reason {
	if !n.cfg.Cursor.MoltenEnabled() {
		return ""
	}
	b, _ := n.moltenBundle()
	if b == nil {
		return ""
	}
	return n.moltenRootReasonOf(b)
}

func (n *Node) moltenRootReasonOf(b *adapters.Bundle) molten.Reason {
	if _, err := n.moltenInstallRoot(b); err != nil {
		return molten.ReasonOf(err)
	}
	return ""
}

// moltenStatus is the surface and the outcome of the last check; before
// the first, what the surface alone says.
func (n *Node) moltenStatus() (string, MoltenStatus) {
	surface := string(n.moltenSurface())
	b, _ := n.moltenBundle()
	var st MoltenStatus
	var rootWhy molten.Reason
	switch {
	case !n.cfg.Cursor.MoltenEnabled():
		st = moltenStatusOf(false, molten.ReasonOff)
	case b == nil:
		st = moltenStatusOf(false, molten.ReasonNoSpec)
	default:
		rootWhy = n.moltenRootReasonOf(b)
		_, prior := molten.Admission{Enabled: true, Seen: n.lastRecognition(b.Surface)}.Check()
		c := &n.mx.ctl
		c.mu.Lock()
		checked, ok, why := c.checked, c.ok, c.reason
		c.mu.Unlock()
		if checked && prior == molten.ReasonDaemonMissing {
			st = moltenStatusOf(ok, why)
		} else {
			st = moltenStatusOf(false, prior)
		}
	}
	if rootWhy == molten.ReasonPeer {
		st.Control = false
		// Peer is the first unmet condition ahead of a missing daemon, a
		// failed handshake and a version mismatch. An earlier condition
		// (the switch, the spec, the surface, a stale log) stays.
		switch molten.Reason(st.Reason) {
		case "", molten.ReasonDaemonMissing, molten.ReasonHandshake, molten.ReasonVersion:
			st.Reason = string(molten.ReasonPeer)
		}
		st.Root = string(molten.ReasonPeer)
	}
	return surface, st
}

// moltenHas reports whether the library at root holds conv.
func moltenHas(b *adapters.Bundle, root, conv string) bool {
	if b == nil || root == "" || !validConv(conv) {
		return false
	}
	fi, err := os.Lstat(filepath.Join(root, b.Surface.Root.Sessions, conv))
	return err == nil && fi.IsDir()
}

// moltenOmitted are conversations the merged list drops instead of keeping
// the old library's row: archived, a subagent's session, a side chat.
// A session both libraries list is merged, not omitted.
func (n *Node) moltenOmitted(ctx context.Context, listed bool) map[string]bool {
	out := map[string]bool{}
	if listed {
		if sess, ok := n.moltenSessions(); ok {
			for id, s := range sess {
				if s.hidden {
					out[id] = true
				}
			}
		}
	}
	r := n.moltenReader()
	if r == nil {
		return out
	}
	ss, err := r.Scan(ctx)
	if err != nil {
		return out
	}
	for _, s := range ss {
		if s.Archived || s.Parent || s.SideChat {
			out[s.ID] = true
		}
	}
	return out
}

// moltenLibrary is the bundle and the selected root, "" without one.
func (n *Node) moltenLibrary() (*adapters.Bundle, string) {
	b, _ := n.moltenBundle()
	if b == nil {
		return nil, ""
	}
	root, err := n.moltenRoot(b)
	if err != nil {
		return b, ""
	}
	return b, root
}

var errNoMoltenLibrary = errors.New("no Molten session library")

// moltenDirRows lists session directory names under root when the session
// library cannot be opened. listed is always false.
func (n *Node) moltenDirRows(b *adapters.Bundle, root string, opt db.ListOptions) ([]db.Conversation, error) {
	dir := filepath.Join(root, b.Surface.Root.Sessions)
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil
	}
	only := map[string]bool{}
	for _, id := range opt.Only {
		only[id] = true
	}
	filter := len(only) > 0
	var rows []db.Conversation
	for _, e := range ents {
		id := e.Name()
		if !validConv(id) || filter && !only[id] {
			continue
		}
		p := filepath.Join(dir, id)
		fi, err := os.Lstat(p)
		if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsDir() {
			continue
		}
		rows = append(rows, db.Conversation{ID: id, Source: "molten", Status: "none"})
	}
	return rows, nil
}

// moltenRows lists the Molten library as list rows: archived sessions,
// subagents and side chats left out (those the daemon names as such, else
// those the record does). listed says the rows carry the daemon's state;
// otherwise what hooks say.
func (n *Node) moltenRows(ctx context.Context, opt db.ListOptions) (rows []db.Conversation, listed bool, err error) {
	b, _ := n.moltenBundle()
	if b == nil {
		return nil, false, errNoMoltenLibrary
	}
	r := n.moltenReader()
	if r == nil {
		root, rootErr := n.moltenInstallRoot(b)
		if root != "" && rootErr != nil && molten.ReasonOf(rootErr) == molten.ReasonPeer {
			rows, err := n.moltenDirRows(b, root, opt)
			return rows, false, err
		}
		return nil, false, errNoMoltenLibrary
	}
	sess, listed := n.moltenSessions()
	records := map[string]moltendb.Session{}
	var daemonAt map[string]int64
	if listed {
		for id, d := range sess {
			if d.updated > 0 {
				if daemonAt == nil {
					daemonAt = make(map[string]int64, len(sess))
				}
				daemonAt[id] = d.updated
			}
		}
	}
	listOnly := opt.Only
	if listed && len(sess) > 0 {
		visible := daemonVisibleSessionIDs(sess)
		c := &n.mx.ctl
		c.mu.Lock()
		sentIDs := make([]string, 0, len(c.sent))
		for id := range c.sent {
			sentIDs = append(sentIDs, id)
		}
		c.mu.Unlock()
		listOnly = intersectSessionIDs(listOnly, unionSessionIDs(visible, sentIDs))
	}
	rows, err = r.List(ctx, moltendb.ListOptions{Limit: opt.Limit, Workspace: opt.Workspace, Only: listOnly, DaemonAt: daemonAt, Hidden: func(s moltendb.Session) bool {
		records[s.ID] = s
		if d, ok := sess[s.ID]; ok {
			return d.hidden
		}
		return s.Parent || s.SideChat
	}})
	if err != nil {
		return nil, false, err
	}
	for i := range rows {
		c := &rows[i]
		s, d := records[c.ID], sess[c.ID]
		c.Source = "molten"
		if !s.Updated && d.updated > 0 {
			c.UpdatedAt = d.updated
		}
		if listed {
			c.Generating, c.Asking, c.RunningTurnID = d.gen, d.ask, d.turn
			c.Status = moltenStatusWord(b, d)
		} else {
			c.Generating = n.Generating(c.ID)
			c.Status = "none"
			if c.Generating {
				c.Status = "generating"
			}
		}
		c.Activity = n.rowActivity(hostCursor, c.ID, c.Generating && !c.Asking)
	}
	return rows, listed, nil
}

func moltenStatusWord(b *adapters.Bundle, d daemonSession) string {
	switch {
	case d.gen:
		return "generating"
	case d.ask:
		return "none"
	}
	switch outcomeWord(b, d.outcome) {
	case "completed":
		return "completed"
	case "interrupted", "failed":
		return "aborted"
	}
	return "none"
}

// moltenListedGenerating reports whether the daemon's last list names a
// visible session as running. That is the generating flag conversations.list
// shows for those sessions.
func (n *Node) moltenListedGenerating() bool {
	sess, listed := n.moltenSessions()
	if !listed {
		return false
	}
	for _, s := range sess {
		if s.gen && !s.hidden {
			return true
		}
	}
	return false
}

// moltenComputerRows are the daemon's queued turns of an owned session, in
// the list's order, with a preview from the session store when it can be
// read. A turn the store has no record of is the daemon's own (a background
// command's wake-up), not a message, and is left out. A refused root or a
// daemon that is not listing yields none, and does not open the store.
func (n *Node) moltenComputerRows(conv string) []cursorQueueRow {
	if n.moltenRootReason() == molten.ReasonPeer || !n.moltenListingNow() {
		return []cursorQueueRow{}
	}
	ids := n.moltenQueuedIDs(conv)
	rows := make([]cursorQueueRow, 0, len(ids))
	var r *moltendb.Reader
	for _, id := range ids {
		if id == "" || len(id) > 128 || len(rows) >= maxCursorQueued {
			continue
		}
		row := cursorQueueRow{ID: id}
		if moltenTurnID.MatchString(id) {
			if r == nil {
				r = n.moltenReader()
			}
			if r != nil {
				text, held := r.HeldTurn(context.Background(), conv, id)
				if !held {
					continue
				}
				row.Preview = terminalText(text)
			}
		}
		rows = append(rows, row)
	}
	return rows
}

// moltenListingNow reports whether the last check let Molten take writes and
// a session list from that check is still the one in hand.
func (n *Node) moltenListingNow() bool {
	c := &n.mx.ctl
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ok && c.listed
}

func (n *Node) moltenQueuedIDs(conv string) []string {
	c := &n.mx.ctl
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.ok || !c.listed {
		return nil
	}
	return append([]string(nil), c.sess[conv].queuedIDs...)
}

// moltenSendMark is one tether send that landed. at is the unix ms before
// its RPC went out. turn is the turn id the daemon returned.
type moltenSendMark struct {
	at   int64
	turn string
}

// noteMoltenSent records that a tether send to conv landed. at is the clock
// before the RPC, not the time the answer was confirmed. A send that did
// not land is not recorded.
func (n *Node) noteMoltenSent(conv, turn string, at int64) {
	if at == 0 {
		return
	}
	c := &n.mx.ctl
	c.mu.Lock()
	if c.sent == nil {
		c.sent = map[string]moltenSendMark{}
	}
	c.sent[conv] = moltenSendMark{at: at, turn: turn}
	n.pruneMoltenSentLocked(c)
	c.mu.Unlock()
}

// clearMoltenSent drops conv's mark only when it is still the one judged,
// the mark whose t0 is at. A newer send written since then stays.
func (n *Node) clearMoltenSent(conv string, at int64) {
	c := &n.mx.ctl
	c.mu.Lock()
	if m, ok := c.sent[conv]; ok && m.at == at {
		delete(c.sent, conv)
	}
	c.mu.Unlock()
}

// pruneMoltenSentLocked drops the oldest marks past the cap. c.mu is held.
// A session missing from the daemon list still keeps its mark until TTL or
// the send shows up in the read.
func (n *Node) pruneMoltenSentLocked(c *moltenCtl) {
	for len(c.sent) > moltenSentMax {
		oldest, at := "", int64(0)
		for id, m := range c.sent {
			if oldest == "" || m.at < at {
				oldest, at = id, m.at
			}
		}
		delete(c.sent, oldest)
	}
}

// markSendPending sets Pending on the latest page when its last user message
// is earlier than t0, the clock before the last tether send. A time at or
// after t0 means the send is in the record: that mark is dropped and the
// page is not pending. A before or after cursor is not judged and does not
// drop the mark. No user message, or a user message without a time, is not
// judged and does not drop the mark. A mark older than moltenSentKeep is
// dropped and the page is not pending. A clear deletes the mark only when
// it is still the one judged. The read does not wait.
func (n *Node) markSendPending(conv string, page *cursorPage, before, after int64) {
	c := &n.mx.ctl
	c.mu.Lock()
	mark, ok := c.sent[conv]
	c.mu.Unlock()
	if !ok || mark.at == 0 {
		return
	}
	if before != 0 || after != 0 {
		return
	}
	at, has := lastUserAt(page.Bubbles)
	if !has || at == 0 {
		return
	}
	if n.now().UnixMilli()-mark.at > moltenSentKeep.Milliseconds() {
		n.clearMoltenSent(conv, mark.at)
		return
	}
	if at >= mark.at {
		n.clearMoltenSent(conv, mark.at)
		return
	}
	page.Pending = true
}

func lastUserAt(bubbles []db.Bubble) (int64, bool) {
	for i := len(bubbles) - 1; i >= 0; i-- {
		if bubbles[i].Role == "user" {
			return bubbles[i].CreatedAt, true
		}
	}
	return 0, false
}

// moltenTurn is the turn of conv the daemon last named as not ended.
func (n *Node) moltenTurn(conv string) string {
	sess, listed := n.moltenSessions()
	if !listed {
		return ""
	}
	return sess[conv].turn
}

// readMolten reads a Molten conversation from one source: its session
// library, else the daemon's transcript (partial), else the old library
// (partial, source glass). A refused daemon root is unavailable before any
// of them is opened.
func (n *Node) readMolten(ctx context.Context, id string, opt db.ReadOptions) (cursorPage, error) {
	if n.moltenRootReason() == molten.ReasonPeer {
		return cursorPage{}, moltenWriteError(string(molten.ReasonPeer))
	}
	var page moltendb.Page
	err := errNoMoltenLibrary
	if r := n.moltenReader(); r != nil {
		page, err = r.Read(ctx, id, opt)
		if errors.Is(err, moltendb.ErrBadID) {
			return cursorPage{}, protocol.NewError(protocol.CodeBadRequest, "invalid conversation id")
		}
		if err != nil && ctx.Err() == nil {
			n.log.Info("molten read fell back", "conversation", id, "kind", moltenReadKind(err))
			page, err = r.ReadTranscript(ctx, id, opt)
		}
	}
	act := n.activityOf(hostCursor, id)
	if err == nil {
		out := cursorPage{Page: page.Page, Source: "molten", Partial: page.Partial, Truncated: page.Truncated,
			Activity: act, RunningTurnID: n.moltenTurn(id), Subagents: n.moltenSubs(id)}
		asks, views := n.moltenPage(id)
		if len(asks) > 0 {
			out.Asks = asks
		}
		if len(views) > 0 {
			out.Interactions = views
		}
		n.markSendPending(id, &out, opt.BeforeRowID, opt.AfterRowID)
		n.showMoltenPrompt(id, &out, opt.BeforeRowID, opt.AfterRowID)
		n.fillMoltenMemory(id, &out)
		if opt.BeforeRowID == 0 && opt.AfterRowID == 0 {
			n.fillMoltenSubagent(ctx, id, &out)
		}
		return out, nil
	}
	if opt.BeforeRowID == 0 && opt.AfterRowID == 0 && n.moltenPrompt(id) != "" &&
		(errors.Is(err, moltendb.ErrNotFound) || errors.Is(err, errNoMoltenLibrary) || errors.Is(err, moltendb.ErrUndecodable)) {
		out := cursorPage{Page: db.Page{Bubbles: []db.Bubble{{Role: "user", Text: n.moltenPrompt(id), CreatedAt: n.now().UnixMilli()}}}, Source: "molten"}
		n.fillMoltenMemory(id, &out)
		return out, nil
	}
	if h, herr := n.history(); herr == nil {
		lp, lerr := h.Read(ctx, id, opt)
		if lerr == nil {
			out := cursorPage{Page: lp, Source: "glass", Partial: true, Activity: act, RunningTurnID: n.moltenTurn(id)}
			n.markSendPending(id, &out, opt.BeforeRowID, opt.AfterRowID)
			n.fillMoltenMemory(id, &out)
			return out, nil
		}
		if errors.Is(lerr, db.ErrBadID) {
			return cursorPage{}, protocol.NewError(protocol.CodeBadRequest, "invalid conversation id")
		}
		// Missing in Molten (or no Molten library) and missing in Glass is not
		// a history outage: the conversation is not on this computer.
		if errors.Is(lerr, db.ErrNotFound) && (errors.Is(err, moltendb.ErrNotFound) || errors.Is(err, errNoMoltenLibrary)) {
			return cursorPage{}, protocol.NewError(protocol.CodeBadRequest, "no such conversation")
		}
	}
	n.log.Warn("molten read failed", "conversation", id, "kind", moltenReadKind(err))
	return cursorPage{}, protocol.NewError(protocol.CodeUnavailable, "conversation history unavailable")
}

func (n *Node) noteMoltenPrompt(id, text string) {
	text = strings.TrimSpace(text)
	if id == "" || text == "" {
		return
	}
	c := &n.mx.ctl
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.prompts == nil {
		c.prompts = map[string]string{}
	}
	if _, ok := c.prompts[id]; !ok && len(c.prompts) >= maxHostMarks {
		for k := range c.prompts {
			delete(c.prompts, k)
			break
		}
	}
	c.prompts[id] = text
}

func (n *Node) moltenPrompt(id string) string {
	c := &n.mx.ctl
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.prompts[id]
}

func (n *Node) clearMoltenPrompt(id string) {
	c := &n.mx.ctl
	c.mu.Lock()
	delete(c.prompts, id)
	c.mu.Unlock()
}

// showMoltenPrompt puts the first prompt on a latest page that does not yet
// hold a user message, and drops it once the store has one.
func (n *Node) showMoltenPrompt(id string, page *cursorPage, before, after int64) {
	if page == nil || before != 0 || after != 0 {
		return
	}
	for _, b := range page.Bubbles {
		if b.Role == "user" && strings.TrimSpace(b.Text) != "" {
			n.clearMoltenPrompt(id)
			return
		}
	}
	text := n.moltenPrompt(id)
	if text == "" {
		return
	}
	page.Bubbles = append([]db.Bubble{{Role: "user", Text: text, CreatedAt: n.now().UnixMilli()}}, page.Bubbles...)
}

// moltenFollowDrafts reads the session store of a generating conversation a
// client is watching and tells that client the assistant text so far. This
// is the live line for a turn tether did not start. A session that already
// has an AttachSession reader is skipped: that stream is the text. A
// conversation nobody is watching is not opened. The same text is not sent
// twice. The text is the last assistant segment of the open turn, so an
// earlier segment is not sent again.
func (n *Node) moltenFollowDrafts(ctx context.Context) {
	sess, listed := n.moltenSessions()
	if !listed {
		return
	}
	var ids []string
	for id, s := range sess {
		if s.gen && !s.hidden {
			ids = append(ids, id)
		}
	}
	if !n.Hub.WatchingAny(ids) {
		return
	}
	r := n.moltenReader()
	if r == nil {
		return
	}
	for _, id := range ids {
		if !n.Hub.WatchingAny([]string{id}) || n.moltenHasFollow(id) {
			continue
		}
		page, err := r.Read(ctx, id, db.ReadOptions{Limit: 20})
		if err != nil {
			continue
		}
		text, trunc := moltenAssistant(page.Bubbles)
		if text == "" || !n.noteMoltenDraft(id, text) {
			continue
		}
		n.EmitData(protocol.EventConversation, id, map[string]any{
			"type": "cursor_molten", "generating": true, "reply": text, "reply_truncated": trunc,
		})
	}
}

// moltenAssistant is the assistant text of the turn that is still open:
// after the last user message. An earlier turn's reply is not it.
func moltenAssistant(bubbles []db.Bubble) (string, bool) {
	lastUser := -1
	for i, b := range bubbles {
		if b.Role == "user" {
			lastUser = i
		}
	}
	if lastUser < 0 {
		return "", false
	}
	for i := len(bubbles) - 1; i > lastUser; i-- {
		b := bubbles[i]
		if b.Role == "assistant" && strings.TrimSpace(b.Text) != "" {
			return b.Text, false
		}
	}
	return "", false
}

func (n *Node) clearMoltenDraft(id string) {
	c := &n.mx.ctl
	c.mu.Lock()
	delete(c.drafts, id)
	c.mu.Unlock()
}

func (n *Node) noteMoltenDraft(id, text string) bool {
	c := &n.mx.ctl
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.drafts == nil {
		c.drafts = map[string]string{}
	}
	if c.drafts[id] == text {
		return false
	}
	if _, ok := c.drafts[id]; !ok && len(c.drafts) >= maxHostMarks {
		for k := range c.drafts {
			delete(c.drafts, k)
			break
		}
	}
	c.drafts[id] = text
	return true
}

// moltenReadKind names a read failure without its text.
func moltenReadKind(err error) string {
	switch {
	case errors.Is(err, moltendb.ErrUndecodable):
		return "undecodable"
	case errors.Is(err, moltendb.ErrNotFound):
		return "not-found"
	case errors.Is(err, errNoMoltenLibrary):
		return "no-library"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "cancelled"
	}
	return "other"
}

func sortedKeys(m map[string]daemonSession) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// runningKids is how many subagents of parent are still running or waiting.
func runningKids(sess map[string]daemonSession, parent string) int {
	n := 0
	for _, s := range sess {
		if s.parent == parent && !s.side && (s.gen || s.ask) {
			n++
		}
	}
	return n
}

// noteMoltenChildren tells a parent when the set of subagents still running
// under it changes. The phone paints that list and drops the parent's live
// line on its own when the parent's turn has ended. A side chat is not one
// of these. Titles and lines are not logged.
func (n *Node) noteMoltenChildren(now map[string]daemonSession) {
	keys := map[string]string{}
	for _, id := range sortedKeys(now) {
		s := now[id]
		if s.parent == "" || s.side || (!s.gen && !s.ask) {
			continue
		}
		bit := id + "|" + strconv.FormatInt(s.updated, 10) + "|"
		if s.gen {
			bit += "g"
		}
		if s.ask {
			bit += "a"
		}
		keys[s.parent] += bit + "\n"
	}
	c := &n.mx.ctl
	c.mu.Lock()
	prev := map[string]string{}
	for id, sig := range c.childKey {
		prev[id] = sig
	}
	c.mu.Unlock()
	parents := map[string]bool{}
	for id := range keys {
		parents[id] = true
	}
	for id := range prev {
		parents[id] = true
	}
	order := make([]string, 0, len(parents))
	for id := range parents {
		order = append(order, id)
	}
	slices.Sort(order)
	for _, id := range order {
		if keys[id] == prev[id] {
			continue
		}
		if s, ok := now[id]; ok && s.hidden {
			continue
		}
		subs := n.subsOf(now, id)
		if subs == nil {
			subs = []moltenSub{}
		}
		c.mu.Lock()
		if c.childKey == nil {
			c.childKey = map[string]string{}
		}
		if keys[id] == "" {
			delete(c.childKey, id)
		} else {
			c.childKey[id] = keys[id]
		}
		c.mu.Unlock()
		n.EmitData(protocol.EventConversation, id, map[string]any{"type": "cursor_molten", "subagents": subs})
	}
}

// moltenSubs is the subagents still running under parent, for a read.
func (n *Node) moltenSubs(parent string) []moltenSub {
	sess, listed := n.moltenSessions()
	if !listed {
		return nil
	}
	return n.subsOf(sess, parent)
}

func (n *Node) subsOf(sess map[string]daemonSession, parent string) []moltenSub {
	ids := make([]string, 0, 4)
	for id, s := range sess {
		if s.parent == parent && !s.side && (s.gen || s.ask) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	if len(ids) > moltenChildMax {
		ids = ids[:moltenChildMax]
	}
	if len(ids) == 0 {
		return nil
	}
	out := make([]moltenSub, 0, len(ids))
	for _, id := range ids {
		title, status := n.childLine(id, sess[id].updated)
		out = append(out, moltenSub{ID: id, Title: title, Status: status, Generating: true})
	}
	return out
}

func (n *Node) childLine(id string, updated int64) (string, string) {
	c := &n.mx.ctl
	c.mu.Lock()
	if c.childText != nil && updated != 0 {
		if got, ok := c.childText[id]; ok && got.updated == updated {
			c.mu.Unlock()
			return got.title, got.line
		}
	}
	c.mu.Unlock()
	r := n.moltenReader()
	if r == nil {
		return "", ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	title := clipRunes(r.SessionTitle(ctx, id), 80)
	var status string
	if page, err := r.Read(ctx, id, db.ReadOptions{Limit: 12}); err == nil {
		for i := len(page.Bubbles) - 1; i >= 0; i-- {
			b := page.Bubbles[i]
			line := ""
			if b.Tool != nil {
				line = b.Tool.Summary
			}
			if line == "" {
				line = b.Text
			}
			line = clipRunes(line, 160)
			if line != "" {
				status = line
				break
			}
		}
	}
	c.mu.Lock()
	if c.childText == nil {
		c.childText = map[string]childText{}
	}
	c.childText[id] = childText{updated: updated, title: title, line: status}
	c.mu.Unlock()
	return title, status
}

func clipRunes(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if n < 2 || len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// parentSessionID is the parent named by a list row's parent object.
func parentSessionID(raw json.RawMessage) string {
	if !rawPresent(raw) {
		return ""
	}
	if id := rawText(raw); validConv(id) {
		return id
	}
	var box map[string]json.RawMessage
	if json.Unmarshal(raw, &box) != nil {
		return ""
	}
	id := rawText(box["parentSessionId"])
	if !validConv(id) {
		return ""
	}
	return id
}

// rawPresent: a JSON value that is there and not null.
func rawPresent(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) > 0 && string(raw) != "null"
}

func rawText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}

func rawLen(raw json.RawMessage) int {
	var a []json.RawMessage
	if json.Unmarshal(raw, &a) != nil {
		return 0
	}
	return len(a)
}

func rawIDs(raw json.RawMessage) []string {
	var a []string
	if json.Unmarshal(raw, &a) != nil {
		return nil
	}
	return a
}

// rawMillis reads a time as unix ms: a number or decimal string of ms (an
// int64 in proto3 JSON), or an RFC 3339 time (a Timestamp); 0 otherwise.
func rawMillis(raw json.RawMessage) int64 {
	var n json.Number
	if json.Unmarshal(raw, &n) == nil {
		if ms, err := n.Int64(); err == nil && ms > 0 && ms <= 1<<53 {
			return ms
		}
		return 0
	}
	s := rawText(raw)
	if ms, err := strconv.ParseInt(s, 10, 64); err == nil {
		if ms > 0 && ms <= 1<<53 {
			return ms
		}
		return 0
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil && t.UnixMilli() > 0 {
		return t.UnixMilli()
	}
	return 0
}

// daemonVisibleSessionIDs are the session ids Cursor's daemon last named in
// ListSessions that are not a subagent session or a side chat.
func daemonVisibleSessionIDs(sess map[string]daemonSession) []string {
	out := make([]string, 0, len(sess))
	for id, d := range sess {
		if !d.hidden {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

func intersectSessionIDs(requested, daemon []string) []string {
	if len(daemon) == 0 {
		return requested
	}
	set := make(map[string]bool, len(daemon))
	for _, id := range daemon {
		set[id] = true
	}
	if len(requested) == 0 {
		return daemon
	}
	out := make([]string, 0, len(requested))
	for _, id := range requested {
		if set[id] {
			out = append(out, id)
		}
	}
	return out
}

func unionSessionIDs(base, extra []string) []string {
	set := make(map[string]struct{}, len(base)+len(extra))
	out := make([]string, 0, len(base)+len(extra))
	for _, id := range base {
		if _, ok := set[id]; ok {
			continue
		}
		set[id] = struct{}{}
		out = append(out, id)
	}
	for _, id := range extra {
		if id == "" {
			continue
		}
		if _, ok := set[id]; ok {
			continue
		}
		set[id] = struct{}{}
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}
