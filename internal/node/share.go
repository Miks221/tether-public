package node

// One-conversation share links (design D1–D10). The owner creates a share;
// a guest joins through the pairing-mode handshake with proof prefix sh1.
// Guests live under the share, never in the device roster. They may call
// only share.info|read|subscribe|send for that share; Any does not cover
// those four.

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/confirm"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/e2e"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/protocol"
)

const (
	sourceShare       = "tether-share"
	shareSweepEvery   = time.Minute
	shareConfirmWait  = 30 * time.Minute
	shareGuestDefault = "访客"
)

// shareRoles names the bubble field that is the speaker, per host. A later
// host is one more row. Values are user and assistant; other roles do not
// count toward the history start.
var shareRoles = map[string]struct{ Field, User, Assistant string }{
	hostCursor:      {Field: "role", User: "user", Assistant: "assistant"},
	hostCodex:       {Field: "role", User: "user", Assistant: "assistant"},
	hostKiro:        {Field: "role", User: "user", Assistant: "assistant"},
	hostDSH:         {Field: "role", User: "user", Assistant: "assistant"},
	hostAntigravity: {Field: "role", User: "user", Assistant: "assistant"},
}

func (n *Node) registerShares() error {
	s, err := openShares(n.cfg.SharesPath(), n.now)
	if err != nil {
		return err
	}
	n.shares = s
	if n.rem != nil && n.rem.verify != nil {
		n.rem.verify.Guests = s.guestKey
	}
	n.Handle(string(capability.ShareCreate), n.shareCreate)
	n.Handle(string(capability.ShareList), n.shareList)
	n.Handle(string(capability.ShareRevoke), n.shareRevoke)
	n.Handle(string(capability.ShareInfo), n.shareInfo)
	n.Handle(string(capability.ShareRead), n.shareRead)
	n.Handle(string(capability.ShareSubscribe), n.shareSubscribe)
	n.Handle(string(capability.ShareSend), n.shareSend)
	return nil
}

func (n *Node) watchShares() {
	t := time.NewTicker(shareSweepEvery)
	defer t.Stop()
	n.sweepShares()
	for {
		select {
		case <-n.ctx.Done():
			return
		case <-t.C:
			n.sweepShares()
		}
	}
}

func (n *Node) sweepShares() {
	if n.shares == nil {
		return
	}
	gone, err := n.shares.pruneNow(n.ctx)
	if err != nil {
		n.log.Error("share prune", "err", err.Error())
		return
	}
	for _, sh := range gone {
		n.closeShare(sh, "expired")
	}
	if r := n.relayNow(); r != nil {
		r.updatePairingWindow(n.ctx)
	}
}

func (n *Node) closeShare(sh shareRec, why string) {
	n.Hub.CloseGuests(sh.ID)
	if n.cf != nil {
		for _, id := range sh.Approvals {
			if _, err := n.cf.store.Withdraw(id); err != nil && !errors.Is(err, confirm.ErrNotFound) && !errors.Is(err, confirm.ErrSettled) {
				n.log.Error("share withdraw", "share", sh.ID, "confirm", id, "err", err.Error())
			}
		}
	}
	n.log.Info("share closed", "share", sh.ID, "host", sh.Host, "conversation", sh.Conversation, "reason", why)
}

func guestAction(a string) bool {
	return slices.Contains(capability.GuestOnly, capability.Action(a))
}

func (n *Node) guestOf(id string) *shareRec {
	if n.shares == nil {
		return nil
	}
	share, pub := n.shares.guestKey(id)
	if len(pub) == 0 {
		return nil
	}
	return n.shares.liveOf(share)
}

func (n *Node) hasGuest(id string) bool {
	return n.shares != nil && n.shares.hasGuest(id)
}

