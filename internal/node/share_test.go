package node

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/confirm"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/e2e"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/protocol"
)

const (
	shareTestTitle = "SecretTitleXYZ"
	shareTestText  = "SECRET_TEXT_XYZ"
)

type pagingHistory struct {
	list    []db.Conversation
	bubbles []db.Bubble
}

func (h *pagingHistory) List(context.Context, db.ListOptions) ([]db.Conversation, error) {
	return append([]db.Conversation(nil), h.list...), nil
}

func (h *pagingHistory) Read(_ context.Context, _ string, opt db.ReadOptions) (db.Page, error) {
	limit := opt.Limit
	if limit <= 0 {
		limit = 40
	}
	var picked []db.Bubble
	for _, b := range h.bubbles {
		if opt.AfterRowID > 0 && b.RowID <= opt.AfterRowID {
			continue
		}
		if opt.BeforeRowID > 0 && b.RowID >= opt.BeforeRowID {
			continue
		}
		picked = append(picked, b)
	}
	switch {
	case opt.AfterRowID > 0 && len(picked) > limit:
		picked = picked[:limit]
	case len(picked) > limit:
		picked = picked[len(picked)-limit:]
	}
	page := db.Page{Bubbles: picked}
	if len(picked) > 0 {
		page.NextAfterRowID = picked[len(picked)-1].RowID
		if picked[0].RowID > 1 {
			page.NextBeforeRowID = picked[0].RowID
		}
	}
	return page, nil
}

func uaBubbles(n int) []db.Bubble {
	out := make([]db.Bubble, n)
	for i := range out {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		out[i] = db.Bubble{ID: "b" + strconv.Itoa(i+1), RowID: int64(i + 1), Role: role, Text: "bubble"}
	}
	return out
}

func stubShareRelay(n *Node) {
	n.setRelay(&relayOut{n: n, id: n.rem.id, host: "relay.example.com", name: "desk", connected: true, since: n.now(), wake: make(chan struct{}, 1)})
}

func readyShare(t *testing.T, bubbles []db.Bubble, title string) (*Node, *syncBuffer) {
	t.Helper()
	n, logs := newTestNode(t)
	stubShareRelay(n)
	if title == "" {
		title = "alpha"
	}
	n.SetHistory(&pagingHistory{
		list:    []db.Conversation{{ID: "c1", Title: title, Status: "completed"}},
		bubbles: bubbles,
	})
	return n, logs
}

type shareCreated struct {
	ID          string `json:"id"`
	Link        string `json:"link"`
	FromRowID   int64  `json:"from_rowid"`
	Fingerprint string `json:"fingerprint"`
	ExpiresAt   int64  `json:"expires_at"`
}

func createShare(t *testing.T, n *Node, args string) shareCreated {
	t.Helper()
	res, err := call(t, n, "share.create", args)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(res)
	var out shareCreated
	if json.Unmarshal(raw, &out) != nil || out.ID == "" || out.Link == "" {
		t.Fatalf("create: %s", raw)
	}
	return out
}

func guestCaller(share string) Caller {
	return Caller{Remote: true, Device: "guest", Share: share}
}

func joinGuest(t *testing.T, n *Node, shareID string, name string) *identity.Identity {
	t.Helper()
	secret, _, err := n.shares.secretOf(shareID)
	if err != nil {
		t.Fatal(err)
	}
	g, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	h2 := bytes.Repeat([]byte{0x22}, 32)
	p := &e2e.Pairing{
		Pub: identity.EncodePublic(g.Public()), Name: name,
		KeyStorage: capability.KeyNonExportable,
		Proof:      identity.ShareProof(shareID, secret, h2, g.Public()),
	}
	if err := n.joinShare(h2, p, "test"); err != nil {
		t.Fatal(err)
	}
	return g
}

func TestShareCreateCountsBack(t *testing.T) {
	n, _ := readyShare(t, uaBubbles(20), "")
	got := createShare(t, n, `{"host":"cursor","conversation":"c1","history":10,"mode":"read"}`)
	if got.FromRowID != 11 {
		t.Fatalf("from_rowid %d, want 11", got.FromRowID)
	}

	n2, _ := readyShare(t, uaBubbles(250), "")
	got = createShare(t, n2, `{"host":"cursor","conversation":"c1","history":210,"mode":"read"}`)
	if got.FromRowID != 41 {
		t.Fatalf("cross-page from_rowid %d, want 41", got.FromRowID)
	}
}

