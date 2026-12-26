package node

// Antigravity (Google's agent IDE). List and live state come from the local
// language_server hub on loopback. When the hub is down the list falls back
// to conversation_summaries.db and a read falls back to that conversation's
// own database. Sends need the hub. Message text stays out of the log.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Miks221/tether-public/internal/antigravity"
	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/queue"
	"github.com/Miks221/tether-public/internal/webpush"
)

var (
	agPollFast   = 2 * time.Second
	agPollSlow   = 15 * time.Second
	agSendWait   = 10 * time.Second
	agModelsFor  = 60 * time.Second
	agCallTime   = 10 * time.Second
	agWriteTime  = 30 * time.Second
	agNotRunning = "Antigravity is not running; open it on this computer and try again"
)

type agSendWatch struct {
	sawRun bool
	judged bool
}

type agHost struct {
	enabled bool
	dataDir string
	hub     *antigravity.Hub

	mu        sync.Mutex
	fetchMu   sync.Mutex
	seq       uint64
	applied   uint64
	gen       map[string]bool
	asks      map[string][]antigravity.Ask
	sending   map[string]*agSendWatch
	last      map[string]antigravity.TrajectorySummary
	skipped   map[string]bool // ids the hub has that are not listed (children, internal types)
	lastAt    time.Time
	models    []antigravity.Model
	modelAt   time.Time
	version   string
	down      bool
	beginBusy func()
	endBusy   func()
}

func newAGHost(cfg config.Antigravity) *agHost {
	dir := cfg.Dir()
	return &agHost{
		enabled: cfg.On(),
		dataDir: dir,
		hub:     &antigravity.Hub{Dir: filepath.Join(dir, "daemon")},
		gen:     map[string]bool{},
		asks:    map[string][]antigravity.Ask{},
		sending: map[string]*agSendWatch{},
		last:    map[string]antigravity.TrajectorySummary{},
	}
}

func (n *Node) registerAntigravity() {
	n.Handle(string(capability.AntigravityStatus), n.agStatus)
	n.Handle(string(capability.AntigravityConversationsList), n.agList)
	n.Handle(string(capability.AntigravityConversationRead), n.withOrigin(hostAntigravity, n.agRead))
	n.Handle(string(capability.AntigravityConversationSend), n.agSend)
	n.Handle(string(capability.AntigravityConversationNew), n.agNew)
	n.Handle(string(capability.AntigravityInterrupt), n.agInterrupt)
	n.Handle(string(capability.AntigravityInteractionRespond), n.agRespond)
	n.Handle(string(capability.AntigravityModels), n.agModelsHandler)
}

