// Package node is the device daemon: it takes hook events, keeps the event
// stream, dispatches whitelisted actions and serves the loopback entry
// (hooks, CLI, patch bridge; token auth) and the tailnet entry.
package node

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Miks221/tether-public/internal/accounts"
	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/cursor/hooks"
	"github.com/Miks221/tether-public/internal/cursor/launch"
	"github.com/Miks221/tether-public/internal/cursoracct"
	"github.com/Miks221/tether-public/internal/cursorhold"
	"github.com/Miks221/tether-public/internal/events"
	"github.com/Miks221/tether-public/internal/fsutil"
	"github.com/Miks221/tether-public/internal/kiroacct"
	"github.com/Miks221/tether-public/internal/node/local"
	"github.com/Miks221/tether-public/internal/notice"
	"github.com/Miks221/tether-public/internal/passkey"
	"github.com/Miks221/tether-public/internal/plugin"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/queue"
	"github.com/Miks221/tether-public/internal/suggest"
	"github.com/Miks221/tether-public/internal/usage"
)

// Options carries the process-level dependencies of a node.
type Options struct {
	Version   string
	Logger    *slog.Logger
	Now       func() time.Time
	Restarted string // set by the daemon: why the previous node stopped (exit | stale | start-failed)
	// RelayBase is where the relay entry dials instead of wss://<host>
	// (tests only).
	RelayBase string
	// Plugin timings and host fakes. Zero values use the design defaults.
	// Tests set Info and Apply so a plugin never touches a real Cursor.
	PluginSync    time.Duration
	PluginIdle    time.Duration
	PluginBackoff time.Duration
	PluginInfo    plugin.InfoFunc
	PluginApply   plugin.ApplyFunc
	PluginAdd     plugin.AddFunc
	// Exit replaces os.Exit. Tests set it so an update never leaves the test.
	Exit func(int)

	relayBackoffMin time.Duration // the relay entry's first wait between attempts; tests only
}

const defaultHeartbeat = 5 * time.Second

// Caller describes who invoked an action.
type Caller struct {
	Remote bool        // came through a remote entry (already verified)
	Device string      // remote device id
	Entry  string      // the remote entry: entryTailnet or entryRelay; "" for the loopback entry
	Sub    func() *Sub // the calling connection's subscription, created on first use; nil for one-shot calls
	Share  string      // the conversation share a guest joined; empty for a paired device
}

// Handler executes one action. args is never empty (defaults to {}).
type Handler func(ctx context.Context, c Caller, args json.RawMessage) (any, error)

type route struct {
	fn        Handler
	localOnly bool // internal actions such as pair.issue; never reachable remotely
}