func TestShareCreateNoHistory(t *testing.T) {
	n, _ := readyShare(t, uaBubbles(20), "")
	got := createShare(t, n, `{"host":"cursor","conversation":"c1","history":"none","mode":"read"}`)
	if got.FromRowID != 21 {
		t.Fatalf("from_rowid %d, want 21", got.FromRowID)
	}
	page, err := n.guestRead(context.Background(), n.shares.liveOf(got.ID), 0, 0, 40)
	if err != nil {
		t.Fatal(err)
	}
	bubbles, _ := page["bubbles"].([]db.Bubble)
	if len(bubbles) != 0 {
		t.Fatalf("none history still returned %d bubbles", len(bubbles))
	}
}

func TestShareJoinRefused(t *testing.T) {
	clock := time.Now()
	n, _ := readyShare(t, uaBubbles(4), "")
	n.now = func() time.Time { return clock }
	n.shares.now = n.now

	created := createShare(t, n, `{"host":"cursor","conversation":"c1","history":"all","mode":"read","expires":"1h"}`)
	secret, _, err := n.shares.secretOf(created.ID)
	if err != nil {
		t.Fatal(err)
	}
	joinGuest(t, n, created.ID, "one")

	if _, err := call(t, n, "share.revoke", `{"id":"`+created.ID+`"}`); err != nil {
		t.Fatal(err)
	}
	g, _ := identity.Generate()
	h2 := bytes.Repeat([]byte{0x22}, 32)
	p := &e2e.Pairing{
		Pub: identity.EncodePublic(g.Public()), Name: "x",
		KeyStorage: capability.KeyNonExportable,
		Proof:      identity.ShareProof(created.ID, secret, h2, g.Public()),
	}
	if err := n.joinShare(h2, p, "test"); err == nil {
		t.Fatal("join after revoke succeeded")
	}

	live := createShare(t, n, `{"host":"cursor","conversation":"c1","history":"all","mode":"read","expires":"1h"}`)
	clock = clock.Add(2 * time.Hour)
	secret, _, _ = n.shares.secretOf(live.ID)
	g, _ = identity.Generate()
	p = &e2e.Pairing{
		Pub: identity.EncodePublic(g.Public()), Name: "x",
		KeyStorage: capability.KeyNonExportable,
		Proof:      identity.ShareProof(live.ID, bytes.Repeat([]byte{1}, 16), h2, g.Public()),
	}
	if secret != nil {
		p.Proof = identity.ShareProof(live.ID, secret, h2, g.Public())
	}
	if err := n.joinShare(h2, p, "test"); err == nil {
		t.Fatal("join after expiry succeeded")
	}

	open := createShare(t, n, `{"host":"cursor","conversation":"c1","history":"all","mode":"read","expires":"never"}`)
	wrong, _, _ := n.shares.secretOf(open.ID)
	g, _ = identity.Generate()
	p = &e2e.Pairing{
		Pub: identity.EncodePublic(g.Public()), Name: "x",
		KeyStorage: capability.KeyNonExportable,
		Proof:      identity.ShareProof(open.ID, bytes.Repeat([]byte{9}, 16), h2, g.Public()),
	}
	if err := n.joinShare(h2, p, "test"); err == nil {
		t.Fatal("wrong HMAC succeeded")
	}
	_ = wrong
	for i := 0; i < 16; i++ {
		joinGuest(t, n, open.ID, "")
	}
	g, _ = identity.Generate()
	secret, _, _ = n.shares.secretOf(open.ID)
	p = &e2e.Pairing{
		Pub: identity.EncodePublic(g.Public()), Name: "full",
		KeyStorage: capability.KeyNonExportable,
		Proof:      identity.ShareProof(open.ID, secret, h2, g.Public()),
	}
	if err := n.joinShare(h2, p, "test"); err == nil {
		t.Fatal("17th guest succeeded")
	}
}

func TestShareGuestCannotReachOwnerActions(t *testing.T) {
	n, _ := readyShare(t, uaBubbles(4), "")
	created := createShare(t, n, `{"host":"cursor","conversation":"c1","history":"all","mode":"send"}`)
	c := guestCaller(created.ID)
	for _, action := range []string{"conversations.list", "conversation.send", "share.create", "share.list", "share.revoke", "queue.list", "queue.edit", "queue.cancel"} {
		if _, err := n.Do(context.Background(), c, action, json.RawMessage(`{}`)); code(err) != protocol.CodeUnauthorized {
			t.Fatalf("%s: %v", action, err)
		}
	}
}