func (n *Node) watchAntigravity() {
	defer n.bg.Done()
	timer := time.NewTimer(agPollSlow)
	defer timer.Stop()
	for {
		n.pollAntigravity()
		wait := agPollSlow
		if n.agNeedFast() {
			wait = agPollFast
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(wait)
		select {
		case <-n.ctx.Done():
			return
		case <-timer.C:
		}
	}
}

func (n *Node) closeAntigravity() {}

func (n *Node) agNeedFast() bool {
	h := n.ag
	h.mu.Lock()
	ids := make([]string, 0, len(h.last))
	fast := false
	for id := range h.last {
		ids = append(ids, id)
		if h.gen[id] || len(h.asks[id]) > 0 || h.sending[id] != nil {
			fast = true
		}
	}
	h.mu.Unlock()
	if fast {
		return true
	}
	if n.Hub.WatchingAny(ids) {
		return true
	}
	for _, id := range ids {
		if n.Queue.Len(id) > 0 {
			return true
		}
	}
	return false
}

func (n *Node) agReady() error {
	if n.ag == nil || !n.ag.enabled {
		return protocol.NewError(protocol.CodeUnavailable, "Antigravity is disabled")
	}
	return nil
}

func (n *Node) agCall(ctx context.Context, timeout time.Duration, method string, req, resp any) error {
	info, err := n.ag.hub.Discover()
	if err != nil {
		return err
	}
	c := antigravity.NewClient(info.HTTPPort, info.Token, timeout)
	if ctx == nil {
		ctx = n.ctx
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	err = c.Call(ctx, method, req, resp)
	if err != nil {
		s := err.Error()
		if strings.Contains(s, ": 401") || strings.Contains(s, ": 403") || strings.Contains(s, "unavailable") {
			n.ag.hub.Invalidate()
		}
		n.ag.mu.Lock()
		up := !n.ag.down
		n.ag.mu.Unlock()
		if up {
			n.log.Warn("antigravity rpc", "method", method, "err", logReason(s))
		}
		return err
	}
	return nil
}

type agNote struct {
	conv    string
	data    map[string]any
	changed bool
	ask     string
	gone    string // a card of a conversation the hub no longer lists
	end     string // "", "ok", "error", "user_canceled", "interrupted", "stopped"
	began   bool
}

func (n *Node) pollAntigravity() {
	now, fresh, ok := n.agFetchApply()
	if !ok || !fresh {
		return
	}
	n.agRefreshActivity(now)
}

// agFetchApply stamps the RPC with a sequence number taken before the call
// and drops a result older than the last applied snapshot, so an older
// RUNNING cannot overwrite a newer IDLE. pollAntigravity and agListNow both
// go through it.
func (n *Node) agFetchApply() (map[string]antigravity.TrajectorySummary, bool, bool) {
	if n.ag == nil || !n.ag.enabled {
		return nil, false, false
	}
	h := n.ag
	h.fetchMu.Lock()
	h.seq++
	seq := h.seq
	h.fetchMu.Unlock()

	var resp antigravity.GetAllTrajectoriesResponse
	err := n.agCall(n.ctx, agCallTime, "GetAllCascadeTrajectories", antigravity.GetAllTrajectoriesRequest{ExcludeSubtrajectories: true}, &resp)

	h.fetchMu.Lock()
	defer h.fetchMu.Unlock()
	if err != nil {
		if seq <= h.applied {
			return n.agLastClone(), false, true
		}
		h.applied = seq
		n.agHubDown()
		return nil, false, false
	}
	now, skipped := resp.Parents()
	if seq <= h.applied {
		return n.agLastClone(), false, true
	}
	h.mu.Lock()
	h.skipped = skipped
	h.mu.Unlock()
	n.agApply(now)
	h.applied = seq
	return now, true, true
}

func (n *Node) agLastClone() map[string]antigravity.TrajectorySummary {
	h := n.ag
	h.mu.Lock()
	defer h.mu.Unlock()
	return maps.Clone(h.last)
}

func (n *Node) agApply(now map[string]antigravity.TrajectorySummary) {
	h := n.ag
	n.agHubUp()
	h.mu.Lock()
	if info, err := h.hub.Discover(); err == nil {
		h.version = info.Version
	}
	var notes []agNote
	seen := map[string]bool{}
	for id, s := range now {
		seen[id] = true
		old, had := h.last[id]
		gen := antigravity.IsRunning(s.Status)
		asks := antigravity.InteractionAsks(id, s)
		watch := h.sending[id]
		if gen && watch != nil {
			watch.sawRun = true
		}
		was := h.gen[id]
		if was && !gen && (watch == nil || watch.sawRun) {
			n.hq.endSeen(id) // before the flag says idle: judged below (hostqueue.go)
			if watch != nil {
				watch.judged = true
			}
		}
		h.gen[id] = gen
		h.asks[id] = asks
		h.last[id] = s
		if gen && !was {
			notes = append(notes, agNote{conv: id, began: true, data: map[string]any{"type": "antigravity", "generating": true}})
		}
		if was && !gen && (watch == nil || watch.sawRun) {
			reason := antigravity.EndReason(s)
			data := map[string]any{"type": "antigravity", "generating": false, "action": "turn_ended"}
			if reason != "" {
				data["reason"] = reason
			}
			end := "ok"
			if reason != "" {
				end = reason
			}
			notes = append(notes, agNote{conv: id, data: data, changed: true, end: end})
		}
		if !had {
			notes = append(notes, agNote{conv: id, changed: true})
		}
		oldIDs := map[string]bool{}
		for _, a := range antigravity.InteractionAsks(id, old) {
			oldIDs[a.ToolCallID] = true
		}
		for _, a := range asks {
			if !oldIDs[a.ToolCallID] {
				notes = append(notes, agNote{conv: id, ask: a.ToolCallID, data: map[string]any{"type": "antigravity", "ask": a}})
			}
		}
		nowIDs := map[string]bool{}
		for _, a := range asks {
			nowIDs[a.ToolCallID] = true
		}
		for _, a := range antigravity.InteractionAsks(id, old) {
			if !nowIDs[a.ToolCallID] {
				notes = append(notes, agNote{conv: id, data: map[string]any{"type": "antigravity", "ask_cleared": a.ToolCallID}})
			}
		}
	}
	for id := range h.last {
		if seen[id] {
			continue
		}
		if h.gen[id] {
			n.hq.endSeen(id)
			h.gen[id] = false
			notes = append(notes, agNote{conv: id, data: map[string]any{"type": "antigravity", "generating": false}, changed: true, end: "stopped"})
		}
		delete(h.gen, id)
		for _, a := range h.asks[id] {
			notes = append(notes, agNote{conv: id, gone: a.ToolCallID})
		}
		delete(h.asks, id)
		delete(h.last, id)
		notes = append(notes, agNote{conv: id, changed: true})
	}
	h.lastAt = n.now()
	h.mu.Unlock()

	for _, note := range notes {
		if note.began {
			n.hq.turnBegan(note.conv, n.now())
		}
		if tc, ok := note.data["ask_cleared"].(string); ok {
			n.askGone(hostAntigravity, note.conv, tc)
		}
		if note.gone != "" {
			n.askGone(hostAntigravity, note.conv, note.gone)
		}
		if note.data != nil {
			n.EmitData(protocol.EventConversation, note.conv, note.data)
		}
		if note.ask != "" {
			n.askRoute(hostAntigravity, note.conv, note.ask, "")
		}
		switch note.end {
		case "ok":
			n.convPush(webpush.KindDone, hostAntigravity, note.conv, "")
			n.hostEnd(hostAntigravity, note.conv, false)
			n.setActivity(hostAntigravity, note.conv, nil)
		case "error":
			n.convPush(webpush.KindError, hostAntigravity, note.conv, "")
			n.hostEnd(hostAntigravity, note.conv, true)
			n.setActivity(hostAntigravity, note.conv, nil)
		case "user_canceled", "interrupted", "stopped":
			n.hostEnd(hostAntigravity, note.conv, true)
			n.setActivity(hostAntigravity, note.conv, nil)
		}
		if note.changed {
			n.EmitData(protocol.EventConversationsChanged, "", map[string]any{"ids": []string{note.conv}, "host": hostAntigravity})
		}
	}
	if len(notes) > 0 {
		n.noteHost(hostAntigravity)
	}
}

func (n *Node) agHubDown() {
	h := n.ag
	h.mu.Lock()
	if h.down {
		h.mu.Unlock()
		return
	}
	h.down = true
	var ids []string
	for id, on := range h.gen {
		if on {
			n.hq.endSeen(id)
			h.gen[id] = false
			ids = append(ids, id)
		}
	}
	h.mu.Unlock()
	n.log.Warn("antigravity hub down")
	for _, id := range ids {
		n.EmitData(protocol.EventConversation, id, map[string]any{"type": "antigravity", "generating": false})
		n.hostEnd(hostAntigravity, id, true)
		n.setActivity(hostAntigravity, id, nil)
	}
	if len(ids) > 0 {
		n.noteHost(hostAntigravity)
	}
}

func (n *Node) agHubUp() {
	h := n.ag
	h.mu.Lock()
	if !h.down {
		h.mu.Unlock()
		return
	}
	h.down = false
	h.mu.Unlock()
	n.log.Info("antigravity hub up")
}

func (n *Node) agRefreshActivity(now map[string]antigravity.TrajectorySummary) {
	for id, s := range now {
		if !antigravity.IsRunning(s.Status) || antigravity.HasAsk(s) {
			n.setActivity(hostAntigravity, id, nil)
			continue
		}
		off := s.StepCount - 3
		if off < 0 {
			off = 0
		}
		var resp antigravity.GetStepsResponse
		if err := n.agCall(n.ctx, agCallTime, "GetCascadeTrajectorySteps", antigravity.GetStepsRequest{CascadeID: id, StepOffset: off}, &resp); err != nil {
			n.setActivity(hostAntigravity, id, &protocol.Activity{Kind: protocol.ActivityWorking})
			continue
		}
		n.setActivity(hostAntigravity, id, antigravity.ActivityOf(resp.Steps))
	}
}

func (n *Node) agStatus(_ context.Context, _ Caller, _ json.RawMessage) (any, error) {
	h := n.ag
	out := map[string]any{"enabled": h.enabled}
	if !h.enabled {
		return out, nil
	}
	h.mu.Lock()
	gen, ask := 0, 0
	for id, on := range h.gen {
		if on {
			gen++
		}
		_ = id
	}
	for id, s := range h.last {
		if antigravity.HasAsk(s) || len(h.asks[id]) > 0 {
			ask++
		}
	}
	ver := h.version
	h.mu.Unlock()
	_, err := h.hub.Discover()
	out["connected"] = err == nil
	out["version"] = ver
	out["generating"] = gen
	out["questions"] = ask
	return out, nil
}

func (n *Node) agList(_ context.Context, _ Caller, args json.RawMessage) (any, error) {
	if err := n.agReady(); err != nil {
		return nil, err
	}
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
	if a.Limit <= 0 {
		a.Limit = db.DefaultLimit
	}
	if a.Limit > db.MaxLimit {
		a.Limit = db.MaxLimit
	}
	hubList, fromHub := n.agListNow()
	off, _ := antigravity.OfflineList(n.ag.dataDir)
	h := n.ag
	var list []db.Conversation
	if fromHub {
		h.mu.Lock()
		skipped := h.skipped
		h.mu.Unlock()
		list = antigravity.MergeList(hubList, skipped, off)
	} else {
		list = off
		antigravity.SortList(list)
	}
	out := make([]db.Conversation, 0, len(list))
	h.mu.Lock()
	for _, c := range list {
		if a.Workspace != "" && c.Workspace != a.Workspace {
			continue
		}
		if !fromHub {
			c.Offline = true
			c.Generating = false
			c.Asking = false
		} else {
			c.Generating = h.gen[c.ID]
			c.Asking = len(h.asks[c.ID]) > 0 || antigravity.HasAsk(h.last[c.ID])
			if c.Generating {
				c.Status = "generating"
			}
		}
		out = append(out, c)
		if len(out) == a.Limit {
			break
		}
	}
	h.mu.Unlock()
	for i := range out {
		c := &out[i]
		c.Activity = n.rowActivity(hostAntigravity, c.ID, c.Generating && !c.Asking)
	}
	n.noteHost(hostAntigravity)
	return out, nil
}

func (n *Node) agListNow() ([]db.Conversation, bool) {
	now, _, ok := n.agFetchApply()
	if !ok {
		return nil, false
	}
	out := make([]db.Conversation, 0, len(now))
	for _, s := range now {
		out = append(out, antigravity.ListItem(s))
	}
	return out, true
}

type agPage struct {
	db.Page
	Generating bool               `json:"generating"`
	Asks       []antigravity.Ask  `json:"asks"`
	Activity   *protocol.Activity `json:"activity"`
	Offline    bool               `json:"offline"`
}

func (n *Node) agRead(_ context.Context, _ Caller, args json.RawMessage) (any, error) {
	if err := n.agReady(); err != nil {
		return nil, err
	}
	var a struct {
		ID          string `json:"id"`
		AfterRowID  int64  `json:"after_rowid"`
		BeforeRowID int64  `json:"before_rowid"`
		Limit       int    `json:"limit"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if !antigravity.ValidID(a.ID) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "invalid Antigravity conversation id")
	}
	off := 0
	lim := a.Limit
	if lim <= 0 {
		lim = db.DefaultLimit
	}
	h := n.ag
	h.mu.Lock()
	s, ok := h.last[a.ID]
	h.mu.Unlock()
	switch {
	case a.BeforeRowID > 0:
		off = int(a.BeforeRowID) - 1 - lim
	case a.AfterRowID > 0:
		off = int(a.AfterRowID)
	case ok:
		off = s.StepCount - lim
	}
	if off < 0 {
		off = 0
	}
	var resp antigravity.GetStepsResponse
	if err := n.agCall(n.ctx, agCallTime, "GetCascadeTrajectorySteps", antigravity.GetStepsRequest{CascadeID: a.ID, StepOffset: off}, &resp); err != nil {
		if !agUnreachable(err) {
			return nil, protocol.NewError(protocol.CodeUnavailable, "Antigravity history unavailable")
		}
		return n.agReadOffline(a.ID, a.AfterRowID, a.BeforeRowID, a.Limit)
	}
	rows := antigravity.Rows(resp.Steps)
	if off > 0 {
		for i := range rows {
			rows[i].RowID += int64(off)
			rows[i].ID = fmt.Sprintf("%d", rows[i].RowID)
		}
	}
	page := antigravity.SliceBubbles(rows, a.AfterRowID, a.BeforeRowID, a.Limit)
	h.mu.Lock()
	gen := h.gen[a.ID]
	asks := append([]antigravity.Ask(nil), h.asks[a.ID]...)
	h.mu.Unlock()
	if asks == nil {
		asks = []antigravity.Ask{}
	}
	return agPage{Page: page, Generating: gen, Asks: asks, Activity: n.activityOf(hostAntigravity, a.ID)}, nil
}

func (n *Node) agReadOffline(id string, after, before int64, limit int) (any, error) {
	steps, base, err := antigravity.OfflineSteps(n.ag.dataDir, id)
	if err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "Antigravity history unavailable")
	}
	rows := antigravity.Rows(steps)
	if base > 0 {
		for i := range rows {
			rows[i].RowID += int64(base)
			rows[i].ID = fmt.Sprintf("%d", rows[i].RowID)
		}
	}
	page := antigravity.SliceBubbles(rows, after, before, limit)
	return agPage{Page: page, Asks: []antigravity.Ask{}, Offline: true}, nil
}

func agUnreachable(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "hub not found") || strings.Contains(s, "hub refused") || strings.Contains(s, ": unavailable")
}

func agDown(err error) error {
	if agUnreachable(err) {
		return protocol.NewError(protocol.CodeUnavailable, "%s", agNotRunning)
	}
	return protocol.NewError(protocol.CodeUnavailable, "Antigravity hub unavailable")
}

func (n *Node) agSend(ctx context.Context, c Caller, args json.RawMessage) (any, error) {
	if err := n.agReady(); err != nil {
		return nil, err
	}
	var a struct {
		ID          string   `json:"id"`
		Text        string   `json:"text"`
		Model       string   `json:"model"`
		Effort      string   `json:"effort"`
		Attachments []string `json:"attachments,omitempty"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if len(a.Attachments) > 0 {
		return nil, attachRefused("Antigravity")
	}
	if !antigravity.ValidID(a.ID) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "invalid Antigravity conversation id")
	}
	if !promptText(a.Text) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "text must be non-empty, at most 64 KiB")
	}
	rawModel, err := n.agCheckModel(ctx, strings.TrimSpace(a.Model), strings.TrimSpace(a.Effort))
	if err != nil {
		return nil, err
	}
	n.clientSend(a.ID)
	done, _, err := n.lineUp(ctx, a.ID)
	if err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "send: an earlier send to this conversation has not settled")
	}
	defer done()
	queued := func(kick bool) (any, error) {
		return n.hostEnqueue(hostAntigravity, a.ID, a.Text, strings.TrimSpace(a.Model), "", sendSource(c), c.Share, nil, nil, kick)
	}
	if busy := n.agBusy(a.ID); busy || n.Queue.Len(a.ID) > 0 {
		return queued(!busy)
	}
	if !n.ag.claim(a.ID) {
		return queued(false)
	}
	defer n.ag.release(a.ID)
	running, err := n.agDeliver(ctx, a.ID, a.Text, rawModel, c.Share)
	if err != nil {
		return nil, err
	}
	n.log.Info("antigravity message sent", "conversation", a.ID, "text_bytes", len(a.Text))
	n.agAfterDeliver(a.ID, running)
	return map[string]any{"sent": true}, nil
}