// Node is one running device daemon.
type Node struct {
	cfg     config.Node
	version string
	log     *slog.Logger
	now     func() time.Time
	started time.Time

	Events *events.Store
	Hub    *Hub
	Queue  *queue.Store

	routesMu sync.RWMutex
	routes   map[string]route

	dispatchMu     sync.Mutex // one dispatch decision at a time
	dispatchSettle time.Duration
	idleGrace      time.Duration   // after the idle report that ends a turn, before its queue is tried
	newChatDelay   time.Duration   // after opening a workspace, before the deeplink
	cards          []adapters.Rule // node.toml [[cursor.cards]], checked before the adapter's table

	mu             sync.Mutex
	generating     map[string]bool
	hookRuns       map[string]*hookRun
	workspaces     map[string]string
	hist           History
	reader         *db.Reader  // opened by history(); closed with the node
	readerFile     os.FileInfo // the state.vscdb reader opened: a file replaced since gets a new reader
	histErr        error       // last open failure, reused until histRetry
	histRetry      time.Time
	cursorHold     cursorhold.Hold // the maintenance hold (cursorhold.go); zero when none
	cursorHoldMu   sync.Mutex      // orders hold, release and expiry with their file
	histKick       chan struct{}   // asks followHistory to look again (Cursor started, hold ended)
	transcriptRoot string          // tests: where cited agent transcripts are looked up; empty uses ~/.cursor/projects
	// cursorSettingsPath, when set, is the Cursor user settings file to read
	// instead of the one in the user's home. Tests set it. The file is only read.
	// cursorSettingsPinned selects that path even when it is empty, so a test
	// does not read the machine's settings file.
	cursorSettingsPath   string
	cursorSettingsPinned bool
	// moltenModesPinned selects moltenModesFile as the run-modes file, including
	// an empty path that means the file is absent. Tests pin it so the owner's
	// home is not read.
	moltenModesPinned bool
	moltenModesFile   string
	moltenMem         moltenMem    // answered Molten questions and per-turn stop marks
	org               origins      // which agent conversation started a conversation (origin.go)
	orr               originRoutes // where the cards of those conversations went (origin_deliver.go)

	br                     *bridges
	snd                    Sender
	dispatchFailures       map[string]string // last failed queue item and reason, for warning deduplication
	dispatch               map[string]*dispatchState
	uiGenerating           map[string]bool              // adapter view, per conversation
	uiActive               string                       // conversation in front, as the adapter reports it
	windowRuns             map[int]*windowRun           // what each connected window says runs in it, by bridge connection (runs.go)
	sidebarView            map[string]string            // the windows' sidebars merged, as of the last report that said (cursorsidebar.go)
	rosterAt               time.Time                    // when a window last came or went
	rosterSettle           time.Duration                // after that, before the windows' word is the whole story
	runEnded               map[string]time.Time         // conversations no window names as running any more, and since when (for runSettle)
	hookAt                 map[string]time.Time         // when the latest busy hook of each conversation came
	turns                  map[string]*turnView         // what windows have shown of each conversation's turns
	resumes                map[string]int               // automatic network recoveries in the current turn
	ranAt                  map[string]time.Time         // when each conversation was last seen running or sent to (autoresume.go)
	ar                     *autoResume                  // the auto-resume switch and its attempts (autoresume.go, policy.go)
	sub                    *subagentSwitch              // the subagent models switch and what each window was told (subagents.go)
	mx                     *moltenExitState             // what the Molten exit guard has looked up (cursormolten_exit.go)
	logins                 webLogins                    // Cursor web logins waiting for approval (accountlogin.go)
	moltenLoginMu          sync.Mutex                   // one cursor or molten login begin at a time; watches do not take it (accountlogin.go)
	loginWeb               *cursoracct.Client           // tests: the login endpoints; nil is Cursor's
	loginEvery             time.Duration                // tests: how often a window login is checked; 0 is 1 s
	loginGrace             time.Duration                // tests: how long a window login waits for a new email; 0 is 10 s
	hotEmailLimit          time.Duration                // tests: how long a hot switch waits for the email to leave the old value; 0 is 10 s
	loginWindow            time.Duration                // tests: how long a window login stays pending; 0 is 15 min
	moltenBeginWait        time.Duration                // tests: begin round-trip limit; 0 is moltenBeginLimit
	moltenPollWait         time.Duration                // tests: state and cancel round-trip limit; 0 is moltenPollLimit
	moltenBeginTimeoutHook func()                       // tests: a begin hit its own deadline, before that connection is closed; must not take moltenLoginMu or Fail the test
	loginLauncher          cursoracct.Launcher          // tests: the desktop process; nil uses the node's launcher
	accountSwitchTap       func(accounts.SwitchOptions) // uicheck: each account.switch body
	accountSwitchErr       error                        // tests: the next account.switch returns this, once
	accountSwitchRes       any                          // tests: the next account.switch returns this result, once
	loginWindowHook        func()                       // tests: after a cursor or molten route is chosen, before that begin; must not take moltenLoginMu
	loginExpectHook        func(context.Context)        // tests: a window login saw another email, before it settles; the context is the watch's
	policyFileMu           sync.Mutex                   // one write of policy.json at a time
	execution              executionPolicy
	holds                  map[string]hold      // queues that wait for a person, per conversation
	holdMu                 sync.Mutex           // keeps a stop hold and its mark next to the queue in step
	sendLines              map[string]*sendLine // direct sends in flight or waiting, per conversation
	answering              map[string]bool      // Cursor questions an answer is on its way to (conversation \x00 tool call)
	busyPolls              map[string]bool      // conversations a pollBusy runs for
	policyMu               sync.Mutex           // interrupt policy decisions and presses run one at a time
	termsMu                sync.Mutex
	termsAttempts          map[BridgeHello]map[string]bool // card ids clicked once per window; survives reconnect until a complete report shows the card gone or a window registers while no window of that run of Cursor is connected

	restarted      string
	heartbeatEvery time.Duration
	heartbeatFails bool // the last heartbeat could not be written; only the beat goroutine touches it

	codex  *codexHost
	molten *moltenHub
	kiro   *kiroHost
	dsh    *dshHost
	ag     *agHost
	claude *claudeHost
	hq     *hostQueue   // the queue of Codex, Kiro, DSH and Antigravity conversations (hostqueue.go)
	att    *attachStore // pictures devices upload for their sends (attach.go); nil when its directory cannot be used
	act    *activityStore
	lists  *hostLists // what the node last told of each host's conversations (activity.go)

	cur            Cursor
	restartDesktop func(context.Context, string) (launch.Process, error)
	cursorPoll     time.Duration
	launchBackoff  time.Duration
	cursorKnown    bool
	cursorRunning  bool
	cursorPID      int
	cursorStarted  time.Time // the main process's own start, when the probe knows it (to the second on macOS and Linux)
	cursorSince    time.Time // when the node last saw Cursor come up
	launchedAt     time.Time // last launch by this node
	elevated       bool      // the process holds an administrator token; set by Start

	adapter     adapterCheck   // last check of the install; guarded by mu
	adapterKick chan struct{}  // asks watchAdapter for another check
	patchMu     sync.Mutex     // one cursor.patch at a time
	patching    atomic.Int32   // cursor.patch apply / rebuild in flight (update.go)
	bg          sync.WaitGroup // watchAdapter; Close waits for it

	rem           *remote        // tailnet entry: roster, nonces, pairing codes
	acct          *accountRoster // the account roster in the pool (roster.go)
	cf            *confirmNode   // confirmation requests and Web Push (confirm.go)
	notices       *notice.Store  // read-only notices (notice.go)
	ap            *approvalGate  // sensitive-change approvals (approval.go)
	cp            *convPushes    // pushes about conversations (convpush.go)
	pk            *passkey.Store // passkeys that approve new devices (passkey.go)
	shares        *shareStore    // one-conversation share links; guests live here, not in the roster
	relay         *relayOut      // relay entry; nil without node.toml [relay]
	relayMu       sync.RWMutex   // guards relay; watchers and tests share it
	mail          *mailNode      // the mailbox client; nil without node.toml [mail] (mail.go)
	plugins       *plugin.Manager
	pluginSync    time.Duration
	pluginIdle    time.Duration
	pluginBackoff time.Duration
	pluginInfo    plugin.InfoFunc
	pluginApply   plugin.ApplyFunc
	pluginAdd     plugin.AddFunc
	loadsMu       sync.Mutex
	loads         []pageLoad    // the last page-load reports (client.metrics), oldest first
	tailnetRetry  time.Duration // wait between attempts to bind listen.tailnet
	remoteIdle    time.Duration // a session without a verified request this long after hello (or its transport's start) is closed
	remotePing    time.Duration // between a session's revocation checks and pings

	token     string
	localLn   net.Listener
	srvMu     sync.Mutex
	servers   []*http.Server
	closeOnce sync.Once

	ctx    context.Context // background work; cancelled by Close
	cancel context.CancelFunc

	usageMu     sync.Mutex
	usageSaveMu sync.Mutex
	usageSlots  map[string]*usageSlot
	usageFetch  map[string]func(context.Context) usage.Report
	usageKiro   *kiroacct.Stores // tests inject a desktop login; production uses DefaultStores
	upd         *updater
	exit        func(int)
	creates     int // new-chat calls in flight (update.go)
	busyOps     int // sends and new chats in flight that hosts have not marked yet (update.go)
	seenMu      sync.Mutex
	seen        map[string]time.Time // last verified request per device; not stored

	suggestCall func(ctx context.Context, in suggest.Input) ([]string, error) // tests replace the model
	suggests    suggestBox
}