func TestShareGuestDoesNotSeeQueueChanged(t *testing.T) {
	n, _ := readyShare(t, uaBubbles(4), "")
	created := createShare(t, n, `{"host":"cursor","conversation":"c1","history":"all","mode":"send"}`)
	sub := n.Hub.Subscribe(16)
	defer sub.Close()
	sub.MarkGuest(created.ID)
	sub.Watch("c1", true)
	n.Hub.Publish(protocol.Event{Type: protocol.EventQueueChanged, Conversation: "c1", Data: json.RawMessage(`{"items":[{"item_id":"q_1","preview":"secret","text":"secret"}]}`)})
	noEvent(t, sub)
}

func TestShareOwnerCannotCallGuestActions(t *testing.T) {
	n, _ := readyShare(t, uaBubbles(4), "")
	created := createShare(t, n, `{"host":"cursor","conversation":"c1","history":"all","mode":"read"}`)
	args, _ := json.Marshal(map[string]any{"id": created.ID})
	for _, action := range []string{"share.info", "share.read", "share.subscribe", "share.send"} {
		if _, err := call(t, n, action, string(args)); code(err) != protocol.CodeUnauthorized {
			t.Fatalf("%s: %v", action, err)
		}
	}
}

func TestShareReadClipsAtStart(t *testing.T) {
	n, _ := readyShare(t, uaBubbles(20), "")
	created := createShare(t, n, `{"host":"cursor","conversation":"c1","history":10,"mode":"read"}`)
	page, err := n.Do(context.Background(), guestCaller(created.ID), "share.read", json.RawMessage(`{"limit":40}`))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(page)
	var got struct {
		Bubbles []db.Bubble `json:"bubbles"`
	}
	_ = json.Unmarshal(raw, &got)
	if len(got.Bubbles) == 0 || got.Bubbles[0].RowID != 11 {
		t.Fatalf("first bubble %+v", got.Bubbles)
	}
	for _, b := range got.Bubbles {
		if b.RowID < 11 {
			t.Fatalf("bubble %d before from_rowid", b.RowID)
		}
	}
}

func convEvent(typ string, extra map[string]any) protocol.Event {
	if extra == nil {
		extra = map[string]any{}
	}
	extra["type"] = typ
	raw, _ := json.Marshal(extra)
	return protocol.Event{Type: protocol.EventConversation, Conversation: "c1", Data: raw}
}

func TestShareGuestEvents(t *testing.T) {
	n, _ := readyShare(t, uaBubbles(4), "")
	created := createShare(t, n, `{"host":"cursor","conversation":"c1","history":"all","mode":"send"}`)
	sub := n.Hub.Subscribe(16)
	defer sub.Close()
	sub.MarkGuest(created.ID)
	sub.Watch("c1", true)

	n.Hub.Publish(convEvent("activity", nil))
	ev := next(t, sub)
	if !strings.Contains(string(ev.Data), `"activity"`) {
		t.Fatalf("allowed event dropped: %s", ev.Data)
	}
	n.Hub.Publish(convEvent("ask", nil))
	n.Hub.Publish(convEvent("brand_new", nil))
	n.Hub.Publish(protocol.Event{Type: protocol.EventConversationsChanged, Data: json.RawMessage(`{"ids":["c1"]}`)})
	noEvent(t, sub)
}

func TestShareGuestEventTypes(t *testing.T) {
	allow := map[string]bool{"activity": true, "thought": true, "response": true, "tool": true, "stop": true}
	share := "shareid"
	for _, typ := range append(slices.Clone(knownGuestEventTypes()), "brand_new") {
		got := guestEventOK(convEvent(typ, nil), share)
		want := allow[typ]
		if got != want {
			t.Fatalf("%s: delivered %v, want %v", typ, got, want)
		}
	}
	if !guestEventOK(convEvent("queue", map[string]any{"share": share}), share) {
		t.Fatal("queue for this share must be delivered")
	}
	if guestEventOK(convEvent("queue", map[string]any{"share": "other"}), share) {
		t.Fatal("queue for another share must not be delivered")
	}
	if !guestEventOK(convEvent("share", map[string]any{"share": share, "action": "approved"}), share) {
		t.Fatal("share settle for this share must be delivered")
	}
	if guestEventOK(convEvent("share", map[string]any{"action": "approved"}), share) {
		t.Fatal("share settle without an id must not be delivered")
	}
	if guestEventOK(convEvent("share", map[string]any{"share": "other", "action": "approved"}), share) {
		t.Fatal("share settle for another share must not be delivered")
	}
	if !guestEventOK(convEvent("codex", map[string]any{"generating": true}), share) {
		t.Fatal("codex generating must be delivered")
	}
	if !guestEventOK(convEvent("antigravity", map[string]any{"generating": true}), share) {
		t.Fatal("antigravity generating must be delivered")
	}
	if guestEventOK(convEvent("antigravity", map[string]any{"ask": map[string]any{"id": "q"}}), share) {
		t.Fatal("antigravity ask must not be delivered")
	}
	if guestEventOK(convEvent("kiro", map[string]any{"action": "auto_continued"}), share) {
		t.Fatal("auto_continued must not be delivered")
	}
	if guestEventOK(convEvent("dsh", map[string]any{"ask": map[string]any{"id": "q"}}), share) {
		t.Fatal("host ask must not be delivered")
	}
	if guestEventOK(convEvent("brand_new", nil), share) {
		t.Fatal("unknown types default to denied")
	}
}