func (n *Node) shareCreate(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		Host         string `json:"host"`
		Conversation string `json:"conversation"`
		History      any    `json:"history"`
		Mode         string `json:"mode"`
		Expires      string `json:"expires"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	host := strings.TrimSpace(a.Host)
	if host == "" {
		host = hostCursor
	}
	if _, ok := shareRoles[host]; !ok {
		return nil, protocol.NewError(protocol.CodeBadRequest, "unknown host")
	}
	if !validConv(a.Conversation) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "invalid conversation id")
	}
	mode := a.Mode
	if mode == "" {
		mode = "read"
	}
	if mode != "send" && mode != "approve" && mode != "read" {
		return nil, protocol.NewError(protocol.CodeBadRequest, "mode must be send, approve or read")
	}
	hist, err := parseShareHistory(a.History)
	if err != nil {
		return nil, err
	}
	expAt, expSec, err := parseShareExpiry(a.Expires, n.now())
	if err != nil {
		return nil, err
	}
	relay := n.relayNow()
	if relay == nil || !relay.status().Connected {
		return nil, protocol.NewError(protocol.CodeUnavailable, "the relay is not connected")
	}
	title, err := n.shareHostExists(ctx, host, a.Conversation)
	if err != nil {
		return nil, err
	}
	from, err := n.shareFromRowID(ctx, host, a.Conversation, hist)
	if err != nil {
		return nil, err
	}
	rec, err := n.shares.create(ctx, shareRec{
		Host: host, Conversation: a.Conversation, Mode: mode, History: hist, FromRowID: from, Expires: expSec, Name: title,
	})
	if errors.Is(err, errShareFull) {
		return nil, protocol.NewError(protocol.CodeUnavailable, "too many shares")
	}
	if err != nil {
		n.log.Error("share create", "err", err.Error())
		return nil, protocol.NewError(protocol.CodeInternal, "share store unavailable")
	}
	secret, _, err := n.shares.secretOf(rec.ID)
	if err != nil {
		return nil, protocol.NewError(protocol.CodeInternal, "share store unavailable")
	}
	var expiry time.Time
	if expSec > 0 {
		expiry = expAt
	}
	link := identity.ShareLink{Node: n.rem.self, Key: n.rem.id.Public(), Share: rec.ID, Secret: secret, Expiry: expiry, Name: relay.name, Mode: rec.Mode}
	n.log.Info("share created", "share", rec.ID, "host", rec.Host, "conversation", rec.Conversation, "mode", rec.Mode, "expires", rec.Expires)
	relay.updatePairingWindow(ctx)
	out := map[string]any{"id": rec.ID, "link": link.URL(relay.host), "from_rowid": rec.FromRowID, "fingerprint": identity.Fingerprint(n.rem.id.Public())}
	if rec.Expires > 0 {
		out["expires_at"] = rec.Expires
	}
	return out, nil
}

func parseShareHistory(v any) (shareHistory, error) {
	switch x := v.(type) {
	case nil:
		return shareHistory{Kind: "count", N: 30}, nil
	case float64:
		n := int(x)
		if n < 1 || n > 10000 || float64(n) != x {
			return shareHistory{}, protocol.NewError(protocol.CodeBadRequest, "history must be 10, 30, 50, all, none, or 1–10000")
		}
		return shareHistory{Kind: "count", N: n}, nil
	case json.Number:
		n, err := x.Int64()
		if err != nil || n < 1 || n > 10000 {
			return shareHistory{}, protocol.NewError(protocol.CodeBadRequest, "history must be 10, 30, 50, all, none, or 1–10000")
		}
		return shareHistory{Kind: "count", N: int(n)}, nil
	case string:
		switch x {
		case "", "30":
			return shareHistory{Kind: "count", N: 30}, nil
		case "10":
			return shareHistory{Kind: "count", N: 10}, nil
		case "50":
			return shareHistory{Kind: "count", N: 50}, nil
		case "all":
			return shareHistory{Kind: "all"}, nil
		case "none":
			return shareHistory{Kind: "none"}, nil
		default:
			return shareHistory{}, protocol.NewError(protocol.CodeBadRequest, "history must be 10, 30, 50, all, none, or 1–10000")
		}
	default:
		return shareHistory{}, protocol.NewError(protocol.CodeBadRequest, "history must be 10, 30, 50, all, none, or 1–10000")
	}
}

func parseShareExpiry(s string, now time.Time) (time.Time, int64, error) {
	switch s {
	case "", "24h":
		t := now.Add(24 * time.Hour)
		return t, t.Unix(), nil
	case "1h":
		t := now.Add(time.Hour)
		return t, t.Unix(), nil
	case "7d":
		t := now.Add(7 * 24 * time.Hour)
		return t, t.Unix(), nil
	case "never":
		return time.Time{}, 0, nil
	default:
		return time.Time{}, 0, protocol.NewError(protocol.CodeBadRequest, "expires must be 1h, 24h, 7d or never")
	}
}

func (n *Node) shareHostExists(ctx context.Context, host, id string) (string, error) {
	list, err := n.shareHostList(ctx, host)
	if err != nil {
		return "", err
	}
	for _, c := range list {
		if c.ID == id {
			return c.Title, nil
		}
	}
	return "", protocol.NewError(protocol.CodeBadRequest, "no such conversation")
}

func (n *Node) shareHostList(ctx context.Context, host string) ([]db.Conversation, error) {
	args := json.RawMessage(`{}`)
	var out any
	var err error
	switch host {
	case hostCursor:
		out, err = n.listConversations(ctx, Caller{}, args)
	case hostCodex:
		out, err = n.codexList(ctx, Caller{}, args)
	case hostKiro:
		out, err = n.kiroList(ctx, Caller{}, args)
	case hostDSH:
		out, err = n.dshList(ctx, Caller{}, args)
	case hostAntigravity:
		out, err = n.agList(ctx, Caller{}, args)
	default:
		return nil, protocol.NewError(protocol.CodeBadRequest, "unknown host")
	}
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return nil, protocol.NewError(protocol.CodeInternal, "list unavailable")
	}
	var list []db.Conversation
	if json.Unmarshal(raw, &list) != nil {
		var wrapped conversationList
		if json.Unmarshal(raw, &wrapped) != nil {
			return nil, protocol.NewError(protocol.CodeBadRequest, "no such conversation")
		}
		list = wrapped.Conversations
	}
	return list, nil
}

func (n *Node) shareHostRead(ctx context.Context, host, id string, after, before int64, limit int) (json.RawMessage, error) {
	body, _ := json.Marshal(map[string]any{"id": id, "after_rowid": after, "before_rowid": before, "limit": limit})
	var out any
	var err error
	switch host {
	case hostCursor:
		out, err = n.readConversation(ctx, Caller{}, body)
	case hostCodex:
		out, err = n.codexRead(ctx, Caller{}, body)
	case hostKiro:
		out, err = n.kiroRead(ctx, Caller{}, body)
	case hostDSH:
		out, err = n.dshRead(ctx, Caller{}, body)
	case hostAntigravity:
		out, err = n.agRead(ctx, Caller{}, body)
	default:
		return nil, protocol.NewError(protocol.CodeBadRequest, "unknown host")
	}
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return nil, protocol.NewError(protocol.CodeInternal, "read unavailable")
	}
	return raw, nil
}

type sharePage struct {
	Bubbles         []db.Bubble        `json:"bubbles"`
	Generating      bool               `json:"generating"`
	Title           string             `json:"title"`
	Activity        *protocol.Activity `json:"activity"`
	More            bool               `json:"more"`
	NextAfterRowID  int64              `json:"next_after_rowid"`
	NextBeforeRowID int64              `json:"next_before_rowid"`
}

func (n *Node) shareFromRowID(ctx context.Context, host, id string, hist shareHistory) (int64, error) {
	if hist.Kind == "all" {
		return 1, nil
	}
	var (
		need   = hist.N
		before int64
		latest int64
		seen   int
	)
	if hist.Kind == "none" {
		need = 0
	}
	for page := 0; page < shareReadPages; page++ {
		raw, err := n.shareHostRead(ctx, host, id, 0, before, shareReadLimit)
		if err != nil {
			return 0, err
		}
		var p sharePage
		if json.Unmarshal(raw, &p) != nil {
			return 0, protocol.NewError(protocol.CodeUnavailable, "conversation history unavailable")
		}
		if len(p.Bubbles) == 0 {
			break
		}
		if latest == 0 {
			latest = p.Bubbles[len(p.Bubbles)-1].RowID
		}
		if hist.Kind == "none" {
			return latest + 1, nil
		}
		roles := shareRoles[host]
		for i := len(p.Bubbles) - 1; i >= 0; i-- {
			b := p.Bubbles[i]
			if b.Role != roles.User && b.Role != roles.Assistant {
				continue
			}
			seen++
			if hist.Kind == "count" && seen == need {
				return b.RowID, nil
			}
		}
		oldest := p.Bubbles[0].RowID
		if p.NextBeforeRowID > 0 {
			before = p.NextBeforeRowID
		} else {
			before = oldest
		}
		if before <= 1 || (p.NextBeforeRowID == 0 && page > 0 && len(p.Bubbles) < shareReadLimit) {
			break
		}
		if before == oldest && page > 0 {
			break
		}
	}
	if hist.Kind == "none" {
		if latest == 0 {
			return 1, nil
		}
		return latest + 1, nil
	}
	return 1, nil
}

func (n *Node) shareList(_ context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		Conversation string `json:"conversation"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	var out []map[string]any
	for _, sh := range n.shares.list() {
		if a.Conversation != "" && sh.Conversation != a.Conversation {
			continue
		}
		if sh.Expires > 0 && n.now().Unix() >= sh.Expires {
			continue
		}
		item := map[string]any{
			"id": sh.ID, "host": sh.Host, "conversation": sh.Conversation, "mode": sh.Mode,
			"history": sh.History, "created": sh.Created, "guests": len(sh.Guests), "from_rowid": sh.FromRowID,
		}
		if sh.Expires > 0 {
			item["expires_at"] = sh.Expires
		}
		out = append(out, item)
	}
	if out == nil {
		out = []map[string]any{}
	}
	return out, nil
}