// New prepares a node; nothing listens until Start.
func New(cfg config.Node, opt Options) (*Node, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	cards, err := compileCards(cfg.Cursor.Cards)
	if err != nil {
		return nil, err
	}
	if opt.Logger == nil {
		opt.Logger = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	store, err := events.Open(cfg.EventsDir(), events.Options{Now: opt.Now})
	if err != nil {
		return nil, err
	}
	q, err := queue.Open(cfg.QueueDir())
	if err != nil {
		return nil, err
	}
	n := &Node{
		cfg: cfg, version: opt.Version, log: opt.Logger, now: opt.Now, started: opt.Now(), cards: cards,
		Events: store, Hub: NewHub(), Queue: q, routes: map[string]route{},
		generating: map[string]bool{}, workspaces: map[string]string{},
		dispatch: map[string]*dispatchState{}, uiGenerating: map[string]bool{}, turns: map[string]*turnView{}, dispatchSettle: defaultDispatchSettle, idleGrace: defaultIdleGrace,
		resumes: map[string]int{}, holds: map[string]hold{}, sendLines: map[string]*sendLine{}, adapterKick: make(chan struct{}, 1), histKick: make(chan struct{}, 1),
		windowRuns: map[int]*windowRun{}, rosterSettle: defaultRosterSettle, runEnded: map[string]time.Time{}, hookAt: map[string]time.Time{},
		ranAt: map[string]time.Time{}, ar: newAutoResume(), sub: newSubagentSwitch(), mx: &moltenExitState{},
	}
	n.mx.cards.gone = func(conv, id string) { n.askGone(hostCursor, conv, id) }
	n.loadHolds()
	n.loadPolicy()
	n.ctx, n.cancel = context.WithCancel(context.Background())
	l := launch.New(launch.Options{Executable: cfg.Cursor.Executable, Workspaces: cfg.Cursor.Workspaces, DebugPort: cfg.Cursor.DebugPort})
	l.SetGate(n.launchGate)
	n.cur = l
	n.loadCursorHold()
	n.cursorPoll, n.launchBackoff = defaultCursorPoll, defaultLaunchBackoff
	n.restarted, n.heartbeatEvery = opt.Restarted, defaultHeartbeat
	n.newChatDelay, n.tailnetRetry, n.remoteIdle, n.remotePing = defaultNewChatDelay, defaultTailnetRetry, defaultRemoteIdle, defaultRemotePing
	n.br = newBridges(n)
	n.molten = newMoltenHub(n)
	n.snd = n.br
	n.codex = newCodexHost(cfg.Codex, opt.Now())
	n.kiro = newKiroHost(cfg.Kiro)
	n.dsh = newDSHHost(cfg.DSH)
	n.ag = newAGHost(cfg.Antigravity)
	n.kiro.beginBusy, n.kiro.endBusy = n.beginBusy, n.endBusy
	n.dsh.beginBusy, n.dsh.endBusy = n.beginBusy, n.endBusy
	n.ag.beginBusy, n.ag.endBusy = n.beginBusy, n.endBusy
	n.hq = newHostQueue()
	if n.att, err = newAttachStore(cfg.UploadsDir(), opt.Now); err != nil {
		n.log.Warn("picture uploads unavailable", "err", err.Error())
		n.att = nil
	}
	n.act, n.lists, n.cp = newActivityStore(), newHostLists(), newConvPushes()
	if n.rem, err = newRemote(n); err != nil {
		n.cancel()
		return nil, err
	}
	if cfg.Relay.URL != "" {
		r := newRelayOut(n, n.rem.id, opt.RelayBase)
		if opt.relayBackoffMin > 0 {
			r.backoffMin = opt.relayBackoffMin
		}
		n.setRelay(r)
	}
	n.HandleLocal("relay.reconnect", n.relayReconnect)
	n.registerHistory()
	n.registerCursor()
	n.registerQueue()
	n.registerAttach()
	n.registerNewChat()
	n.registerFSFind()
	n.registerControl()
	n.registerModels()
	n.registerCursorAsks()
	n.registerWindowTools()
	n.registerCursorHold()
	n.registerInterrupts()
	n.registerMoltenSend()
	n.registerPolicy()
	n.registerExecution()
	n.registerUsage()
	n.registerSuggest()
	n.registerRemote()
	n.registerRoster()
	n.registerCodex()
	n.registerKiro()
	n.registerDSH()
	n.registerAntigravity()
	n.registerClaude()
	n.registerDesktopRestarts()
	n.registerMetrics()
	n.registerAccounts()
	if err := n.registerConfirm(); err != nil {
		return nil, err
	}
	if err := n.registerNotice(); err != nil {
		return nil, err
	}
	if err := n.registerApproval(); err != nil {
		return nil, err
	}
	if err := n.registerPasskeys(); err != nil {
		return nil, err
	}
	if err := n.registerShares(); err != nil {
		return nil, err
	}
	n.registerMail()
	n.exit = opt.Exit
	n.upd = newUpdater(n)
	n.registerUpdate()
	n.registerDeviceRemote()
	n.pluginSync, n.pluginIdle, n.pluginBackoff = opt.PluginSync, opt.PluginIdle, opt.PluginBackoff
	n.pluginInfo, n.pluginApply, n.pluginAdd = opt.PluginInfo, opt.PluginApply, opt.PluginAdd
	if err := n.registerPlugins(); err != nil {
		n.cancel()
		return nil, err
	}
	return n, nil
}

// Handle registers an action handler.
func (n *Node) Handle(action string, fn Handler) {
	n.routesMu.Lock()
	defer n.routesMu.Unlock()
	n.routes[action] = route{fn: fn}
}

// HandleLocal registers an internal action only the loopback entry may call.
func (n *Node) HandleLocal(action string, fn Handler) {
	n.routesMu.Lock()
	defer n.routesMu.Unlock()
	n.routes[action] = route{fn: fn, localOnly: true}
}

func (n *Node) route(action string) (route, bool) {
	n.routesMu.RLock()
	defer n.routesMu.RUnlock()
	r, ok := n.routes[action]
	return r, ok
}

// Do dispatches one action. Errors are *protocol.Error for expected failures.
func (n *Node) Do(ctx context.Context, c Caller, action string, args json.RawMessage) (any, error) {
	if c.Share != "" {
		if !guestAction(action) {
			return nil, &protocol.Error{Code: protocol.CodeUnauthorized}
		}
	} else if guestAction(action) {
		return nil, &protocol.Error{Code: protocol.CodeUnauthorized}
	}
	r, ok := n.route(action)
	if !ok {
		if strings.HasPrefix(action, "plugin.") && n.plugins != nil {
			if len(args) == 0 || string(args) == "null" {
				args = json.RawMessage("{}")
			}
			return n.plugins.Invoke(ctx, n.pluginCaller(c), action, args)
		}
		if capability.Known(capability.Action(action)) {
			return nil, protocol.NewError(protocol.CodeUnsupported, "%s is not available on this node yet", action)
		}
		return nil, protocol.NewError(protocol.CodeBadRequest, "unknown action %q", action)
	}
	if r.localOnly && c.Remote {
		return nil, &protocol.Error{Code: protocol.CodeUnauthorized}
	}
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage("{}")
	}
	if n.ap != nil && ctx.Value(replayCtxKey) == nil {
		if n.shouldHold(action, args) {
			return n.holdApproval(ctx, c, action, args)
		}
		res, err := r.fn(ctx, c, args)
		if err == nil && n.shouldNotice(action, args) {
			return attachNotice(res), nil
		}
		return res, err
	}
	return r.fn(ctx, c, args)
}