func (n *Node) agDeliver(ctx context.Context, id, text string, model json.RawMessage, share string) (bool, error) {
	h := n.ag
	h.mu.Lock()
	before := h.last[id]
	h.mu.Unlock()
	req := antigravity.SendRequest{
		CascadeID:       id,
		Items:           []antigravity.TextOrScope{{Text: text}},
		ClientMessageID: uuid4(),
	}
	mode := n.executionMode(hostAntigravity)
	if share != "" && mode != "native" {
		mode = "ask"
	}
	tools := antigravity.TerminalPreference(mode)
	if len(model) > 0 || tools != nil {
		req.CascadeConfig = &antigravity.CascadeConfig{PlannerConfig: &antigravity.PlannerConfig{RequestedModel: model, ToolConfig: tools}}
	}
	if err := n.agCall(ctx, agWriteTime, "SendUserCascadeMessage", req, nil); err != nil {
		return false, agDown(err)
	}
	n.hq.turnBegan(id, n.now())
	deadline := time.Now().Add(agSendWait)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return false, errHostUncertain
		case <-time.After(200 * time.Millisecond):
		}
		n.pollAntigravity()
		h.mu.Lock()
		s := h.last[id]
		h.mu.Unlock()
		if antigravity.IsRunning(s.Status) {
			return true, nil
		}
		if s.StepCount > before.StepCount {
			return false, nil
		}
	}
	return false, protocol.NewError(protocol.CodeUnavailable, "failed: unconfirmed")
}

