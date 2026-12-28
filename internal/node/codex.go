package node

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/codex"
	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/cursor/launch"
	"github.com/Miks221/tether-public/internal/fsutil"
	"github.com/Miks221/tether-public/internal/protocol"
)

const (
	codexPoll       = 2 * time.Second
	codexSendBudget = 75 * time.Second // opening the app, loading the conversation, starting the turn
	codexOwnerWait  = 25 * time.Second // after the deep link, for a window to load the conversation
	codexLaunchWait = 40 * time.Second // after the deep link, for a stopped app to listen
	codexFirstTurns = 3                // managed turns running in tether's app-servers at once
	codexLookback   = 10 * time.Minute // conversations updated this recently are watched from the start

	codexModelsFor   = 10 * time.Minute // Codex's model list is read again after this
	codexModelsRetry = 30 * time.Second // after a failed read, before the next
	codexMaxModels   = 200
	codexCurrentWait = 5 * time.Second // for a window to report a conversation's model
)

// codexHost is the node's side of the Codex desktop app.
type codexHost struct {
	paths       codex.Paths
	nativeQueue func(context.Context, codex.Paths, codex.Thread, codex.QueueRequest) (codex.QueueResult, error)
	canResume   func() bool
	disabled    bool
	retry       time.Duration // between attempts to open the history; tests shorten it

	mu            sync.Mutex
	reader        *codex.Reader
	readErr       error
	readAt        time.Time
	firsts        map[string]firstTurn // managed turns still in tether's app-server
	created       map[string]bool      // reserved while starting; not evidence of a running turn
	slots         int                  // managed turns starting or running, not ones only waiting on the phone
	parked        map[string]int       // approvals waiting, per conversation
	freed         map[string]bool      // the slot was released while parked
	asks          map[string]*codexPending
	askN          map[string]int
	closed        bool
	runs          sync.WaitGroup  // first turns and their hand-offs
	gen           map[string]bool // generating, as the watcher last saw it
	since         int64           // newest thread update the watcher has seen (unix ms)
	retries       map[string]*codexRetry
	nativePending map[string]bool

	models      []codexModel // Codex's model list, read at modelsAt
	modelsAt    time.Time
	modelsErr   error // why the last read of it failed, at modelsErrAt
	modelsErrAt time.Time
	listing     chan struct{} // closes when the read under way ends

	send chan struct{} // one delivery at a time: each may open the app or a conversation in it
}

func newCodexHost(cfg config.Codex, now time.Time) *codexHost {
	paths := codex.Discover(cfg.Home, cfg.Executable)
	return &codexHost{
		nativeQueue: codex.SharedQueue,
		paths:       paths, canResume: sync.OnceValue(paths.SupportsResume), disabled: cfg.Disabled, retry: 30 * time.Second,
		firsts: map[string]firstTurn{}, created: map[string]bool{}, gen: map[string]bool{},
		retries: map[string]*codexRetry{}, nativePending: map[string]bool{},
		since: now.Add(-codexLookback).UnixMilli(), send: make(chan struct{}, 1),
	}
}

func (n *Node) registerCodex() {
	n.Handle(string(capability.CodexStatus), n.codexStatus)
	n.Handle(string(capability.CodexConversationsList), n.codexList)
	n.Handle(string(capability.CodexConversationRead), n.withOrigin(hostCodex, n.codexRead))
	n.Handle(string(capability.CodexConversationSend), n.codexSend)
	n.Handle(string(capability.CodexContinue), n.codexContinue)
	n.Handle(string(capability.CodexConversationNew), n.codexNew)
	n.Handle(string(capability.CodexInterrupt), n.codexInterrupt)
	n.Handle(string(capability.CodexInteractionRespond), n.codexRespond)
	n.Handle(string(capability.CodexOpen), n.codexOpen)
	n.Handle(string(capability.CodexModels), n.codexModels)
}