func TestShareGuestReadOmitsAsk(t *testing.T) {
	ask := &db.AskRecord{ID: "tc-share", Title: "Pick", Questions: []db.AskAnswered{{Prompt: "Which?", Answers: []string{"Alpha"}}}}
	bubbles := []db.Bubble{
		{ID: "u1", RowID: 1, Role: "user", Text: "hello"},
		{ID: "t1", RowID: 2, Role: "tool", Tool: &db.ToolCall{Name: "ask_question", Status: "completed", Ask: ask}},
	}
	n, _ := readyShare(t, bubbles, "")
	created := createShare(t, n, `{"host":"cursor","conversation":"c1","history":"all","mode":"read"}`)
	page, err := n.guestRead(context.Background(), n.shares.liveOf(created.ID), 0, 0, 40)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(page["bubbles"])
	var got []db.Bubble
	if json.Unmarshal(raw, &got) != nil || len(got) != 2 {
		t.Fatalf("guest bubbles: %s", raw)
	}
	if got[1].Tool == nil || got[1].Tool.Name != "ask_question" {
		t.Fatalf("tool: %+v", got[1].Tool)
	}
	if got[1].Tool.Ask != nil {
		t.Fatalf("guest read carried ask: %+v", got[1].Tool.Ask)
	}
	if strings.Contains(string(raw), `"ask"`) {
		t.Fatalf("guest JSON carried ask: %s", raw)
	}
	res, err := call(t, n, "conversation.read", `{"id":"c1","limit":40}`)
	if err != nil {
		t.Fatal(err)
	}
	own, _ := json.Marshal(res)
	var ownPage struct {
		Bubbles []db.Bubble `json:"bubbles"`
	}
	if json.Unmarshal(own, &ownPage) != nil || ownPage.Bubbles[1].Tool == nil || ownPage.Bubbles[1].Tool.Ask == nil || ownPage.Bubbles[1].Tool.Ask.ID != "tc-share" {
		t.Fatalf("paired read lost ask: %s", own)
	}
	via, err := n.Do(context.Background(), guestCaller(created.ID), "share.read", json.RawMessage(`{"limit":40}`))
	if err != nil {
		t.Fatal(err)
	}
	viaRaw, _ := json.Marshal(via)
	if strings.Contains(string(viaRaw), `"ask"`) {
		t.Fatalf("share.read JSON carried ask: %s", viaRaw)
	}
}