func (n *Node) agAfterDeliver(id string, running bool) {
	if running {
		n.EmitData(protocol.EventConversation, id, map[string]any{"type": "antigravity", "generating": true, "action": "sent"})
		return
	}
	h := n.ag
	h.mu.Lock()
	watch := h.sending[id]
	if watch != nil && (watch.sawRun || watch.judged) {
		h.mu.Unlock()
		return
	}
	if watch != nil {
		watch.judged = true
	}
	n.hq.endSeen(id)
	h.gen[id] = false
	s := h.last[id]
	h.mu.Unlock()
	data := map[string]any{"type": "antigravity", "generating": false, "action": "turn_ended"}
	reason := antigravity.EndReason(s)
	if reason != "" {
		data["reason"] = reason
	}
	n.EmitData(protocol.EventConversation, id, data)
	switch reason {
	case "error":
		n.convPush(webpush.KindError, hostAntigravity, id, "")
		n.hostEnd(hostAntigravity, id, true)
	case "user_canceled", "interrupted":
		n.hostEnd(hostAntigravity, id, true)
	default:
		n.convPush(webpush.KindDone, hostAntigravity, id, "")
		n.hostEnd(hostAntigravity, id, false)
	}
	n.setActivity(hostAntigravity, id, nil)
	n.EmitData(protocol.EventConversationsChanged, "", map[string]any{"ids": []string{id}, "host": hostAntigravity})
	n.noteHost(hostAntigravity)
}

