package node

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"os"
	"path/filepath"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/cursor/molten"
	"github.com/Miks221/tether-public/internal/cursor/transcript"
	"github.com/Miks221/tether-public/internal/protocol"
)

// History is the read-only conversation source (Cursor's state.vscdb).
type History interface {
	List(ctx context.Context, opt db.ListOptions) ([]db.Conversation, error)
	Read(ctx context.Context, conversation string, opt db.ReadOptions) (db.Page, error)
}

// SetHistory replaces the history source (tests, or a reader opened elsewhere).
func (n *Node) SetHistory(h History) {
	n.mu.Lock()
	n.hist = h
	n.mu.Unlock()
}

// history opens state.vscdb on first use so a node can run before Cursor
// has ever started on this machine. A maintenance hold refuses it. The
// reader it opened is checked against the file first: one that was replaced
// or removed since (a cleanup that swaps the database) is closed, and a
// replaced file gets a new reader, whose index starts over.
func (n *Node) history() (History, error) {
	n.mu.Lock()
	if n.heldLocked() {
		err := n.holdErrorLocked()
		n.mu.Unlock()
		return nil, err
	}
	path := n.historyPathLocked()
	if n.hist != nil && n.reader == nil {
		h := n.hist // set by SetHistory
		n.mu.Unlock()
		return h, nil
	}
	if n.hist != nil {
		fi, err := os.Stat(path)
		if err == nil && os.SameFile(fi, n.readerFile) {
			h := n.hist
			n.mu.Unlock()
			return h, nil
		}
		old := n.reader
		n.reader, n.hist, n.readerFile = nil, nil, nil
		n.mu.Unlock()
		n.log.Info("history file changed; reopening", "missing", err != nil)
		_ = old.Close()
		n.mu.Lock()
		if n.hist != nil || n.heldLocked() { // another caller got there first, or a hold began
			n.mu.Unlock()
			return n.history()
		}
	}
	defer n.mu.Unlock()
	if n.histErr != nil && n.now().Before(n.histRetry) {
		return nil, n.histErr // the last open failed recently; do not hammer the disk or the log
	}
	version := n.cfg.Cursor.Version
	if version == "" {
		version = db.V3_23_12.Version
	}
	m, ok := db.MappingFor(version)
	if !ok {
		return nil, protocol.NewError(protocol.CodeUnavailable, "no history mapping for Cursor %s", version)
	}
	fi, err := os.Stat(path)
	var r *db.Reader
	if err == nil {
		r, err = db.Open(path, m, n.log)
	}
	if err != nil {
		n.log.Warn("history unavailable", "err", err.Error())
		n.histErr = protocol.NewError(protocol.CodeUnavailable, "conversation history unavailable")
		n.histRetry = n.now().Add(30 * time.Second)
		return nil, n.histErr
	}
	n.reader, n.hist, n.readerFile, n.histErr = r, r, fi, nil
	return r, nil
}

func (n *Node) historyPathLocked() string {
	if n.cfg.Cursor.StateDB != "" {
		return n.cfg.Cursor.StateDB
	}
	return db.DefaultPath()
}

// closeHistory closes the reader history() opened, if any, waiting up to
// limit for the statements still running; it reports whether it closed.
// The next history() opens a new one.
func (n *Node) closeHistory(limit time.Duration) bool {
	n.mu.Lock()
	r := n.reader
	if r != nil {
		n.reader, n.hist, n.readerFile = nil, nil, nil
	}
	n.histErr = nil
	n.mu.Unlock()
	if r == nil {
		return true
	}
	done := make(chan struct{})
	go func() { _ = r.Close(); close(done) }()
	select {
	case <-done:
		return true
	case <-time.After(limit):
		return false
	}
}

func (n *Node) registerHistory() {
	n.Handle(string(capability.ConversationsList), n.listConversations)
	n.Handle(string(capability.ConversationRead), n.withOrigin(hostCursor, n.readConversation))
	n.Handle(string(capability.ConversationImage), n.readImage)
	n.Handle(string(capability.ConversationPreview), n.readPreview)
}