func (n *Node) shareRevoke(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		ID string `json:"id"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	gone, err := n.shares.revoke(ctx, a.ID)
	if errors.Is(err, errShareGone) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "no such share")
	}
	if err != nil {
		n.log.Error("share revoke", "err", err.Error())
		return nil, protocol.NewError(protocol.CodeInternal, "share store unavailable")
	}
	n.closeShare(gone, "revoked")
	if r := n.relayNow(); r != nil {
		r.updatePairingWindow(ctx)
	}
	return map[string]any{"ok": true}, nil
}

func (n *Node) requireShare(c Caller) (*shareRec, error) {
	if c.Share == "" || n.shares == nil {
		return nil, &protocol.Error{Code: protocol.CodeUnauthorized}
	}
	sh := n.shares.liveOf(c.Share)
	if sh == nil {
		return nil, &protocol.Error{Code: protocol.CodeUnauthorized}
	}
	return sh, nil
}

func (n *Node) shareInfo(ctx context.Context, c Caller, _ json.RawMessage) (any, error) {
	sh, err := n.requireShare(c)
	if err != nil {
		return nil, err
	}
	title, generating, asking := n.shareInfoState(ctx, sh)
	computer := ""
	if r := n.relayNow(); r != nil {
		computer = r.name
	}
	out := map[string]any{
		"host": sh.Host, "title": title, "mode": sh.Mode, "history": sh.History,
		"generating": generating, "asking": asking, "computer": computer,
	}
	if sh.Expires > 0 {
		out["expires_at"] = sh.Expires
	}
	return out, nil
}

func (n *Node) shareInfoState(ctx context.Context, sh *shareRec) (title string, generating, asking bool) {
	title = sh.Name
	list, err := n.shareHostList(ctx, sh.Host)
	if err != nil {
		return title, n.Generating(sh.Conversation), false
	}
	for _, c := range list {
		if c.ID != sh.Conversation {
			continue
		}
		if c.Title != "" {
			title = c.Title
		}
		return title, c.Generating, c.Asking
	}
	return title, n.Generating(sh.Conversation), false
}

func (n *Node) shareRead(ctx context.Context, c Caller, args json.RawMessage) (any, error) {
	sh, err := n.requireShare(c)
	if err != nil {
		return nil, err
	}
	var a struct {
		AfterRowID  int64 `json:"after_rowid"`
		BeforeRowID int64 `json:"before_rowid"`
		Limit       int   `json:"limit"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	return n.guestRead(ctx, sh, a.AfterRowID, a.BeforeRowID, a.Limit)
}