func (n *Node) agNew(ctx context.Context, c Caller, args json.RawMessage) (any, error) {
	if err := n.agReady(); err != nil {
		return nil, err
	}
	var a struct {
		Workspace   string   `json:"workspace"`
		Prompt      string   `json:"prompt"`
		Text        string   `json:"text"`
		Model       string   `json:"model"`
		Effort      string   `json:"effort"`
		Attachments []string `json:"attachments,omitempty"`
		From        string   `json:"from,omitempty"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	from, err := n.parseOrigin(c, a.From)
	if err != nil {
		return nil, err
	}
	if len(a.Attachments) > 0 {
		return nil, attachRefused("Antigravity")
	}
	text := a.Prompt
	if text == "" {
		text = a.Text
	}
	if !promptText(text) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "prompt required (at most 64 KiB)")
	}
	ws, err := n.projectFolder(a.Workspace, "Antigravity", n.ag.dataDir)
	if err != nil {
		return nil, err
	}
	rawModel, err := n.agCheckModel(ctx, strings.TrimSpace(a.Model), strings.TrimSpace(a.Effort))
	if err != nil {
		return nil, err
	}
	start := antigravity.StartCascadeRequest{
		WorkspaceUris:  []string{antigravity.FileURI(ws)},
		Source:         "CORTEX_TRAJECTORY_SOURCE_INTERACTIVE_CASCADE",
		TrajectoryType: "CORTEX_TRAJECTORY_TYPE_CASCADE",
		RequestedModel: modelEnum(rawModel),
	}
	var resp antigravity.StartCascadeResponse
	n.beginBusy()
	err = n.agCall(ctx, agWriteTime, "StartCascade", start, &resp)
	n.endBusy()
	if err != nil || !antigravity.ValidID(resp.CascadeID) {
		if agUnreachable(err) {
			return nil, protocol.NewError(protocol.CodeUnavailable, "%s", agNotRunning)
		}
		return nil, protocol.NewError(protocol.CodeUnavailable, "Antigravity did not start a conversation")
	}
	if !n.ag.claim(resp.CascadeID) {
		return nil, protocol.NewError(protocol.CodeUnavailable, "send: an earlier send to this conversation has not settled")
	}
	defer n.ag.release(resp.CascadeID)
	n.keepOrigin(hostAntigravity, resp.CascadeID, ws, from)
	running, err := n.agDeliver(ctx, resp.CascadeID, text, rawModel, c.Share)
	if err != nil {
		return nil, err
	}
	n.log.Info("antigravity conversation started", "conversation", resp.CascadeID, "text_bytes", len(text))
	n.agAfterDeliver(resp.CascadeID, running)
	n.EmitData(protocol.EventConversationsChanged, "", map[string]any{"ids": []string{resp.CascadeID}, "host": hostAntigravity})
	return map[string]any{"conversation": resp.CascadeID}, nil
}

func (n *Node) agInterrupt(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
	if err := n.agReady(); err != nil {
		return nil, err
	}
	var a struct {
		ID string `json:"id"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if !antigravity.ValidID(a.ID) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "invalid Antigravity conversation id")
	}
	if err := n.agCall(ctx, agCallTime, "CancelCascadeInvocation", antigravity.CancelRequest{CascadeID: a.ID}, nil); err != nil {
		return nil, agDown(err)
	}
	n.hostInterrupted(a.ID, n.agBusy(a.ID))
	n.log.Info("antigravity interrupt", "conversation", a.ID)
	return map[string]any{"stopped": true}, nil
}