var emptyReply = json.RawMessage(`{}`)

// Hook takes one hook invocation and returns the JSON Cursor should see.
// It never fails: anything unexpected is logged and answered with {}.
func (n *Node) Hook(ctx context.Context, event string, payload json.RawMessage) (json.RawMessage, error) {
	r, err := hooks.Parse(event, payload, n.now())
	if err != nil {
		reason := "malformed"
		if errors.Is(err, hooks.ErrNoConversation) {
			reason = "no-conversation"
		}
		n.log.Warn("hook rejected", "hook", logName(event), "reason", reason)
		return emptyReply, nil
	}
	if !r.Known {
		n.log.Info("hook ignored", "hook", logName(r.Hook))
		return emptyReply, nil
	}
	if r.Hook == hooks.BeforeSubmitPrompt {
		n.beforeDesktopSubmit(ctx, r)
		return emptyReply, nil
	}
	if !n.observe(r) {
		return emptyReply, nil
	}
	var told []string
	for _, ev := range r.Events {
		n.Emit(ev)
		if ev.Type == protocol.EventConversationsChanged {
			told = append(told, r.Conversation)
		}
	}
	n.noteHost(hostCursor, told...)
	level := slog.LevelDebug
	if r.Turn != hooks.TurnBusy {
		level = slog.LevelInfo
	}
	n.log.Log(ctx, level, "hook", "hook", r.Hook, "conversation", r.Conversation, "status", r.StopStatus)
	switch {
	case r.Turn == hooks.TurnBusy:
		n.turnStarted(r.Conversation)
	case r.Hook == hooks.Stop:
		return n.afterStop(r), nil
	}
	return emptyReply, nil
}