func (n *Node) guestRead(ctx context.Context, sh *shareRec, after, before int64, limit int) (map[string]any, error) {
	if before > 0 && before <= sh.FromRowID {
		return guestReadFields(sharePage{}), nil
	}
	if after > 0 && after < sh.FromRowID-1 {
		after = sh.FromRowID - 1
	}
	raw, err := n.shareHostRead(ctx, sh.Host, sh.Conversation, after, before, limit)
	if err != nil {
		return nil, err
	}
	var p sharePage
	if json.Unmarshal(raw, &p) != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "conversation history unavailable")
	}
	kept := p.Bubbles[:0]
	for _, b := range p.Bubbles {
		if b.RowID >= sh.FromRowID {
			kept = append(kept, b)
		}
	}
	p.Bubbles = bubblesWithoutAsk(kept)
	if len(p.Bubbles) == 0 || p.Bubbles[0].RowID <= sh.FromRowID {
		p.NextBeforeRowID = 0
		p.More = false
	}
	title, generating, _ := n.shareInfoState(ctx, sh)
	if p.Title == "" {
		p.Title = title
	}
	p.Generating = p.Generating || generating
	if p.Activity == nil {
		p.Activity = n.activityOf(sh.Host, sh.Conversation)
	}
	return guestReadFields(p), nil
}