// codexReader opens Codex's history on first use, and again at most every
// retry after a failure.
func (n *Node) codexReader() (*codex.Reader, error) {
	h := n.codex
	if h.disabled {
		return nil, protocol.NewError(protocol.CodeUnsupported, "Codex is disabled in node.toml")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.reader != nil {
		return h.reader, nil
	}
	if h.readErr != nil && n.now().Sub(h.readAt) < h.retry {
		return nil, h.readErr
	}
	h.readAt = n.now()
	if !h.paths.Installed() {
		h.readErr = protocol.NewError(protocol.CodeUnavailable, "Codex has not run for this user on this computer")
		return nil, h.readErr
	}
	r, err := codex.Open(h.paths)
	if err != nil {
		n.log.Warn("codex history unavailable", "err", err.Error())
		h.readErr = protocol.NewError(protocol.CodeUnavailable, "Codex history unavailable")
		return nil, h.readErr
	}
	h.reader, h.readErr = r, nil
	return r, nil
}

func (n *Node) codexStatus(ctx context.Context, _ Caller, _ json.RawMessage) (any, error) {
	h := n.codex
	out := map[string]any{"enabled": !h.disabled, "installed": h.paths.Installed(), "cli": h.paths.Executable != ""}
	if h.disabled {
		return out, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	c, err := dialCodexIPC(ctx, h.paths)
	out["desktop"] = err == nil
	if err == nil {
		c.Close()
	} else if errors.Is(err, codex.ErrNoDesktop) {
		out["app_server"] = h.canResume()
	} else { // running but not reachable
		n.log.Warn("codex desktop unreachable", "err", logReason(err.Error()))
	}
	h.mu.Lock()
	out["first_turns"] = h.slots
	out["managed_turns"] = len(h.firsts)
	busy := 0
	for _, g := range h.gen {
		if g {
			busy++
		}
	}
	h.mu.Unlock()
	out["generating"] = busy
	return out, nil
}

func (n *Node) codexList(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		Limit     int    `json:"limit"`
		Workspace string `json:"workspace"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if a.Workspace != "" && !localAbs(a.Workspace) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "workspace must be an absolute local path")
	}
	r, err := n.codexReader()
	if err != nil {
		return nil, err
	}
	threads, err := r.Threads(ctx, a.Limit, a.Workspace)
	if err != nil {
		n.log.Warn("codex list failed", "err", err.Error())
		return nil, protocol.NewError(protocol.CodeUnavailable, "Codex history unavailable")
	}
	list := make([]db.Conversation, 0, len(threads))
	byID := make(map[string]codex.Thread, len(threads))
	for _, thread := range threads {
		byID[thread.ID] = thread
	}
	h := n.codex
	h.mu.Lock()
	for _, t := range threads {
		c := db.Conversation{ID: t.ID, Title: t.Title, Workspace: codex.PlainPath(t.Cwd), UpdatedAt: t.UpdatedAt, Status: "completed", Unread: t.Unread}
		switch {
		case h.askN[t.ID] > 0:
			c.Asking, c.Status = true, "generating"
		case h.gen[t.ID] || h.firsts[t.ID] != nil:
			c.Generating, c.Status = true, "generating"
		}
		list = append(list, c)
	}
	h.mu.Unlock()
	for i := range list {
		list[i].Activity = n.rowActivity(hostCodex, list[i].ID, list[i].Generating)
		thread := threads[i]
		if thread.ParentID == "" {
			continue
		}
		parent, known := byID[thread.ParentID]
		if !known {
			parent, _ = r.Thread(ctx, thread.ParentID)
			byID[thread.ParentID] = parent
		}
		if parent.ID != "" && parent.Cwd == thread.Cwd {
			list[i].Parent = &db.RelatedItem{ID: parent.ID, Title: parent.Title}
		}
	}
	return list, nil
}

// codexPage is a page of a conversation and what it does now (null:
// nothing), as the watcher last read it from the rollout.
type codexPage struct {
	db.Page
	ManagedTurn string             `json:"managed_turn"`
	Shared      bool               `json:"shared_runtime"`
	Activity    *protocol.Activity `json:"activity"`
	Asks        []codexAskCard     `json:"asks"`
	// Resumable: the last turn stopped midway and the conversation is idle,
	// asks nothing and has nothing queued, so codex.conversation.continue
	// may go on with it.
	Resumable bool `json:"resumable"`
}

func (n *Node) codexRead(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		ID          string `json:"id"`
		AfterRowID  int64  `json:"after_rowid"`
		BeforeRowID int64  `json:"before_rowid"`
		Limit       int    `json:"limit"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	r, err := n.codexReader()
	if err != nil {
		return nil, err
	}
	page, err := r.Read(ctx, a.ID, db.ReadOptions{AfterRowID: a.AfterRowID, BeforeRowID: a.BeforeRowID, Limit: a.Limit})
	if err != nil {
		return nil, n.codexThreadError("codex read", err)
	}
	out := codexPage{Page: page, Activity: n.activityOf(hostCodex, a.ID), Asks: n.codex.asksFor(a.ID)}
	if active, _ := n.codexFirst(a.ID); active != nil {
		if shared, ok := active.(interface{ Shared() bool }); ok && shared.Shared() {
			out.Shared = true
		} else {
			out.ManagedTurn = active.TurnID()
		}
	}
	if t, err := r.Thread(ctx, a.ID); err == nil {
		if st, err := r.State(t); err == nil {
			_, managed := n.codexFirst(t.ID)
			out.Resumable = !managed && st.Resumable && len(out.Asks) == 0 && n.Queue.Len(t.ID) == 0 && !n.hq.awaitingTurn(t.ID, n.now())
		}
	}
	return out, nil
}

// codexThreadError maps a failed lookup of one conversation.
func (n *Node) codexThreadError(what string, err error) error {
	switch {
	case errors.Is(err, codex.ErrBadID):
		return protocol.NewError(protocol.CodeBadRequest, "invalid Codex conversation id")
	case errors.Is(err, codex.ErrNotFound):
		return protocol.NewError(protocol.CodeBadRequest, "no such Codex conversation")
	}
	n.log.Warn(what+" failed", "err", err.Error())
	return protocol.NewError(protocol.CodeUnavailable, "Codex history unavailable")
}

func promptText(s string) bool {
	return strings.TrimSpace(s) != "" && !strings.ContainsRune(s, 0) && len(s) <= maxPrompt && utf8.ValidString(s)
}

// codexSend sends a message to a conversation through the desktop app, as
// if typed in its composer. While the conversation is in a turn (its first
// turn in tether included), or others already wait, the message joins its
// queue (hostqueue.go); a client's send lets a held queue go on.
func (n *Node) codexSend(ctx context.Context, c Caller, args json.RawMessage) (any, error) {
	var a struct {
		ID          string   `json:"id"`
		Text        string   `json:"text"`
		Model       string   `json:"model"`  // optional: the model of this turn and the ones after it
		Effort      string   `json:"effort"` // optional: likewise, the reasoning effort
		Attachments []string `json:"attachments,omitempty"`
		Immediate   bool     `json:"immediate,omitempty"`
		SendMode    string   `json:"send_mode,omitempty"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if !promptText(a.Text) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "text must be non-empty, at most 64 KiB")
	}
	if err := checkCodexModel(a.Model, a.Effort); err != nil {
		return nil, err
	}
	pics, err := n.sendPictures(c, hostCodex, a.Attachments)
	if err != nil {
		return nil, err
	}
	ids := pictureIDs(pics)
	r, err := n.codexReader()
	if err != nil {
		return nil, err
	}
	options := codex.TurnOptions{Model: a.Model, Effort: a.Effort, Images: picturePaths(pics)}
	switch a.SendMode {
	case "":
	case "follow":
		mode, err := n.codex.paths.FollowUpMode()
		if err != nil {
			return nil, protocol.NewError(protocol.CodeUnavailable, "Codex follow-up setting unavailable; choose queue or steer")
		}
		a.Immediate = mode == "steer"
	case "queue", "steer":
		a.Immediate = a.SendMode == "steer"
	default:
		return nil, protocol.NewError(protocol.CodeBadRequest, "invalid Codex send mode")
	}
	options.NoQueue = a.SendMode == "steer"
	n.cancelCodexRetry(a.ID)
	if active, in := n.codexFirst(a.ID); in && (a.SendMode == "" || !codexSharedTurn(active)) {
		if a.Immediate {
			reply, handled, err := n.codexSteer(ctx, c, a.ID, a.Text, options)
			if handled || err != nil {
				return reply, err
			}
		}
		if a.SendMode == "steer" {
			return nil, codexSteerBlocked()
		}
		if err := n.codexClientSend(a.ID); err != nil {
			return nil, err
		}
		if _, tracked := n.codexFirst(a.ID); tracked {
			return n.hostEnqueue(hostCodex, a.ID, a.Text, a.Model, a.Effort, sendSource(c), c.Share, nil, ids, false)
		}
	}
	t, err := r.Thread(ctx, a.ID)
	if err != nil {
		return nil, n.codexThreadError("codex send", err)
	}
	n.codexEnd(r, t) // an end the poll has not judged yet is judged before this send lets the queue go
	n.noteHost(hostCodex)
	done, _, err := n.lineUp(ctx, t.ID)
	if err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "send: an earlier send to this conversation has not settled")
	}
	defer done()
	ctx, cancel := context.WithTimeout(ctx, codexSendBudget)
	defer cancel()
	checkTurn := func(final bool) (any, bool, error) {
		state, err := r.State(t)
		_, managed := n.codexFirst(t.ID)
		asking := n.codex.asking(t.ID)
		for attempt := 0; (a.Immediate || a.SendMode != "") && err == nil && !managed && !state.Generating && !asking && n.hq.awaitingTurn(t.ID, n.now()); attempt++ {
			if attempt >= 20 || !codexWait(ctx, 200*time.Millisecond) {
				if a.SendMode != "" && !a.Immediate && ctx.Err() == nil {
					break
				}
				return nil, true, protocol.NewError(protocol.CodeUnavailable, "Codex is still starting the previous turn; nothing was sent")
			}
			state, err = r.State(t)
			_, managed = n.codexFirst(t.ID)
			asking = n.codex.asking(t.ID)
		}
		if err != nil {
			return nil, true, n.codexThreadError("codex send", err)
		}
		if a.Immediate && !asking && (managed || state.Generating) {
			var reply any
			var handled bool
			if managed {
				reply, handled, err = n.codexSteerLocked(ctx, c, t.ID, a.Text, options)
			} else {
				reply, handled, err = n.codexSharedSteer(ctx, c, t, state.TurnID, a.Text, options)
			}
			if err != nil {
				return nil, true, err
			}
			if handled {
				if !managed {
					n.clientSend(t.ID)
				}
				return reply, true, nil
			}
		}
		busy := managed || state.Generating || asking || n.hq.awaitingTurn(t.ID, n.now())
		local := n.Queue.Len(t.ID) > 0
		pending := false
		if final && !busy && !local && a.SendMode != "" {
			pending, err = n.codexQueued(ctx, t)
			if err != nil {
				return nil, true, err
			}
		}
		if busy || local || pending {
			if a.SendMode == "steer" {
				return nil, true, codexSteerBlocked()
			}
			if err := n.codexClientSend(t.ID); err != nil {
				return nil, true, err
			}
			if a.SendMode != "" && !local && !asking && (managed || state.Generating || pending) {
				if native, err := n.codexEnqueueShared(ctx, c, t, a.Text, options); native != nil || err != nil {
					return native, true, err
				}
			}
			reply, err := n.hostEnqueue(hostCodex, t.ID, a.Text, a.Model, a.Effort, sendSource(c), c.Share, nil, ids, !busy)
			return reply, true, err
		}
		return nil, false, nil
	}
	if reply, handled, err := checkTurn(false); handled {
		return reply, err
	}
	select {
	case n.codex.send <- struct{}{}:
		n.beginBusy()
		defer func() {
			<-n.codex.send
			n.endBusy()
		}()
	case <-ctx.Done():
		return nil, protocol.NewError(protocol.CodeUnavailable, "another Codex message is still being delivered; try again")
	}
	if reply, handled, err := checkTurn(true); handled {
		return reply, err
	}
	if err := n.codexClientSend(t.ID); err != nil {
		return nil, err
	}
	mark := n.hq.endMark()
	options.Execution = n.codexExecution(c.Share)
	d, err := n.codexDeliver(ctx, t, a.Text, options)
	if errors.Is(err, codex.ErrActiveWriter) {
		if a.Immediate {
			return nil, codexNeedsSharedDesktop()
		}
		queued, err := n.hostEnqueue(hostCodex, t.ID, a.Text, a.Model, a.Effort, sendSource(c), c.Share, nil, ids, false)
		if out, ok := queued.(map[string]any); ok {
			out["waiting_for_writer"] = true
		}
		return queued, err
	}
	if err != nil {
		return nil, err
	}
	if d.SubmissionID != "" {
		if d.SharedQueue {
			n.codex.markNativePending(t.ID, true)
		}
		n.hq.delivered(t.ID, mark, n.now())
		return map[string]any{"queued": true, "codex_queue": true, "item_id": d.SubmissionID}, nil
	}
	turn := d.TurnID
	if _, managed := n.codexFirst(t.ID); (a.Immediate || a.SendMode != "") && !managed && turn != "" {
		n.hq.delivered(t.ID, mark, n.now())
	}
	n.log.Info("codex message sent", "conversation", t.ID, "text_bytes", len(a.Text), "pictures", len(pics))
	n.EmitData(protocol.EventConversation, t.ID, map[string]string{"type": "codex", "action": "sent", "turn_id": turn})
	return map[string]any{"sent": true, "turn_id": turn}, nil
}

// codexDeliver chooses one transport before dispatch. Empty text is only
// used by codexContinue after its interrupted-turn checks.
func (n *Node) codexDeliver(ctx context.Context, t codex.Thread, text string, opt codex.TurnOptions) (codex.Delivery, error) {
	c, opened, err := n.codexConnect(ctx, t.ID)
	if errors.Is(err, codex.ErrNoDesktop) {
		return n.codexResume(ctx, t, text, opt)
	}
	if err != nil {
		return codex.Delivery{}, err
	}
	defer c.Close()
	if err := n.codexOwn(ctx, c, t.ID, opened); err != nil {
		return codex.Delivery{}, err
	}
	if opt.Model != "" || opt.Effort != "" {
		if err := c.UpdateThreadSettings(ctx, t.ID, opt.Model, opt.Effort); err != nil {
			return codex.Delivery{}, n.codexSettingsError(t.ID, err)
		}
	}
	var turn string
	if text == "" {
		turn, err = c.ContinueTurn(ctx, t)
	} else {
		turn, err = c.StartTurn(ctx, t, text, opt.Images, n.now())
	}
	return codex.Delivery{TurnID: turn}, n.codexIPCError("codex send", t.ID, err, true)
}

// codexContinue goes on with a conversation whose last turn stopped midway
// (aborted, or failed on an error worth a retry) with an empty turn, as the
// desktop app's Resume does: no message is added. Only while the
// conversation is idle, asks nothing and has nothing queued; otherwise
// nothing is sent.
func (n *Node) codexContinue(ctx context.Context, caller Caller, args json.RawMessage) (any, error) {
	var a struct {
		ID     string `json:"id"`
		Model  string `json:"model"`
		Effort string `json:"effort"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if err := checkCodexModel(a.Model, a.Effort); err != nil {
		return nil, err
	}
	r, err := n.codexReader()
	if err != nil {
		return nil, err
	}
	n.cancelCodexRetry(a.ID)
	busy := protocol.NewError(protocol.CodeUnavailable, "Codex is busy with this conversation or has messages waiting; nothing was sent")
	if _, in := n.codexFirst(a.ID); in {
		return nil, busy
	}
	t, err := r.Thread(ctx, a.ID)
	if err != nil {
		return nil, n.codexThreadError("codex continue", err)
	}
	n.codexEnd(r, t)
	n.noteHost(hostCodex)
	done, _, err := n.lineUp(ctx, t.ID)
	if err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "continue: an earlier send to this conversation has not settled")
	}
	defer done()
	idle := func() (bool, error) {
		st, err := r.State(t)
		if err != nil {
			return false, n.codexThreadError("codex continue", err)
		}
		if _, managed := n.codexFirst(t.ID); managed || st.Generating || n.codex.asking(t.ID) || n.hq.awaitingTurn(t.ID, n.now()) || n.Queue.Len(t.ID) > 0 {
			return false, busy
		}
		if !st.Resumable {
			return false, protocol.NewError(protocol.CodeBadRequest, "the last turn of this conversation did not stop midway; nothing to continue")
		}
		if pending, err := n.codexQueued(ctx, t); err != nil || pending {
			return false, busy
		}
		return true, nil
	}
	if _, err := idle(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, codexSendBudget)
	defer cancel()
	select {
	case n.codex.send <- struct{}{}:
		n.beginBusy()
		defer func() {
			<-n.codex.send
			n.endBusy()
		}()
	case <-ctx.Done():
		return nil, protocol.NewError(protocol.CodeUnavailable, "another Codex message is still being delivered; try again")
	}
	if _, err := idle(); err != nil {
		return nil, err
	}
	d, err := n.codexDeliver(ctx, t, "", codex.TurnOptions{Model: a.Model, Effort: a.Effort, Execution: n.codexExecution(caller.Share)})
	if errors.Is(err, codex.ErrActiveWriter) {
		return nil, protocol.NewError(protocol.CodeUnavailable, "Codex desktop owns this conversation; resume there")
	}
	if err != nil {
		return nil, err
	}
	turn := d.TurnID
	n.log.Info("codex turn continued", "conversation", t.ID)
	n.EmitData(protocol.EventConversation, t.ID, map[string]string{"type": "codex", "action": "sent", "turn_id": turn})
	return map[string]any{"continued": true, "turn_id": turn}, nil
}

// codexSettingsError maps a failure to set a conversation's model or effort
// before its turn.
func (n *Node) codexSettingsError(id string, err error) error {
	var re *codex.RequestError
	switch {
	case errors.Is(err, codex.ErrNoOwner):
		return protocol.NewError(protocol.CodeUnavailable, "the Codex app has not opened this conversation; nothing was sent")
	case errors.As(err, &re):
		n.log.Warn("codex settings refused", "conversation", id, "reason", logReason(re.Reason))
		return protocol.NewError(protocol.CodeUnavailable, "the Codex app did not take the model or effort (%s); nothing was sent", logReason(re.Reason))
	}
	n.log.Warn("codex settings failed", "conversation", id, "err", err.Error())
	return protocol.NewError(protocol.CodeUnavailable, "could not set the model or effort in the Codex app; nothing was sent")
}

// codexIPC is a codex.IPC as the node uses it.
type codexIPC interface {
	Owner(ctx context.Context, id string) error
	UpdateThreadSettings(ctx context.Context, id, model, effort string) error
	ReadModelSettings(ctx context.Context, id string) (codex.ModelSettings, error)
	StartTurn(ctx context.Context, t codex.Thread, text string, images []string, now time.Time) (string, error)
	ContinueTurn(ctx context.Context, t codex.Thread) (string, error)
	Interrupt(ctx context.Context, id, turn string) error
	Close() error
}

// dialCodexIPC connects to the desktop app's router; tests replace it.
var dialCodexIPC = func(ctx context.Context, p codex.Paths) (codexIPC, error) {
	c, err := codex.DialIPC(ctx, p)
	if err != nil {
		return nil, err
	}
	return c, nil
}

// codexConnect connects to the desktop app; when it is not running, the
// conversation's deep link starts it (opened reports that).
func (n *Node) codexConnect(ctx context.Context, id string) (codexIPC, bool, error) {
	c, err := dialCodexIPC(ctx, n.codex.paths)
	if err == nil || !errors.Is(err, codex.ErrNoDesktop) {
		if err != nil {
			return nil, false, n.codexIPCError("codex connect", id, err, false)
		}
		return c, false, nil
	}
	if n.codex.canResume() {
		return nil, false, codex.ErrNoDesktop
	}
	if err := codex.OpenThread(id); err != nil {
		n.log.Warn("codex open failed", "conversation", id, "err", err.Error())
		return nil, false, protocol.NewError(protocol.CodeUnavailable, "could not start the Codex app")
	}
	wait, cancel := context.WithTimeout(ctx, codexLaunchWait)
	defer cancel()
	for {
		if !codexWait(wait, time.Second) {
			return nil, true, protocol.NewError(protocol.CodeUnavailable, "the Codex app did not start in time")
		}
		c, err = dialCodexIPC(ctx, n.codex.paths)
		if err == nil {
			return c, true, nil
		}
		if !errors.Is(err, codex.ErrNoDesktop) {
			return nil, true, n.codexIPCError("codex connect", id, err, false)
		}
	}
}

// codexOwn makes sure a window of the app has the conversation loaded,
// opening it there once if not.
func (n *Node) codexOwn(ctx context.Context, c codexIPC, id string, opened bool) error {
	err := c.Owner(ctx, id)
	if err == nil || !errors.Is(err, codex.ErrNoOwner) {
		return n.codexIPCError("codex owner", id, err, false)
	}
	if !opened {
		if err := codex.OpenThread(id); err != nil {
			n.log.Warn("codex open failed", "conversation", id, "err", err.Error())
			return protocol.NewError(protocol.CodeUnavailable, "could not open the conversation in the Codex app")
		}
	}
	wait, cancel := context.WithTimeout(ctx, codexOwnerWait)
	defer cancel()
	for {
		if !codexWait(wait, time.Second) {
			return protocol.NewError(protocol.CodeUnavailable, "the Codex app did not open the conversation in time")
		}
		err := c.Owner(wait, id)
		if err == nil || !errors.Is(err, codex.ErrNoOwner) {
			return n.codexIPCError("codex owner", id, err, false)
		}
	}
}

// codexIPCError maps an IPC failure; sent reports that the request may have
// reached the app, so a timeout leaves the message's fate unknown.
func (n *Node) codexIPCError(what, id string, err error, sent bool) error {
	if err == nil {
		return nil
	}
	var re *codex.RequestError
	switch {
	case errors.Is(err, codex.ErrNoOwner):
		return protocol.NewError(protocol.CodeUnavailable, "the Codex app has not opened this conversation")
	case errors.As(err, &re):
		n.log.Warn(what+" refused", "conversation", id, "reason", logReason(re.Reason))
		return protocol.NewError(protocol.CodeUnavailable, "the Codex app refused: %s", logReason(re.Reason))
	case sent:
		// EOF or a malformed reply after dispatch is as uncertain as a timeout.
		return codexUnconfirmed()
	}
	n.log.Warn(what+" failed", "conversation", id, "err", err.Error())
	return protocol.NewError(protocol.CodeUnavailable, "could not reach the Codex app")
}

// logReason keeps an error the app reported short and printable.
func logReason(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
	if len(s) > 120 {
		s = s[:120]
		for !utf8.ValidString(s) {
			s = s[:len(s)-1]
		}
	}
	return s
}

// firstTurn is a codex.FirstTurn as the node uses it.
type firstTurn interface {
	ThreadID() string
	TurnID() string
	Done() <-chan struct{}
	Result() (refused int, err error)
	Interrupt(context.Context) error
}

// codexWait sleeps d; false when ctx ended first.
func codexWait(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// codexFirst is the first turn of a conversation tether created; in also
// covers one created but whose turn is still being started.
func (n *Node) codexFirst(id string) (ft firstTurn, in bool) {
	n.codex.mu.Lock()
	defer n.codex.mu.Unlock()
	return n.codex.firsts[id], n.codex.inTether(id)
}

// inTether: the conversation is tether's to write; h.mu held.
func (h *codexHost) inTether(id string) bool { return h.tracked(id) }

func (n *Node) codexWorkspace(ws string) (string, error) {
	return n.projectFolder(ws, "Codex", n.codex.paths.Home)
}

// projectFolder refuses folders whose files decide what runs on this
// computer (an agent started there can write anywhere in it): the home
// folder or one above it, anything in a dot folder, Library or AppData of
// the home folder (shell, ssh, launch agents, startup items, app config),
// anything holding a folder on PATH or PowerShell's profiles, and anything
// holding or inside tether's files or the agent's own (agentHome). It
// returns the folder with symlinks resolved, which is where the agent must
// run.
func (n *Node) projectFolder(ws, agent, agentHome string) (string, error) {
	if !localAbs(ws) || launch.CheckOpenPath(ws) != nil || !isDir(ws) {
		return "", protocol.NewError(protocol.CodeBadRequest, "workspace must be an existing absolute local folder")
	}
	refused := protocol.NewError(protocol.CodeBadRequest, "workspace must be a project folder: not the home folder, a dot folder, Library or AppData in it, or one holding a folder on PATH or tether's or %s's own files", agent)
	real, err := fsutil.RealPath(ws)
	if err != nil || !localAbs(real) { // a mapped drive or a link can lead to a share
		return "", refused
	}
	held := filepath.SplitList(os.Getenv("PATH"))
	if home, err := os.UserHomeDir(); err == nil {
		held = append(held, home, filepath.Join(home, "Documents", "PowerShell"), filepath.Join(home, "Documents", "WindowsPowerShell"))
		if rel, ok := below(real, home); ok {
			if len(rel) == 0 || strings.HasPrefix(rel[0], ".") || strings.EqualFold(rel[0], "Library") || strings.EqualFold(rel[0], "AppData") {
				return "", refused
			}
		}
	}
	for _, g := range held {
		if filepath.IsAbs(g) {
			if _, ok := below(g, real); ok {
				return "", refused
			}
		}
	}
	for _, own := range []string{agentHome, n.cfg.Paths.Config, n.cfg.Paths.State} {
		if own == "" {
			continue
		}
		if _, ok := below(own, real); ok {
			return "", refused
		}
		if _, ok := below(real, own); ok {
			return "", refused
		}
	}
	return real, nil
}

// below reports whether p is dir or inside it, and the names leading from
// dir down to p. Folders are compared as files, not by name, so case-blind
// file systems and other spellings of one folder cannot slip past.
func below(p, dir string) ([]string, bool) {
	d, err := os.Stat(dir)
	if err != nil {
		return nil, false
	}
	var names []string
	for p = filepath.Clean(p); ; {
		if fi, err := os.Stat(p); err == nil && os.SameFile(fi, d) {
			slices.Reverse(names)
			return names, true
		}
		parent := filepath.Dir(p)
		if parent == p {
			return nil, false
		}
		names = append(names, filepath.Base(p))
		p = parent
	}
}

// localAbs: an absolute path on this computer, not on a network share.
func localAbs(p string) bool {
	if p == "" || strings.ContainsAny(p, "\x00\r\n") || !filepath.IsAbs(p) {
		return false
	}
	p = codex.PlainPath(p)
	return !strings.HasPrefix(p, `\\`) && !strings.HasPrefix(p, "//") && !strings.HasPrefix(p, `/\`) && !strings.HasPrefix(p, `\/`)
}

// codexNew starts a conversation in workspace. Its first turn runs in
// tether's own app-server, and approval requests go to the phone; once it
// ends the conversation is handed to the desktop app.
func (n *Node) codexNew(ctx context.Context, c Caller, args json.RawMessage) (any, error) {
	var a struct {
		Workspace   string   `json:"workspace"`
		Prompt      string   `json:"prompt"`
		Model       string   `json:"model"`  // optional: a model slug such as gpt-6-astra
		Effort      string   `json:"effort"` // optional: none, minimal, low, medium, high or xhigh
		Attachments []string `json:"attachments,omitempty"`
		From        string   `json:"from,omitempty"` // host:id of the agent conversation asking for this one
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if !promptText(a.Prompt) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "prompt required (at most 64 KiB)")
	}
	if err := checkCodexModel(a.Model, a.Effort); err != nil {
		return nil, err
	}
	from, err := n.parseOrigin(c, a.From)
	if err != nil {
		return nil, err
	}
	pics, err := n.sendPictures(c, hostCodex, a.Attachments)
	if err != nil {
		return nil, err
	}
	ws, err := n.codexWorkspace(a.Workspace)
	if err != nil {
		return nil, err
	}
	if _, err := n.codexReader(); err != nil {
		return nil, err
	}
	h := n.codex
	if err := h.reserve(""); err != nil {
		return nil, err
	}
	n.beginBusy()
	defer n.endBusy()
	var id string
	ft, err := startFirstTurn(n.ctx, h.paths, ws, a.Prompt, codex.TurnOptions{Model: a.Model, Effort: a.Effort, Images: picturePaths(pics), Decide: n.codexDecide, Execution: n.codexExecution(c.Share)}, func(created string) {
		h.mu.Lock()
		id = created
		h.created[id] = true
		h.mu.Unlock()
		n.keepOrigin(hostCodex, created, ws, from)
	})
	if err != nil {
		h.endFirst(id)
		h.runs.Done()
		if errors.Is(err, codex.ErrNoCLI) {
			return nil, protocol.NewError(protocol.CodeUnavailable, "no codex CLI found on this computer (set [codex] executable in node.toml)")
		}
		if errors.Is(err, codex.ErrModelRefused) {
			return nil, codexModelRefused()
		}
		if errors.Is(err, codex.ErrUnconfirmed) {
			return nil, codexUnconfirmed()
		}
		n.log.Warn("codex new failed")
		return nil, protocol.NewError(protocol.CodeUnavailable, "could not start the Codex conversation")
	}
	id = ft.ThreadID()
	h.register(ft)
	n.log.Info("codex conversation started", "conversation", id, "workspace", workspaceName(ws), "prompt_bytes", len(a.Prompt))
	n.EmitData(protocol.EventConversationsChanged, "", map[string]any{"ids": []string{id}, "host": "codex"})
	n.noteHost(hostCodex, id)
	go n.codexHandOff(ft, true)
	return map[string]any{"conversation": id, "first_turn": "running"}, nil
}

// codexModelPattern and codexEfforts bound the model and reasoning effort
// tether passes to Codex for a turn, and those it lists.
var (
	codexModelPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}(/[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}){0,2}$`)
	codexEfforts      = map[string]bool{"none": true, "minimal": true, "low": true, "medium": true, "high": true, "xhigh": true, "max": true, "ultra": true}
)

func checkCodexModel(model, effort string) error {
	if model != "" && !codexModelPattern.MatchString(model) {
		return protocol.NewError(protocol.CodeBadRequest, "model must be a model slug such as gpt-6-astra")
	}
	if effort != "" && !codexEfforts[effort] {
		return protocol.NewError(protocol.CodeBadRequest, "effort is none, minimal, low, medium, high, xhigh, max or ultra")
	}
	return nil
}

// codexModel is one entry of codex.models.
type codexModel struct {
	ID            string   `json:"id"`
	Display       string   `json:"display"`
	Efforts       []string `json:"efforts"`
	DefaultEffort string   `json:"default_effort"`
	Hidden        bool     `json:"hidden,omitempty"` // left out of the desktop app's picker
}

// codexModels lists the models Codex offers and, for a conversation that a
// window of the desktop app has loaded, the model and effort of its next
// turn. Nothing is opened to find those out.
func (n *Node) codexModels(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		ID string `json:"id"` // optional
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if a.ID != "" && !codex.ValidID(a.ID) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "invalid Codex conversation id")
	}
	if n.codex.disabled {
		return nil, protocol.NewError(protocol.CodeUnsupported, "Codex is disabled in node.toml")
	}
	models, err := n.codexModelList(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"models": models}
	if a.ID != "" {
		if cur := n.codexCurrentModel(ctx, a.ID); cur != nil {
			out["current"] = cur
		}
	}
	return out, nil
}