// Emit stores ev and publishes it to subscribers.
func (n *Node) Emit(ev protocol.Event) {
	stored, err := n.Events.Append(ev)
	if err != nil {
		n.log.Error("event store", "err", err.Error())
	}
	n.Hub.Publish(stored)
}

// EmitData builds and emits an event; data is marshalled to JSON.
func (n *Node) EmitData(typ, conversation string, data any) {
	ev, err := protocol.NewEvent(typ, conversation, n.now().UnixMilli(), data)
	if err != nil {
		n.log.Error("event encode", "event", typ, "err", err.Error())
		return
	}
	n.Emit(ev)
}

func (n *Node) observe(r hooks.Result) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if r.Turn != hooks.TurnNone && !n.trackHookLocked(r) {
		return false
	}
	switch r.Turn {
	case hooks.TurnBusy:
		n.generating[r.Conversation] = true
		n.hookAt[r.Conversation] = n.now()
	case hooks.TurnIdle:
		delete(n.generating, r.Conversation)
		delete(n.hookAt, r.Conversation)
	}
	if r.Workspace != "" {
		n.workspaces[r.Conversation] = r.Workspace
	}
	return true
}

// Generating reports whether the conversation is mid-turn: a window says it
// runs there; else, where every window says what runs, only a front report
// or a hook ahead of the windows' next report; else the adapter's live
// view when it has one for this conversation, else the hook state.
func (n *Node) Generating(conversation string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.generatingLocked(conversation)
}