// bubblesWithoutAsk copies the page so a guest never sees the answered
// ask_question record (the whitelist of guest fields stays as it is).
func bubblesWithoutAsk(in []db.Bubble) []db.Bubble {
	out := make([]db.Bubble, len(in))
	copy(out, in)
	for i := range out {
		if out[i].Tool != nil && out[i].Tool.Ask != nil {
			t := *out[i].Tool
			t.Ask = nil
			out[i].Tool = &t
		}
	}
	return out
}

// guestReadFields is the guest whitelist. Interactions are intentionally
// absent: a guest does not see a card that can approve a command.
func guestReadFields(p sharePage) map[string]any {
	if p.Bubbles == nil {
		p.Bubbles = []db.Bubble{}
	}
	out := map[string]any{
		"bubbles": p.Bubbles, "generating": p.Generating, "activity": p.Activity,
		"title": p.Title, "more": p.More, "next_after_rowid": p.NextAfterRowID, "next_before_rowid": p.NextBeforeRowID,
	}
	return out
}

func (n *Node) shareSubscribe(_ context.Context, c Caller, _ json.RawMessage) (any, error) {
	sh, err := n.requireShare(c)
	if err != nil {
		return nil, err
	}
	if c.Sub == nil {
		return nil, protocol.NewError(protocol.CodeUnsupported, "subscriptions need a /ws connection")
	}
	s := c.Sub()
	if s == nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "connection is closing")
	}
	n.Events.Recent(sh.Conversation, 1)
	n.Hub.WatchWithReplay(s, sh.Conversation, func() []protocol.Event {
		var kept []protocol.Event
		for _, ev := range append(n.Events.Recent(sh.Conversation, replayEvents), n.activityReplay(sh.Conversation)...) {
			if guestReplayOK(ev, sh) {
				kept = append(kept, ev)
			}
		}
		return kept
	})
	return map[string]bool{"ok": true}, nil
}