func TestShareReadFieldsWhitelist(t *testing.T) {
	got := guestReadFields(sharePage{})
	want := []string{"activity", "bubbles", "generating", "more", "next_after_rowid", "next_before_rowid", "title"}
	var keys []string
	for k := range got {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if !slices.Equal(keys, want) {
		t.Fatalf("fields %v, want %v", keys, want)
	}
}

func TestShareRolesTable(t *testing.T) {
	for _, host := range []string{hostCursor, hostCodex, hostKiro, hostDSH, hostAntigravity} {
		r, ok := shareRoles[host]
		if !ok || r.Field != "role" || r.User != "user" || r.Assistant != "assistant" {
			t.Fatalf("%s: %+v", host, r)
		}
	}
}

func TestShareSendJoinsTheQueue(t *testing.T) {
	n, _ := readyShare(t, uaBubbles(4), "")
	n.SetSender(&fakeSender{connected: true})
	hook(t, n, "afterAgentThought", `{"conversation_id":"c1","text":"t"}`)
	created := createShare(t, n, `{"host":"cursor","conversation":"c1","history":"all","mode":"send"}`)
	joinGuest(t, n, created.ID, "a")
	joinGuest(t, n, created.ID, "b")
	c := guestCaller(created.ID)
	for i, text := range []string{"from-a", "from-b"} {
		body, _ := json.Marshal(map[string]any{"text": text})
		res, err := n.Do(context.Background(), c, "share.send", body)
		if err != nil {
			t.Fatalf("send %d: %v", i, err)
		}
		raw, _ := json.Marshal(res)
		if !strings.Contains(string(raw), `"queued":true`) {
			t.Fatalf("send %d: %s", i, raw)
		}
	}
	items := n.Queue.List("c1")
	if len(items) != 2 {
		t.Fatalf("queue %d", len(items))
	}
	for _, it := range items {
		if it.Share != created.ID {
			t.Fatalf("item share %q", it.Share)
		}
	}
}

func TestShareSendApprove(t *testing.T) {
	n, _ := readyShare(t, uaBubbles(4), "")
	n.SetSender(&fakeSender{connected: true})
	hook(t, n, "afterAgentThought", `{"conversation_id":"c1","text":"t"}`)
	created := createShare(t, n, `{"host":"cursor","conversation":"c1","history":"all","mode":"approve"}`)
	c := guestCaller(created.ID)
	res, err := n.Do(context.Background(), c, "share.send", json.RawMessage(`{"text":"please send"}`))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(res)
	var pending struct {
		Pending string `json:"pending"`
	}
	if json.Unmarshal(raw, &pending) != nil || pending.Pending == "" {
		t.Fatalf("pending: %s", raw)
	}
	phone := pairStored(t, n, "share-owner", capability.KeyNonExportable, answerAndRead())
	if _, err := n.Do(context.Background(), phone, string(capability.ConfirmAnswer), json.RawMessage(`{"id":"`+pending.Pending+`","result":"`+confirm.ResultApprove+`"}`)); err != nil {
		t.Fatal(err)
	}
	items := n.Queue.List("c1")
	if len(items) != 1 || items[0].Share != created.ID || items[0].Text != "please send" {
		t.Fatalf("delivered queue %+v", items)
	}
}

func TestShareSendLimits(t *testing.T) {
	n, _ := readyShare(t, uaBubbles(4), "")
	n.SetSender(&fakeSender{connected: true})
	read := createShare(t, n, `{"host":"cursor","conversation":"c1","history":"all","mode":"read"}`)
	if _, err := n.Do(context.Background(), guestCaller(read.ID), "share.send", json.RawMessage(`{"text":"no"}`)); code(err) != protocol.CodeUnauthorized {
		t.Fatalf("read send: %v", err)
	}
	send := createShare(t, n, `{"host":"cursor","conversation":"c1","history":"all","mode":"send"}`)
	long := `{"text":"` + strings.Repeat("x", 16001) + `"}`
	if _, err := n.Do(context.Background(), guestCaller(send.ID), "share.send", json.RawMessage(long)); code(err) != protocol.CodeBadRequest {
		t.Fatalf("overlong: %v", err)
	}
	for i := 0; i < 10; i++ {
		if _, err := n.Do(context.Background(), guestCaller(send.ID), "share.send", json.RawMessage(`{"text":"ok"}`)); err != nil {
			t.Fatalf("send %d: %v", i, err)
		}
	}
	if _, err := n.Do(context.Background(), guestCaller(send.ID), "share.send", json.RawMessage(`{"text":"ok"}`)); code(err) != protocol.CodeRateLimited {
		t.Fatalf("11th send: %v", err)
	}

	approve := createShare(t, n, `{"host":"cursor","conversation":"c1","history":"all","mode":"approve"}`)
	for i := 0; i < 5; i++ {
		if _, err := n.Do(context.Background(), guestCaller(approve.ID), "share.send", json.RawMessage(`{"text":"ask"}`)); err != nil {
			t.Fatalf("approve %d: %v", i, err)
		}
	}
	if _, err := n.Do(context.Background(), guestCaller(approve.ID), "share.send", json.RawMessage(`{"text":"ask"}`)); code(err) != protocol.CodeRateLimited {
		t.Fatalf("6th pending: %v", err)
	}
}

func TestShareRevokeClosesGuests(t *testing.T) {
	n, _ := readyShare(t, uaBubbles(4), "")
	created := createShare(t, n, `{"host":"cursor","conversation":"c1","history":"all","mode":"read"}`)
	sub := n.Hub.Subscribe(8)
	sub.MarkGuest(created.ID)
	sub.Watch("c1", true)
	if _, err := call(t, n, "share.revoke", `{"id":"`+created.ID+`"}`); err != nil {
		t.Fatal(err)
	}
	n.Hub.Publish(convEvent("activity", nil))
	noEvent(t, sub)
	select {
	case <-sub.Events():
		t.Fatal("guest subscription was closed")
	default:
	}
}

func TestShareStoreAndLogs(t *testing.T) {
	n, logs := readyShare(t, uaBubbles(4), shareTestTitle)
	n.SetSender(&fakeSender{connected: true})
	created := createShare(t, n, `{"host":"cursor","conversation":"c1","history":"all","mode":"send"}`)
	st, err := os.Stat(n.cfg.SharesPath())
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("shares.json mode %v", st.Mode().Perm())
	}
	_, link, err := identity.ParseShareLink(created.Link)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{"text": shareTestText})
	if _, err := n.Do(context.Background(), guestCaller(created.ID), "share.send", body); err != nil {
		t.Fatal(err)
	}
	out := logs.String()
	if strings.Contains(out, string(link.Secret)) || strings.Contains(out, "#share=") || strings.Contains(out, created.Link) {
		t.Fatal("logs contain the share secret or link")
	}
	if strings.Contains(out, shareTestText) {
		t.Fatal("logs contain the message text")
	}
	if strings.Contains(out, shareTestTitle) {
		t.Fatal("logs contain the conversation title")
	}
}