// generatingLocked is Generating with n.mu held.
func (n *Node) generatingLocked(conversation string) bool {
	if n.runningLocked(conversation) {
		return true
	}
	if now := n.now(); n.runsKnownLocked(now) {
		return n.uiGenerating[conversation] || n.freshHookLocked(conversation, now)
	}
	if ui, ok := n.uiGenerating[conversation]; ok {
		return ui
	}
	return n.generating[conversation]
}

// latestConversation is the most recently updated conversation in history.
func (n *Node) latestConversation(ctx context.Context) string {
	h, err := n.history()
	if err != nil {
		return ""
	}
	list, err := h.List(ctx, db.ListOptions{Limit: 1})
	if err != nil || len(list) == 0 {
		return ""
	}
	return list[0].ID
}

// Workspace is the workspace root hooks reported for a conversation.
func (n *Node) Workspace(conversation string) string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.workspaces[conversation]
}

// Health is the unauthenticated /healthz body.
type Health struct {
	OK              bool   `json:"ok"`
	Version         string `json:"version"`
	Protocol        int    `json:"protocol"`
	UptimeS         int64  `json:"uptime_s"`
	CursorRunning   bool   `json:"cursor_running"`
	BridgeConnected bool   `json:"bridge_connected"`
}

func (n *Node) Health() Health {
	return Health{OK: true, Version: n.version, Protocol: protocol.Version, UptimeS: int64(n.now().Sub(n.started) / time.Second),
		CursorRunning: n.cursorIsRunning(), BridgeConnected: n.br.Connected()}
}

// Token is the loopback entry token (empty before Start).
func (n *Node) Token() string { return n.token }

// LocalAddr is the bound loopback address (nil before Start).
func (n *Node) LocalAddr() net.Addr {
	if n.localLn == nil {
		return nil
	}
	return n.localLn.Addr()
}

// runsElevated reports whether this process holds an administrator token
// (Windows only). Every Cursor the node launches or restarts inherits the
// token, and with it the agent's auto-run shell commands. Tests replace it.
var runsElevated = processElevated