// codexModelList is Codex's model list, read by one app-server at a time
// and kept for codexModelsFor. A read the caller gives up on goes on, for
// the next caller.
func (n *Node) codexModelList(ctx context.Context) ([]codexModel, error) {
	h := n.codex
	if list, err := h.cachedModels(n.now()); list != nil || err != nil {
		return list, err
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil, protocol.NewError(protocol.CodeUnavailable, "the node is stopping")
	}
	if h.listing == nil {
		h.listing = make(chan struct{})
		h.runs.Add(1)
		go n.codexReadModels(h.listing)
	}
	done := h.listing
	h.mu.Unlock()
	select {
	case <-done:
	case <-ctx.Done():
		return nil, protocol.NewError(protocol.CodeUnavailable, "Codex did not list its models in time; try again")
	}
	if list, err := h.cachedModels(n.now()); list != nil || err != nil {
		return list, err
	}
	return nil, protocol.NewError(protocol.CodeUnavailable, "Codex did not list its models in time; try again")
}

// cachedModels is the model list while it is fresh and, while the last read
// failed recently, the list before it or else the failure; nil, nil once
// it is time to read it again.
func (h *codexHost) cachedModels(now time.Time) ([]codexModel, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.models != nil && now.Sub(h.modelsAt) < codexModelsFor {
		return h.models, nil
	}
	if h.modelsErr != nil && now.Sub(h.modelsErrAt) < codexModelsRetry {
		if h.models != nil {
			return h.models, nil
		}
		return nil, h.modelsErr
	}
	return nil, nil
}