func (n *Node) listConversations(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		Limit     int    `json:"limit"`
		Workspace string `json:"workspace"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	opt := db.ListOptions{Limit: a.Limit, Workspace: a.Workspace}
	if n.moltenListing() {
		rows, truncated, err := n.mergedList(ctx, opt)
		if err != nil {
			return nil, err
		}
		if truncated {
			if rows == nil {
				rows = []db.Conversation{}
			}
			return conversationList{Conversations: rows, Truncated: true}, nil
		}
		return rows, nil
	}
	return n.legacyList(ctx, opt)
}

// conversationList is a conversations.list body whose old-library walk hit
// the page cap before the workspace list was stable or the library ended.
// An ordinary list stays a bare array.
type conversationList struct {
	Conversations []db.Conversation `json:"conversations"`
	Truncated     bool              `json:"truncated"`
}

// legacyList is the old library's rows with what the node knows of them:
// hooks, windows, sidebars.
func (n *Node) legacyList(ctx context.Context, opt db.ListOptions) ([]db.Conversation, error) {
	h, err := n.history()
	if err != nil {
		return nil, err
	}
	list, err := h.List(ctx, opt)
	if err != nil {
		n.log.Warn("history list failed", "err", err.Error())
		return nil, protocol.NewError(protocol.CodeUnavailable, "conversation history unavailable")
	}
	start := n.cursorMainStart()
	n.mu.Lock()
	side, known, cut := n.sidebarLocked()
	n.mu.Unlock()
	for i := range list {
		c := &list[i]
		asking := n.cursorAsking(c.ID)
		c.Generating, c.Status = n.cursorRow(*c, start, asking)
		c.Generating, asking, c.Unread = sidebarRow(side, known, cut, c.ID, c.Generating, asking)
		if c.Generating {
			c.Status = "generating"
		} else if asking {
			c.Asking = true
		}
		c.Activity = n.rowActivity(hostCursor, c.ID, c.Generating && !c.Asking)
		if c.Workspace == "" {
			c.Workspace = n.Workspace(c.ID)
		}
	}
	return list, nil
}

// How far a workspace list may walk the old library. Rows Molten has moved
// to another workspace do not count toward the caller's limit, so one page
// of db.MaxLimit can be entirely dropped. Ten pages is 5000 rows.
const (
	legacyListPages = 10
	legacyListScan  = 5000
)

// mergedList is the old library's rows and the Molten library's, one row
// per conversation, each with its source. Molten's own row stands for a
// conversation it holds: its title, time, unread and workspace, and its
// state from the daemon while the daemon answers. Archived sessions, a
// subagent's and side chats are left out. Either library alone is enough.
// Inside a workspace the old library is read newest-first, a page at a
// time, until the merged rows that still match fill the caller's limit or
// the page cap is hit. Hitting that cap is not the same as reading the
// library to the end: the result is marked truncated. An id seen on only
// one side is read from the other without the workspace filter, so a
// shared id keeps Molten's workspace. That extra read failing fails the
// list. The workspace filter and the caller's limit apply after the merge.
func (n *Node) mergedList(ctx context.Context, opt db.ListOptions) ([]db.Conversation, bool, error) {
	limit := opt.Limit
	if limit <= 0 {
		limit = db.DefaultLimit
	}
	limit = min(limit, db.MaxLimit)
	scan := db.ListOptions{Limit: db.MaxLimit, Workspace: opt.Workspace}
	mol, listed, merr := n.moltenRows(ctx, scan)
	var legacy []db.Conversation
	var truncated bool
	var lerr error
	if opt.Workspace == "" {
		legacy, lerr = n.legacyList(ctx, scan)
	} else {
		var omit map[string]bool
		if merr == nil {
			omit = n.moltenOmitted(ctx, listed)
		}
		legacy, truncated, lerr = n.pageLegacyWorkspace(ctx, opt.Workspace, limit, &mol, merr == nil, listed, omit)
	}
	if lerr != nil && merr != nil {
		return nil, false, lerr
	}
	if lerr == nil && merr == nil {
		var cerr error
		legacy, mol, cerr = n.moltenCounterparts(ctx, legacy, mol, true, true)
		if cerr != nil {
			return nil, false, cerr
		}
	}
	var omit map[string]bool
	if merr == nil {
		omit = n.moltenOmitted(ctx, listed)
	}
	out := mergeMoltenLists(legacy, mol, omit, listed)
	if opt.Workspace != "" {
		kept := make([]db.Conversation, 0, len(out))
		for _, c := range out {
			if db.WorkspaceMatch(opt.Workspace, c.Workspace) {
				kept = append(kept, c)
			}
		}
		out = kept
	}
	sortConversations(out)
	if len(out) > limit {
		out = out[:limit]
	}
	// A later page that failed after rows were already read is not turned
	// into success just because the rows already in hand fill limit.
	// No rows from the old library still leaves Molten's own list.
	if lerr != nil && len(legacy) > 0 {
		return nil, false, lerr
	}
	return out, truncated && lerr == nil, nil
}

// pageLegacyWorkspace reads the old library for workspace, newest first,
// until the merged rows that still match are a stable top of limit, the
// library is exhausted, or legacyListPages / legacyListScan is reached.
// truncated is that cap: the walk stopped with a full page still able to
// change the top. Each page's ids are the only ones read from Molten.
func (n *Node) pageLegacyWorkspace(ctx context.Context, workspace string, limit int, mol *[]db.Conversation, moltenOK, listed bool, omit map[string]bool) ([]db.Conversation, bool, error) {
	var legacy []db.Conversation
	var beforeID string
	var beforeAt int64
	scanned, pages := 0, 0
	for pages < legacyListPages && scanned < legacyListScan {
		opt := db.ListOptions{Limit: db.MaxLimit, Workspace: workspace, BeforeID: beforeID, BeforeAt: beforeAt, NoRefresh: pages > 0}
		page, err := n.legacyList(ctx, opt)
		if err != nil {
			if pages == 0 {
				return nil, false, err
			}
			if legacyTopStable(legacy, *mol, omit, listed, workspace, limit, beforeAt, beforeID) {
				return legacy, false, nil
			}
			return legacy, false, err
		}
		if len(page) == 0 {
			return legacy, false, nil
		}
		pages++
		scanned += len(page)
		legacy = append(legacy, page...)
		if moltenOK {
			need := idsMissing(*mol, page)
			if len(need) > 0 {
				extra, _, err := n.moltenRows(ctx, db.ListOptions{Only: need})
				if err != nil {
					n.log.Warn("history list failed", "err", err.Error())
					return legacy, false, unavailableHistory(err)
				}
				*mol = append(*mol, extra...)
			}
		}
		last := page[len(page)-1]
		if last.ID == beforeID && last.UpdatedAt == beforeAt {
			return legacy, false, nil
		}
		beforeID, beforeAt = last.ID, last.UpdatedAt
		if len(page) < db.MaxLimit {
			return legacy, false, nil
		}
		if legacyTopStable(legacy, *mol, omit, listed, workspace, limit, beforeAt, beforeID) {
			return legacy, false, nil
		}
	}
	return legacy, true, nil
}

// unavailableHistory is a list failure in the form conversations.list
// already uses. An error that is already that form is kept.
func unavailableHistory(err error) error {
	var pe *protocol.Error
	if errors.As(err, &pe) {
		return err
	}
	return protocol.NewError(protocol.CodeUnavailable, "conversation history unavailable")
}

// legacyTopStable reports whether the merged workspace rows already fill
// limit and the last of those is not older than the page cursor. A later
// page is older than that cursor, so it cannot enter the top.
func legacyTopStable(legacy, mol []db.Conversation, omit map[string]bool, listed bool, workspace string, limit int, beforeAt int64, beforeID string) bool {
	merged := mergeMoltenLists(legacy, mol, omit, listed)
	kept := make([]db.Conversation, 0, len(merged))
	for _, c := range merged {
		if db.WorkspaceMatch(workspace, c.Workspace) {
			kept = append(kept, c)
		}
	}
	sortConversations(kept)
	return len(kept) >= limit && !olderThanCursor(kept[limit-1], beforeAt, beforeID)
}

func idsMissing(have []db.Conversation, page []db.Conversation) []string {
	in := make(map[string]bool, len(have))
	for _, c := range have {
		in[c.ID] = true
	}
	var need []string
	for _, c := range page {
		if !in[c.ID] {
			need = append(need, c.ID)
		}
	}
	return need
}

// olderThanCursor reports whether c sorts after (at, id) in newest-first
// order. The id tie-break matches db.List: a greater id is older.
func olderThanCursor(c db.Conversation, at int64, id string) bool {
	if c.UpdatedAt != at {
		return c.UpdatedAt < at
	}
	return c.ID > id
}

func sortConversations(out []db.Conversation) {
	slices.SortStableFunc(out, func(x, y db.Conversation) int {
		if c := cmp.Compare(y.UpdatedAt, x.UpdatedAt); c != 0 {
			return c
		}
		return strings.Compare(x.ID, y.ID)
	})
}

func mergeMoltenLists(legacy, mol []db.Conversation, omit map[string]bool, listed bool) []db.Conversation {
	molByID := make(map[string]db.Conversation, len(mol))
	for _, m := range mol {
		if prev, ok := molByID[m.ID]; !ok || m.UpdatedAt > prev.UpdatedAt {
			molByID[m.ID] = m
		}
	}
	outByID := make(map[string]db.Conversation)
	for _, c := range legacy {
		if omit != nil && omit[c.ID] {
			continue
		}
		if m, ok := molByID[c.ID]; ok {
			merged := c
			merged.Title = m.Title
			merged.UpdatedAt = m.UpdatedAt
			merged.Unread = m.Unread
			merged.Workspace = m.Workspace
			merged.LastRowID = m.LastRowID
			if listed {
				merged.Generating = m.Generating
				merged.Asking = m.Asking
				merged.Status = m.Status
				merged.RunningTurnID = m.RunningTurnID
				merged.Activity = m.Activity
			}
			merged.Source = "molten"
			outByID[c.ID] = merged
			continue
		}
		glass := c
		glass.Source = "glass"
		if prev, ok := outByID[c.ID]; ok {
			if prev.Source == "molten" || glass.UpdatedAt <= prev.UpdatedAt {
				continue
			}
		}
		outByID[c.ID] = glass
	}
	for id, m := range molByID {
		if _, ok := outByID[id]; ok {
			continue
		}
		m.Source = "molten"
		outByID[id] = m
	}
	out := make([]db.Conversation, 0, len(outByID))
	for _, c := range outByID {
		out = append(out, c)
	}
	return out
}

// moltenCounterparts reads, from the other library, ids that the workspace
// scan saw on only one side. The extra read ignores the workspace. A failed
// read fails the list: the unread side may have moved the workspace.
func (n *Node) moltenCounterparts(ctx context.Context, legacy, mol []db.Conversation, legacyOK, moltenOK bool) ([]db.Conversation, []db.Conversation, error) {
	inLegacy := map[string]bool{}
	for _, c := range legacy {
		inLegacy[c.ID] = true
	}
	inMolten := map[string]bool{}
	for _, c := range mol {
		inMolten[c.ID] = true
	}
	if legacyOK {
		var need []string
		for id := range inMolten {
			if !inLegacy[id] {
				need = append(need, id)
			}
		}
		if len(need) > 0 {
			extra, err := n.legacyList(ctx, db.ListOptions{Only: need})
			if err != nil {
				return nil, nil, err
			}
			legacy = append(legacy, extra...)
		}
	}
	if moltenOK {
		var need []string
		for id := range inLegacy {
			if !inMolten[id] {
				need = append(need, id)
			}
		}
		if len(need) > 0 {
			extra, _, err := n.moltenRows(ctx, db.ListOptions{Only: need})
			if err != nil {
				n.log.Warn("history list failed", "err", err.Error())
				return nil, nil, unavailableHistory(err)
			}
			mol = append(mol, extra...)
		}
	}
	return legacy, mol, nil
}

func (n *Node) readConversation(ctx context.Context, caller Caller, args json.RawMessage) (any, error) {
	var a struct {
		ID          string `json:"id"`
		Transcript  string `json:"transcript"` // a cited agent: its text, not a conversation page
		AfterRowID  int64  `json:"after_rowid"`
		BeforeRowID int64  `json:"before_rowid"`
		Limit       int    `json:"limit"`
		Seen        bool   `json:"seen"` // the owner opened it: Cursor's blue dot goes
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if a.Transcript != "" {
		if a.ID != "" {
			return nil, protocol.NewError(protocol.CodeBadRequest, "id and transcript are different reads")
		}
		return n.readTranscript(ctx, a.Transcript)
	}
	if a.ID == "" {
		return nil, protocol.NewError(protocol.CodeBadRequest, "id required")
	}
	opt := db.ReadOptions{AfterRowID: a.AfterRowID, BeforeRowID: a.BeforeRowID, Limit: a.Limit}
	sourced, viaMolten, err := n.readsMolten(a.ID)
	if err != nil {
		return nil, err
	}
	if viaMolten {
		return n.readMolten(ctx, a.ID, opt)
	}
	// A session tether just opened has no store yet. The first prompt is
	// still shown, and the Molten read takes over once the store exists.
	if a.AfterRowID == 0 && a.BeforeRowID == 0 && n.moltenPrompt(a.ID) != "" {
		if page, err := n.readMolten(ctx, a.ID, opt); err == nil {
			return page, nil
		}
	}
	h, err := n.history()
	if err != nil {
		return nil, err
	}
	page, err := h.Read(ctx, a.ID, opt)
	if errors.Is(err, db.ErrBadID) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "invalid conversation id")
	}
	if errors.Is(err, db.ErrNotFound) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "no such conversation")
	}
	if err != nil {
		n.log.Warn("history read failed", "err", err.Error())
		return nil, protocol.NewError(protocol.CodeUnavailable, "conversation history unavailable")
	}
	if a.Seen && caller.Remote && caller.Device != "" && caller.Share == "" {
		n.markSeen(a.ID) // a paired device only, never a share's guest
	}
	out := cursorPage{Page: page, Asks: n.cursorAsks(a.ID), Terminals: n.cursorTerminals(a.ID), Activity: n.activityOf(hostCursor, a.ID)}
	out.Related = n.relatedOf(ctx, h, a.ID, a.AfterRowID, a.BeforeRowID)
	if sourced {
		out.Source = "glass"
	}
	return out, nil
}

// readsMolten reports whether conversation.read takes id through readMolten,
// and whether the Molten listing is on (sourced). conversation.image finds a
// message by the same answer, so a picture is read from where it was shown.
func (n *Node) readsMolten(id string) (sourced, viaMolten bool, err error) {
	if !n.moltenListing() {
		return false, false, nil
	}
	if !validConv(id) {
		return true, false, protocol.NewError(protocol.CodeBadRequest, "invalid conversation id")
	}
	// A directory that is there, or a check that cannot tell (sessions/
	// cannot be searched), takes the Molten fallbacks. A cut-off candidate
	// list stays a full Glass page, unless the daemon root is peer: that
	// read goes through readMolten and comes back unavailable.
	_, why := n.ownReason(id)
	b, root := n.moltenLibrary()
	viaMolten = why == ownDir || why == ownUnsure || moltenHas(b, root, id) ||
		(why == ownTrunc && n.moltenRootReason() == molten.ReasonPeer)
	return true, viaMolten, nil
}

// relatedOf hangs side chats and subagents on the first page of a read.
// A later page (a cursor is set) leaves them off. A history that cannot
// answer, or an error, leaves the page as it was: the bar stays hidden.
// The failure is logged without the titles.
func (n *Node) relatedOf(ctx context.Context, h History, id string, after, before int64) *db.Related {
	if after != 0 || before != 0 {
		return nil
	}
	src, ok := h.(interface {
		Related(context.Context, string) (db.Related, error)
	})
	if !ok {
		return nil
	}
	got, err := src.Related(ctx, id)
	if err != nil {
		n.log.Warn("history related failed", "err", err.Error())
		return nil
	}
	if got.Kind == "" && got.Title == "" && got.Parent == nil && len(got.Items) == 0 {
		return nil
	}
	got.Items = append([]db.RelatedItem(nil), got.Items...)
	for i := range got.Items {
		if n.Generating(got.Items[i].ID) {
			got.Items[i].Generating = true
		}
	}
	return &got
}

// SetTranscriptRoot tells the node where to look up a cited agent's
// transcript. Tests use it; an empty root means ~/.cursor/projects.
func (n *Node) SetTranscriptRoot(dir string) {
	n.mu.Lock()
	n.transcriptRoot = dir
	n.mu.Unlock()
}

// readTranscript is the text of an agent a message cites, for the page's
// card. It rides conversation.read: a device that may read conversations may
// read a citation, and the id is not guessable. The log records only whether
// it was there and how many lines came back.
func (n *Node) readTranscript(ctx context.Context, id string) (any, error) {
	root := n.transcriptRootDir()
	prev, err := transcript.Read(ctx, root, id)
	if errors.Is(err, transcript.ErrBadID) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "invalid transcript id")
	}
	conv := n.citedMolten(id)
	if err != nil {
		n.log.Warn("transcript preview failed", "err", err.Error())
		if !conv {
			return nil, protocol.NewError(protocol.CodeUnavailable, "transcript unavailable")
		}
		prev = transcript.Preview{}
	}
	n.log.Info("transcript preview", "found", prev.Found, "lines", len(prev.Lines), "conversation", conv)
	if conv {
		return citedPreview{Preview: prev, Conversation: true}, nil
	}
	return prev, nil
}

// citedPreview is a cited agent's text when the agent is also a Molten
// session of this computer: the page can open it as a conversation.
type citedPreview struct {
	transcript.Preview
	Conversation bool `json:"conversation,omitempty"`
}

// citedMolten reports whether a cited agent is a session in this
// computer's Molten library that conversation.read opens as one: its
// session directory is there while Molten is listed.
func (n *Node) citedMolten(id string) bool {
	if !n.moltenListing() || !validConv(id) {
		return false
	}
	if _, why := n.ownReason(id); why == ownDir {
		return true
	}
	b, root := n.moltenLibrary()
	return moltenHas(b, root, id)
}

func (n *Node) transcriptRootDir() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.transcriptRoot != "" {
		return n.transcriptRoot
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".cursor", "projects")
}

// cursorPage is a page of a conversation with the questions it waits on,
// the terminals it left running and what it does now (null: nothing). For
// a Cursor version with a Molten window it says which library it was read
// from; partial is a page from a fallback.
type cursorPage struct {
	db.Page
	Asks      []CursorAsk        `json:"asks,omitempty"`
	Terminals []CursorTerminal   `json:"terminals,omitempty"`
	Activity  *protocol.Activity `json:"activity"`
	Related   *db.Related        `json:"related,omitempty"`
	Source    string             `json:"source,omitempty"`
	Partial   bool               `json:"partial,omitempty"`
	Truncated bool               `json:"truncated,omitempty"`
	// Followups: whether a Molten subagent takes follow-ups, on its first
	// page only; absent on every other page.
	Followups *bool `json:"followups,omitempty"`
	// Pending: the latest page's last user message is earlier than the clock
	// before the last tether send, so that send is not in the record yet.
	// The read does not wait for it.
	Pending       bool               `json:"pending,omitempty"`
	RunningTurnID string             `json:"running_turn_id,omitempty"`
	Interactions  []moltenView       `json:"interactions,omitempty"`
	Subagents     []moltenSub        `json:"subagents,omitempty"`
	Answered      []moltenRemembered `json:"answered,omitempty"`
	Stops         []moltenStopMark   `json:"stops,omitempty"`
}

// decodeArgs unmarshals action args, reporting type errors as bad_request.
func decodeArgs(args json.RawMessage, v any) error {
	dec := json.NewDecoder(bytes.NewReader(args))
	if err := dec.Decode(v); err != nil {
		return protocol.NewError(protocol.CodeBadRequest, "args: %v", err)
	}
	return nil
}