// Start writes a fresh loopback token and binds the listeners.
func (n *Node) Start() error {
	tok := make([]byte, 32)
	if _, err := rand.Read(tok); err != nil {
		return fmt.Errorf("node: token: %w", err)
	}
	n.token = hex.EncodeToString(tok)
	if err := fsutil.WriteFileAtomic(n.cfg.LocalTokenPath(), []byte(n.token+"\n"), 0o600); err != nil {
		return fmt.Errorf("node: local token: %w", err)
	}
	ln, err := net.Listen("tcp", n.cfg.Listen.Local)
	if err != nil {
		return fmt.Errorf("node: listen %s: %w", n.cfg.Listen.Local, err)
	}
	n.localLn = ln
	entry := local.New(n.token, localBackend{n}, n.log)
	entry.Handle("/bridge", n.br)
	entry.Handle("/molten-login", http.HandlerFunc(n.serveMoltenLogin))
	entry.Handle("/kiro-bridge", http.HandlerFunc(n.serveKiroBridge))
	entry.Handle("/dsh-bridge", http.HandlerFunc(n.serveDSHBridge))
	srv := &http.Server{Handler: entry, ReadHeaderTimeout: 5 * time.Second}
	n.addServer(srv)
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			n.log.Error("local entry stopped", "err", err.Error())
		}
	}()
	n.log.Info("node started", "version", n.version, "local", ln.Addr().String(), "restart_reason", n.restarted)
	if runsElevated() {
		n.mu.Lock()
		n.elevated = true
		n.mu.Unlock()
		n.log.Warn("node runs elevated: the Cursor it starts will run as administrator; start tether from a normal shell or the scheduled task")
	}
	if port := n.cfg.Cursor.DebugPort; port > 0 {
		n.log.Warn(config.DebugPortWarning, "debug_port", port)
	}
	if _, ignored := n.cfg.Origin.Allowed(); len(ignored) > 0 {
		n.log.Warn("origin.mcp_allow: entries that are not server/tool are ignored", "ignored", len(ignored))
	}
	n.writeHeartbeat()
	if n.restarted != "" {
		n.EmitData(protocol.EventNodeRestarted, "", map[string]string{"reason": n.restarted})
	}
	go n.beat()
	n.startLoginSync()
	go n.watchConfirms()
	go n.acct.watch()
	if r := n.relayNow(); r != nil && n.pk.Len() > 0 {
		r.updatePairingWindow(n.ctx) // told again on every reconnect
	}
	go n.watchPasskeyWindow()
	go n.watchShares()
	n.bg.Add(1)
	go n.followHistory()
	go n.watchCursor()
	n.bg.Add(1)
	go n.watchMolten()
	n.bg.Add(1)
	go n.watchAdapter()
	if !n.codex.disabled {
		n.bg.Add(1)
		go n.watchCodex()
	}
	if !n.kiro.disabled {
		n.bg.Add(1)
		go n.watchKiro()
	}
	if n.ag != nil && n.ag.enabled {
		n.bg.Add(1)
		go n.watchAntigravity()
	}
	n.bg.Add(1)
	go n.watchUpdate()
	n.bg.Add(1)
	go n.watchHostQueues()
	n.bg.Add(1)
	go n.watchHosts()
	if n.att != nil {
		n.bg.Add(1)
		go n.watchUploads()
	}
	if n.cfg.Listen.Tailnet != "" {
		go n.serveTailnet()
	}
	if r := n.relayNow(); r != nil {
		n.bg.Add(1)
		go func() {
			defer n.bg.Done()
			r.run(n.ctx)
		}()
	}
	if n.mail != nil {
		n.bg.Add(1)
		go func() {
			defer n.bg.Done()
			n.mail.run(n.ctx)
		}()
	}
	return nil
}

// beat rewrites the heartbeat file the daemon watches.
func (n *Node) beat() {
	t := time.NewTicker(n.heartbeatEvery)
	defer t.Stop()
	for {
		select {
		case <-n.ctx.Done():
			return
		case <-t.C:
			n.writeHeartbeat()
		}
	}
}

func (n *Node) writeHeartbeat() {
	raw, _ := json.Marshal(map[string]any{"pid": os.Getpid(), "at": n.now().Format(time.RFC3339Nano)})
	path := n.cfg.HeartbeatPath()
	err := fsutil.WriteFileAtomic(path, raw, 0o600)
	if err == nil {
		if n.heartbeatFails {
			n.heartbeatFails = false
			n.log.Info("heartbeat written again")
		}
		return
	}
	// the daemon watches only the mtime, and setting it needs no free space:
	// a full disk does not make the node look hung
	now := time.Now()
	touchErr := os.Chtimes(path, now, now)
	if !n.heartbeatFails {
		n.heartbeatFails = true
		attrs := []any{"err", err.Error()}
		if touchErr != nil {
			attrs = append(attrs, "touch_err", touchErr.Error())
		}
		n.log.Warn("heartbeat", attrs...)
	}
}

// warmRetries are the waits before each further warm attempt: right after a
// restart the disk is busy and the first read can miss its timeout.
var warmRetries = []time.Duration{5 * time.Second, 15 * time.Second, 45 * time.Second}