func (n *Node) codexReadModels(done chan struct{}) {
	h := n.codex
	defer h.runs.Done()
	found, err := listCodexModels(n.ctx, h.paths)
	if err != nil {
		switch {
		case errors.Is(err, codex.ErrNoCLI):
			err = protocol.NewError(protocol.CodeUnavailable, "no codex CLI found on this computer (set [codex] executable in node.toml)")
		case n.ctx.Err() != nil:
			err = protocol.NewError(protocol.CodeUnavailable, "the node is stopping")
		default:
			n.log.Warn("codex model list failed", "err", logReason(err.Error()))
			err = protocol.NewError(protocol.CodeUnavailable, "could not read Codex's models")
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if err != nil {
		h.modelsErr, h.modelsErrAt = err, n.now()
	} else {
		h.models, h.modelsAt, h.modelsErr = codexModelsFrom(found), n.now(), nil
	}
	h.listing = nil
	close(done)
}

// codexModelsFrom keeps the models, and their efforts, that tether would
// pass back to Codex, each once.
func codexModelsFrom(found []codex.Model) []codexModel {
	out := make([]codexModel, 0, min(len(found), codexMaxModels))
	seen := map[string]bool{}
	for _, m := range found {
		if len(out) == codexMaxModels {
			break
		}
		if !codexModelPattern.MatchString(m.ID) || seen[m.ID] {
			continue
		}
		seen[m.ID] = true
		cm := codexModel{ID: m.ID, Display: m.Display, Efforts: []string{}, Hidden: m.Hidden}
		if cm.Display == "" {
			cm.Display = m.ID
		}
		for _, e := range m.Efforts {
			if codexEfforts[e] && !slices.Contains(cm.Efforts, e) {
				cm.Efforts = append(cm.Efforts, e)
			}
		}
		if codexEfforts[m.DefaultEffort] && slices.Contains(cm.Efforts, m.DefaultEffort) {
			cm.DefaultEffort = m.DefaultEffort
		}
		out = append(out, cm)
	}
	return out
}

// Prefer live settings; the last turn's recorded settings are the default
// on disk resume. Only look up a visible thread through the history reader.
func (n *Node) codexCurrentModel(ctx context.Context, id string) map[string]string {
	ctx, cancel := context.WithTimeout(ctx, codexCurrentWait)
	defer cancel()
	c, err := dialCodexIPC(ctx, n.codex.paths)
	if err != nil {
		if errors.Is(err, codex.ErrNoDesktop) {
			if r, err := n.codexReader(); err == nil {
				if t, err := r.Thread(ctx, id); err == nil {
					if st, err := r.State(t); err == nil {
						return codexSettings(st.Settings)
					}
				}
			}
		}
		return nil
	}
	defer c.Close()
	s, err := c.ReadModelSettings(ctx, id)
	if err != nil {
		if !errors.Is(err, codex.ErrNoOwner) {
			n.log.Debug("codex model settings unavailable", "conversation", id, "err", logReason(err.Error()))
		}
		return nil
	}
	return codexSettings(s)
}

func codexSettings(s codex.ModelSettings) map[string]string {
	cur := map[string]string{}
	if codexModelPattern.MatchString(s.Model) {
		cur["model_id"] = s.Model
	}
	if codexEfforts[s.Effort] && (s.Model == "" || cur["model_id"] != "") {
		cur["effort"] = s.Effort
	}
	if len(cur) == 0 {
		return nil
	}
	return cur
}

// listCodexModels reads Codex's model list; tests replace it.
var listCodexModels = codex.ListModels

// startFirstTurn runs a first turn; tests replace it.
var startFirstTurn = func(life context.Context, p codex.Paths, cwd, text string, opt codex.TurnOptions, created func(string)) (firstTurn, error) {
	return codex.StartFirstTurn(life, p, cwd, text, opt, created)
}

// Only the legacy desktop needs a deep link for new conversations. A
// modern desktop would take the writer lock away from follow-up turns.
func (n *Node) codexHandOff(ft firstTurn, first bool) {
	h := n.codex
	defer h.runs.Done()
	<-ft.Done()
	refused, err := ft.Result()
	id := ft.ThreadID()
	h.endFirst(id)
	ev := map[string]any{"type": "codex", "action": "handed_off", "refused_approvals": refused}
	if err != nil {
		ev["action"], ev["reason"] = "first_turn_failed", logReason(strings.TrimPrefix(err.Error(), "codex: "))
	}
	if !first {
		ev["action"] = "turn_ended"
		if err != nil {
			ev["action"], ev["reason"] = "turn_failed", "Codex turn failed or was interrupted"
		}
	}
	if errors.Is(err, codex.ErrInterrupted) {
		ev["action"] = "turn_interrupted"
		delete(ev, "reason")
	}
	if first && n.ctx.Err() == nil && !h.canResume() {
		if oerr := codex.OpenThread(id); oerr != nil {
			n.log.Warn("codex hand-off: open failed", "conversation", id, "err", oerr.Error())
			ev["opened"] = false
		}
	}
	n.log.Info("codex managed turn ended", "conversation", id, "ok", err == nil, "refused_approvals", refused)
	n.EmitData(protocol.EventConversation, id, ev)
	n.noteHost(hostCodex)
}

func (n *Node) codexInterrupt(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		ID       string          `json:"id"`
		Handback json.RawMessage `json:"handoff_turn"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if !codex.ValidID(a.ID) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "invalid Codex conversation id")
	}
	n.cancelCodexRetry(a.ID)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if a.Handback != nil {
		var turn string
		if json.Unmarshal(a.Handback, &turn) != nil || turn == "" {
			return nil, protocol.NewError(protocol.CodeBadRequest, "invalid managed turn")
		}
		return n.codexHandback(ctx, a.ID, turn)
	}
	if ft, in := n.codexFirst(a.ID); in {
		if ft == nil {
			return nil, protocol.NewError(protocol.CodeUnavailable, "the first turn is still starting; try again in a moment")
		}
		if err := ft.Interrupt(ctx); err != nil {
			n.log.Warn("codex interrupt failed", "conversation", a.ID, "err", err.Error())
			return nil, protocol.NewError(protocol.CodeUnavailable, "could not stop the first turn")
		}
		n.hostInterrupted(a.ID, true)
		return map[string]any{"stopped": true}, nil
	}
	r, err := n.codexReader()
	if err != nil {
		return nil, err
	}
	t, err := r.Thread(ctx, a.ID)
	if err != nil {
		return nil, n.codexThreadError("codex interrupt", err)
	}
	st, err := r.State(t)
	if err != nil {
		return nil, n.codexThreadError("codex interrupt", err)
	}
	if !st.Generating {
		return map[string]any{"stopped": false}, nil
	}
	c, err := dialCodexIPC(ctx, n.codex.paths)
	if errors.Is(err, codex.ErrNoDesktop) {
		sharedErr := interruptSharedCodex(ctx, n.codex.paths, a.ID, st.TurnID)
		if sharedErr == nil {
			n.hostInterrupted(a.ID, true)
			return map[string]any{"stopped": true}, nil
		}
		if !errors.Is(sharedErr, codex.ErrNoShared) {
			return nil, protocol.NewError(protocol.CodeUnavailable, "Codex did not confirm interruption; check the conversation")
		}
	}
	if err != nil {
		return nil, n.codexIPCError("codex interrupt", a.ID, err, false)
	}
	defer c.Close()
	if err := c.Interrupt(ctx, a.ID, st.TurnID); err != nil {
		return nil, n.codexIPCError("codex interrupt", a.ID, err, false)
	}
	n.hostInterrupted(a.ID, true)
	n.log.Info("codex turn interrupted", "conversation", a.ID)
	return map[string]any{"stopped": true}, nil
}

// watchCodex reports conversations Codex has updated and turns that start
// or end, every codexPoll.
func (n *Node) watchCodex() {
	defer n.bg.Done()
	t := time.NewTicker(codexPoll)
	defer t.Stop()
	for {
		select {
		case <-n.ctx.Done():
			return
		case <-t.C:
			n.codexTick(n.ctx)
		}
	}
}

func (n *Node) codexTick(ctx context.Context) {
	r, err := n.codexReader()
	if err != nil {
		return
	}
	h := n.codex
	h.mu.Lock()
	since := h.since
	var watched []string
	for id, g := range h.gen {
		if g {
			watched = append(watched, id)
		}
	}
	h.mu.Unlock()
	n.runDueCodexRetries()
	if n.Hub.Len() > 0 && r.ReceiptsChanged(ctx) {
		if event, err := protocol.NewEvent(protocol.EventConversationsChanged, "", n.now().UnixMilli(), map[string]any{"host": hostCodex, "ids": []string{}, "receipts": true}); err == nil {
			n.Hub.Publish(event)
		}
	}
	watched = append(watched, n.activeIn(hostCodex)...) // an end judged by a send still clears the activity
	changed, err := r.Changed(ctx, since)
	if err != nil {
		return
	}
	seen := map[string]codex.Thread{}
	for _, t := range changed {
		seen[t.ID] = t
		since = max(since, t.UpdatedAt)
	}
	for _, id := range watched {
		if _, ok := seen[id]; ok {
			continue
		}
		if t, err := r.Thread(ctx, id); err == nil {
			seen[id] = t
		} else if _, in := n.codexFirst(id); errors.Is(err, codex.ErrNotFound) && !in {
			h.mu.Lock()
			delete(h.gen, id)
			h.mu.Unlock()
		}
	}
	ids := make([]string, 0, len(seen))
	doing := make(map[string]*protocol.Activity, len(seen))
	for id, t := range seen {
		st, err := r.State(t)
		if err != nil {
			continue
		}
		h.mu.Lock()
		// A reservation excludes concurrent delivery, but is not a turn.
		gen := st.Generating || h.firsts[id] != nil
		prev := h.gen[id]
		if gen {
			h.gen[id] = true
		}
		h.mu.Unlock()
		ids = append(ids, id)
		switch {
		case gen && !prev:
			n.EmitData(protocol.EventConversation, id, map[string]any{"type": "codex", "generating": true, "last_rowid": st.LastRow})
			n.hq.turnBegan(id, n.now())
		case !gen && prev:
			n.codexEnd(r, t) // judges the end, then clears h.gen
		case !gen && st.Failure != nil:
			n.observeCodexFailure(t, st)
		}
		doing[id] = codexActivity(st, gen)
	}
	h.mu.Lock()
	h.since = max(h.since, since)
	h.mu.Unlock()
	if len(ids) > 0 {
		n.EmitData(protocol.EventConversationsChanged, "", map[string]any{"ids": ids, "host": "codex"})
	}
	for id, a := range doing {
		n.setActivity(hostCodex, id, a)
	}
	n.noteHost(hostCodex, ids...)
}

// codexActivity is what the rollout says the agent does, for a conversation
// the node has as generating; working while a first turn's rollout lags.
func codexActivity(st codex.State, gen bool) *protocol.Activity {
	switch {
	case !gen:
		return nil
	case st.Activity != nil:
		return st.Activity
	}
	a := activityWorking
	return &a
}

// closeCodex runs once the node's context has ended, which kills the first
// turns' app-servers; it waits for them to exit.
func (n *Node) closeCodex() {
	h := n.codex
	h.mu.Lock()
	h.closed = true
	h.mu.Unlock()
	done := make(chan struct{})
	go func() { h.runs.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		n.log.Warn("codex first turns did not exit in time")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.reader != nil {
		_ = h.reader.Close()
		h.reader = nil
	}
}