func (n *Node) agRespond(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
	if err := n.agReady(); err != nil {
		return nil, err
	}
	var a struct {
		ID         string                  `json:"id"`
		ToolCallID string                  `json:"tool_call_id"`
		OptionID   string                  `json:"option_id"`
		Answer     string                  `json:"answer"`
		Text       string                  `json:"text"`
		Dismiss    bool                    `json:"dismiss"`
		Answers    []antigravity.AskAnswer `json:"answers"`
		Agent      string                  `json:"agent,omitempty"`
		Token      string                  `json:"token,omitempty"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if !antigravity.ValidID(a.ID) || a.ToolCallID == "" {
		return nil, protocol.NewError(protocol.CodeBadRequest, "id and tool_call_id required")
	}
	n.pollAntigravity()
	h := n.ag
	h.mu.Lock()
	s := h.last[a.ID]
	asks := h.asks[a.ID]
	h.mu.Unlock()
	var ask *antigravity.Ask
	for i := range asks {
		if asks[i].ToolCallID == a.ToolCallID {
			ask = &asks[i]
			break
		}
	}
	if ask == nil {
		return map[string]any{"resolved": true}, nil
	}
	if err := n.checkAgentAnswer(ctx, hostAntigravity, a.ID, a.ToolCallID, askInfo{host: hostAntigravity}, "", a.Agent, a.Token, true); err != nil {
		return nil, err
	}
	if ask.Shortened && (ask.Kind == "permission" && a.OptionID != "deny" || ask.Kind == "command" && a.OptionID != "skip") {
		return nil, protocol.NewError(protocol.CodeBadRequest, "this request was cut to fit; it can only be refused here")
	}
	inter := antigravity.CascadeUserInteraction{TrajectoryID: antigravity.InteractionTrajectoryID(s), StepIndex: ask.StepIndex}
	switch ask.Kind {
	case "permission":
		allow := a.OptionID == "allow"
		if a.OptionID != "allow" && a.OptionID != "deny" {
			return nil, protocol.NewError(protocol.CodeBadRequest, "an approval request takes one of its option ids")
		}
		inter.Permission = &antigravity.PermissionDecision{Allow: allow, Scope: "PERMISSION_SCOPE_ONCE"}
	case "command":
		line := ""
		for _, w := range s.WaitingSteps {
			if w.StepIndex == ask.StepIndex && w.Step.RunCommand != nil {
				line = w.Step.RunCommand.Line()
			}
		}
		confirm := a.OptionID == "confirm"
		inter.RunCommand = &antigravity.RunCommandDecision{Confirm: confirm, ProposedCommandLine: line}
	case "question":
		if a.Dismiss || a.OptionID == "dismiss" {
			inter.AskQuestion = &antigravity.QuestionDecision{Cancelled: true}
			break
		}
		text := a.Answer
		if text == "" {
			text = a.Text
		}
		resps, err := antigravity.QuestionResponses(*ask, a.Answers, a.OptionID, text)
		if err != nil {
			return nil, protocol.NewError(protocol.CodeBadRequest, "a question takes an answer or dismiss")
		}
		inter.AskQuestion = &antigravity.QuestionDecision{Responses: resps}
	case "approval":
		inter.ApprovalInteraction = &antigravity.ApprovalDecision{Confirm: a.OptionID == "confirm" || a.OptionID == "allow"}
	default:
		return nil, protocol.NewError(protocol.CodeUnsupported, "this Antigravity card is handled on the computer")
	}
	if err := n.agCall(ctx, agWriteTime, "HandleCascadeUserInteraction", antigravity.HandleInteractionRequest{CascadeID: a.ID, Interaction: inter}, nil); err != nil {
		return nil, agDown(err)
	}
	n.log.Info("antigravity request answered", "conversation", a.ID, "kind", ask.Kind)
	n.askGone(hostAntigravity, a.ID, a.ToolCallID)
	n.EmitData(protocol.EventConversation, a.ID, map[string]any{"type": "antigravity", "ask_cleared": a.ToolCallID})
	n.noteHost(hostAntigravity)
	return map[string]any{"answered": true}, nil
}

func (n *Node) agModelsHandler(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
	if err := n.agReady(); err != nil {
		return nil, err
	}
	var a struct {
		Effort string `json:"effort"`
	}
	if len(args) > 0 && string(args) != "null" {
		_ = decodeArgs(args, &a)
	}
	if strings.TrimSpace(a.Effort) != "" {
		return nil, protocol.NewError(protocol.CodeBadRequest, "refused: no effort choice")
	}
	models, err := n.agCachedModels(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(models))
	cur := ""
	for _, m := range models {
		item := map[string]any{"id": m.ID, "display": m.Name}
		if m.Default {
			item["default"] = true
			cur = m.ID
		}
		out = append(out, item)
	}
	res := map[string]any{"models": out}
	if cur != "" {
		res["current"] = map[string]string{"model_id": cur}
	}
	return res, nil
}

func (n *Node) agCachedModels(ctx context.Context) ([]antigravity.Model, error) {
	h := n.ag
	h.mu.Lock()
	if time.Since(h.modelAt) < agModelsFor && h.models != nil {
		out := append([]antigravity.Model(nil), h.models...)
		h.mu.Unlock()
		return out, nil
	}
	h.mu.Unlock()
	var models []antigravity.Model
	var data antigravity.GetModelConfigDataResponse
	if err := n.agCall(ctx, agCallTime, "GetCascadeModelConfigData", struct{}{}, &data); err == nil && len(data.ClientModelConfigs) > 0 {
		var def json.RawMessage
		if data.DefaultOverrideModelConfig != nil {
			def = data.DefaultOverrideModelConfig.ModelOrAlias
		}
		models = antigravity.ModelsOf(data.ClientModelConfigs, def)
	} else {
		var resp antigravity.GetModelsResponse
		if err := n.agCall(ctx, agCallTime, "GetCascadeModelConfigs", struct{}{}, &resp); err != nil {
			return nil, agDown(err)
		}
		models = antigravity.ModelsOf(resp.ClientModelConfigs, nil)
	}
	h.mu.Lock()
	h.models, h.modelAt = models, time.Now()
	h.mu.Unlock()
	return models, nil
}

// agCheckModel gives the requestedModel for a send. The hub fails a send
// without one ("plan model not specified"), so no model means the Default.
func (n *Node) agCheckModel(ctx context.Context, model, effort string) (json.RawMessage, error) {
	if effort != "" {
		return nil, protocol.NewError(protocol.CodeBadRequest, "refused: no effort choice")
	}
	models, err := n.agCachedModels(ctx)
	if err != nil {
		return nil, err
	}
	if model == "" {
		if raw := antigravity.DefaultModel(models); raw != nil {
			return raw, nil
		}
		return nil, protocol.NewError(protocol.CodeUnavailable, "no default model; nothing was sent")
	}
	for _, m := range models {
		if m.ID == model {
			return m.Raw, nil
		}
	}
	return nil, protocol.NewError(protocol.CodeBadRequest, "unknown model; nothing was sent")
}

func (h *agHost) claim(id string) bool {
	h.mu.Lock()
	if h.sending[id] != nil {
		h.mu.Unlock()
		return false
	}
	h.sending[id] = &agSendWatch{}
	begin := h.beginBusy
	h.mu.Unlock()
	if begin != nil {
		begin()
	}
	return true
}

func (h *agHost) release(id string) {
	h.mu.Lock()
	_, held := h.sending[id]
	delete(h.sending, id)
	end := h.endBusy
	h.mu.Unlock()
	if held && end != nil {
		end()
	}
}

func (n *Node) agBusy(id string) bool {
	h := n.ag
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.gen[id] || h.sending[id] != nil || len(h.asks[id]) > 0 {
		return true
	}
	return false
}

func (n *Node) agReading(_ context.Context, conv string) hostReading {
	if n.ag == nil || !n.ag.enabled {
		return readingUnknown
	}
	h := n.ag
	h.mu.Lock()
	_, known := h.last[conv]
	fresh := time.Since(h.lastAt) < 5*time.Second
	down := h.down
	h.mu.Unlock()
	if down {
		return readingUnknown
	}
	if !known || !fresh {
		n.pollAntigravity()
	}
	h.mu.Lock()
	_, known = h.last[conv]
	fresh = time.Since(h.lastAt) < 5*time.Second
	down, skipped := h.down, h.skipped[conv]
	h.mu.Unlock()
	if !known {
		// A cascade only runs while the hub has it loaded, so one the
		// hub just listed without it, but that Antigravity keeps on disk,
		// is idle. Otherwise a queue on it would wait until someone opened it.
		if down || !fresh || skipped || !n.agOnDisk(conv) {
			return readingUnknown
		}
		if n.agBusy(conv) {
			return readingBusy
		}
		return readingIdle
	}
	if n.agBusy(conv) {
		return readingBusy
	}
	return readingIdle
}

func (n *Node) agOnDisk(conv string) bool {
	off, err := antigravity.OfflineList(n.ag.dataDir)
	if err != nil {
		return false
	}
	for _, c := range off {
		if c.ID == conv {
			return true
		}
	}
	return false
}

func (n *Node) agQueueDeliver(ctx context.Context, conv string, it queue.Item) error {
	if err := n.agReady(); err != nil {
		return err
	}
	rawModel, err := n.agCheckModel(ctx, it.Model, it.Effort)
	if err != nil {
		return err
	}
	if n.agBusy(conv) || !n.ag.claim(conv) {
		return errHostBusy
	}
	defer n.ag.release(conv)
	running, err := n.agDeliver(ctx, conv, it.Text, rawModel, it.Share)
	if err != nil {
		var pe *protocol.Error
		if errors.As(err, &pe) && pe.Message == "failed: unconfirmed" {
			return errHostUncertain
		}
		return err
	}
	n.log.Info("antigravity message sent", "conversation", conv, "text_bytes", len(it.Text), "item", it.ID)
	n.agAfterDeliver(conv, running)
	return nil
}

func modelEnum(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var o struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(raw, &o)
	return o.Model
}

func uuid4() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return hex.EncodeToString(b[0:4]) + "-" + hex.EncodeToString(b[4:6]) + "-" + hex.EncodeToString(b[6:8]) + "-" + hex.EncodeToString(b[8:10]) + "-" + hex.EncodeToString(b[10:])
}