func TestSubscribeGuestDropsUnscoped(t *testing.T) {
	h := NewHub()
	s := h.SubscribeGuest(16, "sid")
	defer s.Close()
	s.Watch("c1", true)
	h.Publish(protocol.Event{Type: protocol.EventConversationsChanged, Data: json.RawMessage(`{"ids":["c1"]}`)})
	h.Publish(protocol.Event{Type: protocol.EventHostsChanged, Data: json.RawMessage(`{"hosts":{}}`)})
	h.Publish(protocol.Event{Type: eventConfirmChanged, Data: json.RawMessage(`{"id":"x"}`)})
	h.Publish(protocol.Event{Type: protocol.EventConversation, Conversation: "c1", Data: json.RawMessage(`{"type":"interrupt","ask":{"q":"secret"}}`)})
	h.Publish(protocol.Event{Type: protocol.EventConversation, Conversation: "c2", Data: json.RawMessage(`{"type":"approval"}`)})
	h.Publish(protocol.Event{Type: "device.paired", Data: json.RawMessage(`{"id":"dev"}`)})
	noEvent(t, s)
	h.Publish(convEvent("activity", nil))
	ev := next(t, s)
	if !strings.Contains(string(ev.Data), `"activity"`) {
		t.Fatalf("allowed event dropped: %s", ev.Data)
	}
}

func TestShareGuestSessionNoUnscoped(t *testing.T) {
	n, _ := readyShare(t, uaBubbles(4), "")
	created := createShare(t, n, `{"host":"cursor","conversation":"c1","history":"all","mode":"read"}`)
	g := joinGuest(t, n, created.ID, "race")
	m := startSession(t, n, sessionSpec{entry: entryTailnet, source: "guest-race"})
	if res := m.do(t, signed(n, g, "share.info", `{}`)); res.Error != nil {
		t.Fatalf("share.info: %+v", res.Error)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				n.Hub.Publish(protocol.Event{Type: protocol.EventConversationsChanged, Data: json.RawMessage(`{"ids":["c1"]}`)})
				n.Hub.Publish(protocol.Event{Type: protocol.EventHostsChanged, Data: json.RawMessage(`{"hosts":{}}`)})
				n.Hub.Publish(protocol.Event{Type: eventConfirmChanged, Data: json.RawMessage(`{"id":"x"}`)})
				n.Hub.Publish(protocol.Event{Type: protocol.EventConversation, Conversation: "other", Data: json.RawMessage(`{"type":"interrupt","ask":{"q":"secret"}}`)})
				n.Hub.Publish(protocol.Event{Type: "device.paired", Data: json.RawMessage(`{"id":"dev"}`)})
				n.Hub.Publish(protocol.Event{Type: protocol.EventUpdateChanged, Data: json.RawMessage(`{"update":{"state":"idle"}}`)})
			}
		}
	}()
	res, extra := m.doKeep(t, signed(n, g, "share.subscribe", `{}`))
	close(stop)
	wg.Wait()
	if res.Error != nil {
		t.Fatalf("share.subscribe: %+v", res.Error)
	}
	deadline := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(deadline) {
		select {
		case raw := <-m.toClient:
			extra = append(extra, string(raw))
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}
	for _, s := range extra {
		for _, bad := range []string{"conversations.changed", "hosts.changed", "confirm.changed", `"interrupt"`, "device.paired", "update.changed", "secret"} {
			if strings.Contains(s, bad) {
				t.Fatalf("unscoped event reached the guest: %s", s)
			}
		}
	}
}