// warmHistory loads the conversation index of h in the background so the
// first conversations.list is fast. A hold stops it between attempts.
func (n *Node) warmHistory(h History) {
	w, ok := h.(interface{ Warm(context.Context) error })
	if !ok {
		return
	}
	start := time.Now()
	for attempt := 0; ; attempt++ {
		err := w.Warm(n.ctx)
		if err == nil {
			n.log.Info("history ready", "ms", time.Since(start).Milliseconds(), "attempts", attempt+1)
			return
		}
		if n.ctx.Err() != nil || n.historyHeld() {
			return
		}
		n.log.Warn("history warm failed", "err", err.Error(), "attempt", attempt+1)
		if attempt >= len(warmRetries) {
			return
		}
		t := time.NewTimer(warmRetries[attempt])
		select {
		case <-n.ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

// historyFollowEvery is how often the node has the history source catch up
// with what Cursor wrote, whether or not a page is asking.
var historyFollowEvery = 10 * time.Second

// followHistory keeps the history source's index of written rows current
// between requests, so that the list or the read a phone asks for when it
// comes back has seconds of writing to catch up on, not hours. It warms a
// history it has not seen first. Only while Cursor runs and no hold lasts:
// with Cursor down nothing is written, and the database is opened only for
// a request (its idle connections close within seconds).
func (n *Node) followHistory() {
	defer n.bg.Done()
	t := time.NewTicker(historyFollowEvery)
	defer t.Stop()
	failing := false
	var warmed History
	for {
		if n.historyWanted() {
			if h, err := n.history(); err == nil {
				if h != warmed {
					warmed = h
					n.warmHistory(h)
				} else if f, ok := h.(interface{ Follow(context.Context) error }); ok {
					ctx, cancel := context.WithTimeout(n.ctx, 2*time.Minute)
					err := f.Follow(ctx)
					cancel()
					if err != nil && !failing && n.ctx.Err() == nil && !n.historyHeld() {
						n.log.Warn("history follow failed", "err", err.Error()) // once per run of failures
					}
					failing = err != nil
				}
			}
		}
		select {
		case <-n.ctx.Done():
			return
		case <-t.C:
		case <-n.histKick:
		}
	}
}

// historyWanted: Cursor runs and no hold lasts.
func (n *Node) historyWanted() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.cursorKnown && n.cursorRunning && !n.heldLocked()
}

// kickHistory asks followHistory to look again now; it never waits.
func (n *Node) kickHistory() {
	select {
	case n.histKick <- struct{}{}:
	default:
	}
}

// Run starts the node and blocks until ctx is done.
func (n *Node) Run(ctx context.Context) error {
	if err := n.Start(); err != nil {
		n.Close()
		return err
	}
	<-ctx.Done()
	n.Close()
	return nil
}

// Close stops the listeners and removes the token file (only if it is ours).
func (n *Node) Close() {
	n.closeOnce.Do(func() {
		n.cancel()
		n.stopOriginRoutes()
		n.arCancelAll()
		if n.plugins != nil {
			n.plugins.Close()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		n.srvMu.Lock()
		servers := append([]*http.Server(nil), n.servers...)
		n.srvMu.Unlock()
		for _, s := range servers {
			_ = s.Shutdown(ctx)
		}
		n.bg.Wait() // an adapter check may still be reading the install
		n.closeMolten()
		n.acct.close() // a roster write may be saving the local copy
		n.hq.close()
		n.closeCodex()
		n.closeKiro()
		n.closeDSH()
		n.closeAntigravity()
		n.claude.close()
		if n.token != "" {
			if raw, err := os.ReadFile(n.cfg.LocalTokenPath()); err == nil && strings.TrimSpace(string(raw)) == n.token {
				_ = os.Remove(n.cfg.LocalTokenPath())
			}
		}
		n.mu.Lock()
		if n.reader != nil {
			_ = n.reader.Close()
		}
		n.mu.Unlock()
		n.log.Info("node stopped")
	})
}

var hookName = regexp.MustCompile(`^[A-Za-z]{1,40}$`)

func logName(s string) string {
	if hookName.MatchString(s) {
		return s
	}
	return "invalid"
}

// localBackend adapts Node to the loopback entry.
type localBackend struct{ n *Node }

func (b localBackend) Health() any { return b.n.Health() }

func (b localBackend) Hook(ctx context.Context, event string, payload json.RawMessage) (json.RawMessage, error) {
	return b.n.Hook(ctx, event, payload)
}

func (b localBackend) RPC(ctx context.Context, action string, args json.RawMessage) (any, error) {
	return b.n.Do(ctx, Caller{}, action, args)
}