func (n *Node) shareSend(ctx context.Context, c Caller, args json.RawMessage) (any, error) {
	sh, err := n.requireShare(c)
	if err != nil {
		return nil, err
	}
	var a struct {
		Text string `json:"text"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	text := a.Text
	if strings.TrimSpace(text) == "" || strings.ContainsRune(text, 0) || !utf8.ValidString(text) || utf8.RuneCountInString(text) > shareTextRunes {
		return nil, protocol.NewError(protocol.CodeBadRequest, "text must be non-empty, at most 16000 characters")
	}
	if sh.Mode == "read" {
		return nil, &protocol.Error{Code: protocol.CodeUnauthorized}
	}
	if err := n.shares.reservePending(sh.ID, func() int {
		queued := 0
		if n.Queue != nil {
			for _, it := range n.Queue.List(sh.Conversation) {
				if it.Share == sh.ID {
					queued++
				}
			}
		}
		return queued
	}); err != nil {
		if errors.Is(err, errShareFull) {
			return nil, protocol.NewError(protocol.CodeRateLimited, "too many pending messages")
		}
		return nil, &protocol.Error{Code: protocol.CodeUnauthorized}
	}
	held := true
	defer func() {
		if held {
			n.shares.releasePending(sh.ID)
		}
	}()
	if !n.shares.allowSend(sh.ID, n.now()) {
		return nil, protocol.NewError(protocol.CodeRateLimited, "too many messages")
	}
	if sh.Mode == "approve" {
		out, err := n.shareApprove(ctx, c, sh, text)
		if err != nil {
			return nil, err
		}
		held = false
		n.shares.releasePending(sh.ID)
		return out, nil
	}
	out, err := n.shareDeliver(ctx, c, sh, text)
	if err != nil {
		return nil, err
	}
	held = false
	n.shares.releasePending(sh.ID)
	n.log.Info("share send", "share", sh.ID, "host", sh.Host, "conversation", sh.Conversation, "guest", c.Device, "result", shareSendResult(out))
	return out, nil
}

func shareSendResult(out any) string {
	m, _ := out.(map[string]any)
	if m == nil {
		return "ok"
	}
	if m["queued"] == true {
		return "queued"
	}
	if m["sent"] == true {
		return "sent"
	}
	if m["pending"] != nil {
		return "pending"
	}
	return "ok"
}

func (n *Node) shareDeliver(ctx context.Context, c Caller, sh *shareRec, text string) (any, error) {
	body, _ := json.Marshal(map[string]any{"id": sh.Conversation, "text": text})
	switch sh.Host {
	case hostCursor:
		return n.conversationSend(ctx, c, body)
	case hostCodex:
		return n.codexSend(ctx, c, body)
	case hostKiro:
		return n.kiroSend(ctx, c, body)
	case hostDSH:
		return n.dshSend(ctx, c, body)
	case hostAntigravity:
		return n.agSend(ctx, c, body)
	default:
		return nil, protocol.NewError(protocol.CodeBadRequest, "unknown host")
	}
}

func (n *Node) shareApprove(ctx context.Context, c Caller, sh *shareRec, text string) (any, error) {
	if n.cf == nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "confirmation store unavailable")
	}
	tok := randomID(8)
	if tok == "" {
		return nil, protocol.NewError(protocol.CodeUnavailable, "share unavailable")
	}
	id := "share:" + sh.ID + ":" + tok
	title := "分享的对话有新消息"
	summary := sh.Host
	if sh.Name != "" {
		summary = sh.Host + " · " + sh.Name
	}
	req, _, err := n.cf.store.Submit(confirm.Input{
		ID: id, Source: sourceShare, Title: title, Summary: summary, Body: text, Draft: text, Editable: true,
		ExpiresIn: int64(shareConfirmWait.Seconds()),
	})
	if err != nil {
		return nil, confirmError(err)
	}
	if err := n.shares.addPending(ctx, sh.ID, req.ID); err != nil {
		_, _ = n.cf.store.Withdraw(req.ID)
		if errors.Is(err, errShareFull) {
			return nil, protocol.NewError(protocol.CodeRateLimited, "too many pending messages")
		}
		return nil, protocol.NewError(protocol.CodeInternal, "share store unavailable")
	}
	n.log.Info("share send", "share", sh.ID, "host", sh.Host, "conversation", sh.Conversation, "guest", c.Device, "result", "pending")
	return map[string]any{"pending": req.ID}, nil
}

func (n *Node) shareConfirmSettled(r confirm.Request) {
	if r.Source != sourceShare || n.shares == nil {
		return
	}
	shareID := n.shares.shareOfConfirm(r.ID)
	if shareID == "" {
		return
	}
	sh := n.shares.liveOf(shareID)
	n.shares.dropPending(n.ctx, shareID, r.ID)
	if sh == nil {
		return
	}
	action := "rejected"
	switch r.State {
	case confirm.Approved, confirm.Edited:
		action = "approved"
		text := r.Draft
		if r.State == confirm.Edited && r.Answer != nil && r.Answer.Text != "" {
			text = r.Answer.Text
		}
		c := Caller{Remote: true, Device: "share", Share: sh.ID}
		n.beginBusy()
		_, err := n.shareDeliver(n.ctx, c, sh, text)
		n.endBusy()
		if err != nil {
			n.log.Warn("share approved send failed", "share", sh.ID, "host", sh.Host, "conversation", sh.Conversation, "err", err.Error())
			action = "rejected"
		}
	case confirm.Expired:
		action = "expired"
	}
	n.EmitData(protocol.EventConversation, sh.Conversation, map[string]any{"type": "share", "share": sh.ID, "action": action, "pending": r.ID})
}

func randomID(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func (n *Node) joinShare(h2 []byte, p *e2e.Pairing, addr string) error {
	shareID, mac, err := identity.ParseShareProof(p.Proof)
	if err != nil {
		return errors.New(errPairingRefusal)
	}
	pub, err := identity.DecodePublic(p.Pub)
	if err != nil || identity.WeakKey(pub) {
		return errors.New(errPairingRefusal)
	}
	secret, sh, err := n.shares.secretOf(shareID)
	if err != nil {
		return errors.New(errPairingRefusal)
	}
	if !identity.ShareMACEqual(secret, h2, pub, mac) {
		return errors.New(errPairingRefusal)
	}
	name := p.Name
	if strings.TrimSpace(name) == "" {
		name = shareGuestDefault
	}
	name, ok := deviceName(name)
	if !ok || !guestKeyStorage(p.KeyStorage) {
		return errors.New(errPairingRefusal)
	}
	g := shareGuest{ID: identity.DeviceID(pub), Pub: identity.EncodePublic(pub), Name: name, KeyStorage: p.KeyStorage, Added: n.now().Unix()}
	if err := n.shares.addGuest(n.ctx, sh.ID, g); errors.Is(err, errShareGuests) {
		n.log.Warn("share join refused", "share", sh.ID, "reason", "full", "source", addr)
		return errors.New(errPairingRefusal)
	} else if err != nil {
		n.log.Warn("share join refused", "share", sh.ID, "reason", "gone", "source", addr)
		return errors.New(errPairingRefusal)
	}
	n.log.Info("share joined", "share", sh.ID, "guest", g.ID, "host", sh.Host, "conversation", sh.Conversation, "source", addr)
	return nil
}

func guestEventOK(ev protocol.Event, share string) bool {
	if ev.Type != protocol.EventConversation {
		return false
	}
	var d struct {
		Type       string          `json:"type"`
		Action     string          `json:"action"`
		Share      string          `json:"share"`
		Ask        json.RawMessage `json:"ask"`
		AskCleared json.RawMessage `json:"ask_cleared"`
		Reply      json.RawMessage `json:"reply"`
		Generating *bool           `json:"generating"`
		Title      json.RawMessage `json:"title"`
	}
	if json.Unmarshal(ev.Data, &d) != nil || d.Type == "" {
		return false
	}
	switch d.Type {
	case "share":
		return d.Share == share
	case "activity", "thought", "response", "tool", "stop":
		return true
	case "queue":
		return d.Share != "" && d.Share == share
	case "codex", "kiro", "dsh", "antigravity":
		if len(d.Ask) > 0 || len(d.AskCleared) > 0 || len(d.Title) > 0 {
			return false
		}
		switch d.Action {
		case "auto_continued", "auto_continue_limit", "handed_off", "turn_failed":
			return false
		case "turn_ended", "sent":
			return true
		}
		return d.Generating != nil || len(d.Reply) > 0
	default:
		return false
	}
}

func knownGuestEventTypes() []string {
	return []string{
		"thought", "response", "tool", "stop", "activity", "share", "queue",
		"interrupt", "approval", "ask", "ask_cleared", "cursor_ask", "cursor_terminals", "ui",
		"codex", "kiro", "dsh", "antigravity",
	}
}

func guestReplayOK(ev protocol.Event, sh *shareRec) bool {
	if sh == nil || !guestEventOK(ev, sh.ID) {
		return false
	}
	if sh.History.Kind == "all" {
		return true
	}
	if ev.TS > 0 && sh.Created > 0 && ev.TS < sh.Created*1000 {
		return false
	}
	var d struct {
		RowID int64 `json:"rowid"`
	}
	if json.Unmarshal(ev.Data, &d) == nil && d.RowID > 0 && d.RowID < sh.FromRowID {
		return false
	}
	return true
}