func (m *memTransport) doKeep(t *testing.T, req protocol.Request) (protocol.Response, []string) {
	t.Helper()
	m.send(t, req)
	var extra []string
	for {
		f, ok := m.next(t, 5*time.Second)
		if !ok {
			t.Fatalf("the session ended without answering %s", req.Action)
		}
		raw, _ := json.Marshal(f)
		if string(f["kind"]) != `"res"` {
			extra = append(extra, string(raw))
			continue
		}
		var res protocol.Response
		_ = json.Unmarshal(raw, &res)
		if res.ID == req.ID {
			return res, extra
		}
		extra = append(extra, string(raw))
	}
}

func TestShareSubscribeReplayClips(t *testing.T) {
	clock := time.Unix(1_700_000_000, 0)
	n, _ := readyShare(t, uaBubbles(20), "")
	n.now = func() time.Time { return clock }
	n.shares.now = n.now

	none := createShare(t, n, `{"host":"cursor","conversation":"c1","history":"none","mode":"read"}`)
	count := createShare(t, n, `{"host":"cursor","conversation":"c1","history":10,"mode":"read"}`)
	all := createShare(t, n, `{"host":"cursor","conversation":"c1","history":"all","mode":"read"}`)
	createdAt := n.shares.liveOf(none.ID).Created
	oldTS := (createdAt - 10) * 1000
	newTS := createdAt*1000 + 1
	appendThought := func(ts int64, extra map[string]any) {
		t.Helper()
		extra["type"] = "thought"
		raw, _ := json.Marshal(extra)
		if _, err := n.Events.Append(protocol.Event{Type: protocol.EventConversation, Conversation: "c1", TS: ts, Data: raw}); err != nil {
			t.Fatal(err)
		}
	}
	appendThought(oldTS, map[string]any{"tag": "old", "rowid": 1})
	appendThought(newTS, map[string]any{"tag": "new"})
	appendThought(newTS, map[string]any{"tag": "inrange", "rowid": 11})
	appendThought(newTS, map[string]any{"tag": "before", "rowid": 5})

	replay := func(id string) []string {
		t.Helper()
		sub := n.Hub.SubscribeGuest(32, id)
		t.Cleanup(sub.Close)
		c := Caller{Remote: true, Device: "g", Share: id, Sub: func() *Sub { return sub }}
		if _, err := n.shareSubscribe(context.Background(), c, nil); err != nil {
			t.Fatal(err)
		}
		var tags []string
		deadline := time.Now().Add(200 * time.Millisecond)
		for time.Now().Before(deadline) {
			select {
			case ev := <-sub.Events():
				var d struct {
					Tag string `json:"tag"`
				}
				_ = json.Unmarshal(ev.Data, &d)
				if d.Tag != "" {
					tags = append(tags, d.Tag)
				}
			default:
				time.Sleep(5 * time.Millisecond)
			}
		}
		return tags
	}
	if got := replay(none.ID); slices.Contains(got, "old") {
		t.Fatalf("none replayed pre-share events: %v", got)
	} else if !slices.Contains(got, "new") {
		t.Fatalf("none dropped post-share events: %v", got)
	}
	if got := replay(count.ID); slices.Contains(got, "old") || slices.Contains(got, "before") {
		t.Fatalf("count replayed events before from_rowid: %v", got)
	} else if !slices.Contains(got, "inrange") {
		t.Fatalf("count dropped an in-range event: %v", got)
	}
	if got := replay(all.ID); !slices.Contains(got, "old") || !slices.Contains(got, "new") {
		t.Fatalf("all should keep every thought: %v", got)
	}
}

func TestShareReadBeforeBoundary(t *testing.T) {
	n, _ := readyShare(t, uaBubbles(20), "")
	created := createShare(t, n, `{"host":"cursor","conversation":"c1","history":10,"mode":"read"}`)
	page, err := n.Do(context.Background(), guestCaller(created.ID), "share.read", json.RawMessage(`{"before_rowid":11,"limit":40}`))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(page)
	var got struct {
		Bubbles []db.Bubble `json:"bubbles"`
	}
	_ = json.Unmarshal(raw, &got)
	if len(got.Bubbles) != 0 {
		t.Fatalf("before_rowid at from_rowid returned %d bubbles", len(got.Bubbles))
	}
}

func TestShareSendPendingCapConcurrent(t *testing.T) {
	n, _ := readyShare(t, uaBubbles(4), "")
	n.SetSender(&fakeSender{connected: true})
	created := createShare(t, n, `{"host":"cursor","conversation":"c1","history":"all","mode":"approve"}`)
	c := guestCaller(created.ID)
	var mu sync.Mutex
	ok, limited, other := 0, 0, 0
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := n.Do(context.Background(), c, "share.send", json.RawMessage(`{"text":"ask"}`))
			mu.Lock()
			defer mu.Unlock()
			switch code(err) {
			case "":
				ok++
			case protocol.CodeRateLimited:
				limited++
			default:
				other++
			}
		}()
	}
	wg.Wait()
	if other != 0 {
		t.Fatalf("unexpected errors: ok %d limited %d other %d", ok, limited, other)
	}
	if ok > sharePendingMax {
		t.Fatalf("accepted %d pending, cap %d", ok, sharePendingMax)
	}
	sh := n.shares.liveOf(created.ID)
	if sh == nil || len(sh.Approvals) > sharePendingMax {
		t.Fatalf("store pending %v", sh)
	}
	if n.shares.pendingCount(created.ID) > sharePendingMax {
		t.Fatalf("pendingCount %d", n.shares.pendingCount(created.ID))
	}
}

func TestShareSendApproveEdited(t *testing.T) {
	n, _ := readyShare(t, uaBubbles(4), "")
	n.SetSender(&fakeSender{connected: true})
	hook(t, n, "afterAgentThought", `{"conversation_id":"c1","text":"t"}`)
	created := createShare(t, n, `{"host":"cursor","conversation":"c1","history":"all","mode":"approve"}`)
	res, err := n.Do(context.Background(), guestCaller(created.ID), "share.send", json.RawMessage(`{"text":"please send"}`))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(res)
	var pending struct {
		Pending string `json:"pending"`
	}
	if json.Unmarshal(raw, &pending) != nil || pending.Pending == "" {
		t.Fatalf("pending: %s", raw)
	}
	body, _ := json.Marshal(map[string]any{"id": pending.Pending, "result": confirm.ResultApprove, "text": "edited-by-owner"})
	phone := pairStored(t, n, "share-owner", capability.KeyNonExportable, answerAndRead())
	if _, err := n.Do(context.Background(), phone, string(capability.ConfirmAnswer), body); err != nil {
		t.Fatal(err)
	}
	items := n.Queue.List("c1")
	if len(items) != 1 || items[0].Text != "edited-by-owner" {
		t.Fatalf("edited delivery %+v", items)
	}
}

func TestShareSendTwoGuestsConcurrent(t *testing.T) {
	n, _ := readyShare(t, uaBubbles(4), "")
	n.SetSender(&fakeSender{connected: true})
	hook(t, n, "afterAgentThought", `{"conversation_id":"c1","text":"t"}`)
	created := createShare(t, n, `{"host":"cursor","conversation":"c1","history":"all","mode":"send"}`)
	g1 := joinGuest(t, n, created.ID, "a")
	g2 := joinGuest(t, n, created.ID, "b")
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i, g := range []*identity.Identity{g1, g2} {
		wg.Add(1)
		go func(i int, g *identity.Identity) {
			defer wg.Done()
			body, _ := json.Marshal(map[string]any{"text": "from-" + strconv.Itoa(i)})
			_, err := n.Do(context.Background(), Caller{Remote: true, Device: g.ID(), Share: created.ID}, "share.send", body)
			errs <- err
		}(i, g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	items := n.Queue.List("c1")
	if len(items) != 2 {
		t.Fatalf("queue %d", len(items))
	}
	for _, it := range items {
		if it.Share != created.ID {
			t.Fatalf("item share %q", it.Share)
		}
	}
}

func TestShareSettleEventOnlyThisShare(t *testing.T) {
	n, _ := readyShare(t, uaBubbles(4), "")
	a := createShare(t, n, `{"host":"cursor","conversation":"c1","history":"all","mode":"read"}`)
	b := createShare(t, n, `{"host":"cursor","conversation":"c1","history":"all","mode":"read"}`)
	sa := n.Hub.SubscribeGuest(8, a.ID)
	sb := n.Hub.SubscribeGuest(8, b.ID)
	defer sa.Close()
	defer sb.Close()
	sa.Watch("c1", true)
	sb.Watch("c1", true)
	n.EmitData(protocol.EventConversation, "c1", map[string]any{"type": "share", "share": a.ID, "action": "approved", "pending": "p1"})
	ev := next(t, sa)
	if !strings.Contains(string(ev.Data), a.ID) {
		t.Fatalf("guest a missed its settle: %s", ev.Data)
	}
	noEvent(t, sb)
}
