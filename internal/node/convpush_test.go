package node

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/cursor/hooks"
	"github.com/Miks221/tether-public/internal/kiro"
	"github.com/Miks221/tether-public/internal/kiro/kirotest"
	"github.com/Miks221/tether-public/internal/webpush"
)

// pushInbox is a push service that opens what it gets (RFC 8291,
// aes128gcm) with the one browser key pair every test subscription uses.
type pushInbox struct {
	srv  *httptest.Server
	priv *ecdh.PrivateKey
	auth []byte
	mu   sync.Mutex
	got  []pushGot
}

type pushGot struct {
	path string // the endpoint's path: whose subscription it was
	msg  webpush.Message
}

func newPushInbox(t *testing.T) *pushInbox {
	t.Helper()
	b := &pushInbox{auth: make([]byte, 16)}
	var err error
	if b.priv, err = ecdh.P256().GenerateKey(rand.Reader); err != nil {
		t.Fatal(err)
	}
	_, _ = rand.Read(b.auth)
	b.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		msg, err := b.open(body)
		if err != nil {
			t.Errorf("push body: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		b.mu.Lock()
		b.got = append(b.got, pushGot{r.URL.Path, msg})
		b.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(b.srv.Close)
	return b
}

func (b *pushInbox) open(body []byte) (webpush.Message, error) {
	var m webpush.Message
	if len(body) < 21 || len(body) < 21+int(body[20]) {
		return m, errors.New("short body")
	}
	salt, asPub, ct := body[:16], body[21:21+int(body[20])], body[21+int(body[20]):]
	peer, err := ecdh.P256().NewPublicKey(asPub)
	if err != nil {
		return m, err
	}
	secret, err := b.priv.ECDH(peer)
	if err != nil {
		return m, err
	}
	info := "WebPush: info\x00" + string(b.priv.PublicKey().Bytes()) + string(asPub)
	ikm, err := hkdf.Key(sha256.New, secret, b.auth, info, 32)
	if err != nil {
		return m, err
	}
	cek, _ := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: aes128gcm\x00", 16)
	nonce, _ := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: nonce\x00", 12)
	block, err := aes.NewCipher(cek)
	if err != nil {
		return m, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return m, err
	}
	plain, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		return m, err
	}
	plain = bytes.TrimRight(plain, "\x00")
	if len(plain) == 0 || plain[len(plain)-1] != 2 {
		return m, errors.New("no record delimiter")
	}
	return m, json.Unmarshal(plain[:len(plain)-1], &m)
}

func (b *pushInbox) sub(device, path string, mute ...string) webpush.Subscription {
	return webpush.Subscription{Device: device, Endpoint: b.srv.URL + path, P256dh: base64.RawURLEncoding.EncodeToString(b.priv.PublicKey().Bytes()),
		Auth: base64.RawURLEncoding.EncodeToString(b.auth), Added: 1, Mute: mute}
}

func (b *pushInbox) all() []pushGot {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]pushGot(nil), b.got...)
}

// summary is each push as "path type host conv", sorted.
func (b *pushInbox) summary() string {
	var out []string
	for _, g := range b.all() {
		out = append(out, strings.Join([]string{g.path, g.msg.Type, g.msg.Host, g.msg.Conv}, " "))
	}
	sort.Strings(out)
	return strings.Join(out, "\n")
}

// waitPushes waits until want pushes came, then a little longer for any
// that should not.
func (b *pushInbox) waitPushes(t *testing.T, want int) []pushGot {
	t.Helper()
	waitFor(t, underLoad, func() bool { return len(b.all()) >= want })
	time.Sleep(150 * time.Millisecond)
	got := b.all()
	if len(got) != want {
		t.Fatalf("%d pushes, want %d:\n%s", len(got), want, b.summary())
	}
	return got
}

// pushTo turns push on for n, sending to inbox, with these subscriptions
// stored as the node keeps them; a done looks again after 30 ms.
func pushTo(t *testing.T, n *Node, inbox *pushInbox, subs ...webpush.Subscription) {
	t.Helper()
	keys, _, err := webpush.Init(filepath.Join(t.TempDir(), "vapid.json"))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(subs)
	if err := os.WriteFile(n.cfg.PushSubsPath(), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := webpush.OpenSubs(n.cfg.PushSubsPath())
	if err != nil {
		t.Fatal(err)
	}
	n.cf.pushMu.Lock()
	n.cf.push = &webpush.Sender{Keys: keys, Subject: "https://tether.example", Client: inbox.srv.Client()}
	n.cf.pushMu.Unlock()
	n.cf.subs = store
	n.cp.settle = 30 * time.Millisecond
}

const (
	pushConvA = "11111111-2222-4333-8444-555555555551"
	pushConvB = "11111111-2222-4333-8444-555555555552"
)

// Spec: a done goes out only when, after the settle, the conversation
// neither runs nor waits and nothing waits in its queue.
func TestConvPushDoneWaitsForEmptyQueue(t *testing.T) {
	n, _ := newQueueNode(t, testConfig(t))
	inbox := newPushInbox(t)
	phone := pairConfirmDevice(t, n, capability.DefaultSet())
	pushTo(t, n, inbox, inbox.sub(phone.Device, "/p"))
	if _, _, err := n.Queue.EnqueueFor(hostDSH, "dq", "waiting", "local", "", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	n.convPush(webpush.KindDone, hostDSH, "dq", "")
	n.convPush(webpush.KindDone, hostDSH, "dg", "")
	n.dsh.mu.Lock()
	n.dsh.gen["dg"] = true // the next turn started within the settle
	n.dsh.mu.Unlock()
	n.convPush(webpush.KindDone, hostDSH, "di", "")
	got := inbox.waitPushes(t, 1)
	if m := got[0].msg; m.Type != "done" || m.Host != hostDSH || m.Conv != "di" || m.ID != "conv:dsh:di" || m.Node != n.rem.id.ID() || m.Computer == "" {
		t.Fatalf("push %+v", m)
	}
}

// Spec: the same push about the same card, request or turn goes out once;
// one without a ref once within the quiet time (a hook and a window that
// report the same end).
func TestConvPushDedup(t *testing.T) {
	n, _ := newQueueNode(t, testConfig(t))
	inbox := newPushInbox(t)
	phone := pairConfirmDevice(t, n, capability.DefaultSet())
	pushTo(t, n, inbox, inbox.sub(phone.Device, "/p"))
	for range 3 {
		n.convPush(webpush.KindAsk, hostDSH, "d1", "call-1") // a bridge that reconnects and reports it again
		n.convPush(webpush.KindDone, hostDSH, "d2", "")
	}
	inbox.waitPushes(t, 2)
	n.convPush(webpush.KindAsk, hostDSH, "d1", "call-2") // another question
	inbox.waitPushes(t, 3)
	if s := inbox.summary(); s != "/p ask dsh d1\n/p ask dsh d1\n/p done dsh d2" {
		t.Fatalf("pushes:\n%s", s)
	}
}

func TestConvPushTransientWorkInvalidatesEnd(t *testing.T) {
	server, _ := newQueueNode(t, testConfig(t))
	inbox := newPushInbox(t)
	phone := pairConfirmDevice(t, server, capability.DefaultSet())
	pushTo(t, server, inbox, inbox.sub(phone.Device, "/p"))
	server.convPush(webpush.KindDone, hostDSH, "resumed", "early")
	for _, running := range []bool{true, false} {
		server.dsh.mu.Lock()
		server.dsh.gen["resumed"] = running
		server.dsh.mu.Unlock()
		server.noteHost(hostDSH)
	}
	server.convPush(webpush.KindDone, hostDSH, "asked", "early")
	server.convPush(webpush.KindAsk, hostDSH, "asked", "ask")
	server.convPush(webpush.KindDone, hostDSH, "again", "one")
	server.convPush(webpush.KindDone, hostDSH, "again", "two")
	server.convPush(webpush.KindDone, hostDSH, "inflight", "")
	server.hq.delivered("inflight", server.hq.endMark(), server.now())
	inbox.waitPushes(t, 2)
	time.Sleep(3 * server.cp.settle)
	if got := inbox.summary(); got != "/p ask dsh asked\n/p done dsh again" {
		t.Fatalf("unexpected intermediate pushes: %s", got)
	}
	server.convPush(webpush.KindDone, hostDSH, "resumed", "final")
	if got := inbox.waitPushes(t, 3); got[2].msg.Conv != "resumed" {
		t.Fatal("lost final push")
	}
}

type busyTitle struct {
	fakeHistory
	entered chan struct{}
	release chan struct{}
}

func (history *busyTitle) List(ctx context.Context, opt db.ListOptions) ([]db.Conversation, error) {
	close(history.entered)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-history.release:
	}
	return history.fakeHistory.List(ctx, opt)
}

func TestConvPushTitleRace(t *testing.T) {
	server, _ := newQueueNode(t, testConfig(t))
	inbox := newPushInbox(t)
	phone := pairConfirmDevice(t, server, capability.DefaultSet())
	pushTo(t, server, inbox, inbox.sub(phone.Device, "/p"))
	history := &busyTitle{fakeHistory: fakeHistory{list: []db.Conversation{{ID: pushConvA, Title: "first"}}}, entered: make(chan struct{}), release: make(chan struct{})}
	server.SetHistory(history)
	server.convPush(webpush.KindDone, hostCursor, pushConvA, "old")
	select {
	case <-history.entered:
	case <-time.After(underLoad):
		t.Fatal("no title query")
	}
	server.convPush(webpush.KindDone, hostDSH, pushConvA, "other")
	server.turnStarted(pushConvA)
	close(history.release)
	inbox.waitPushes(t, 1)
	time.Sleep(3 * server.cp.settle)
	if got := inbox.summary(); got != "/p done dsh "+pushConvA {
		t.Errorf("stale title or wrong host: %s", got)
	}
}

func TestConvPushCodexPendingWork(t *testing.T) {
	home := codexTestHome(t)
	useFakeCodexIPC(t)
	server, _ := newQueueNode(t, codexQueueConfig(t, home))
	inbox := newPushInbox(t)
	phone := pairConfirmDevice(t, server, capability.DefaultSet())
	pushTo(t, server, inbox, inbox.sub(phone.Device, "/p"))
	server.codexTick(t.Context())
	codexAppend(t, home, "busy.jsonl", codexBusy, codexEvent("task_complete", `,"turn_id":"t9","last_agent_message":"Next:\n待完成：检查发布"`))
	server.codexTick(t.Context())
	time.Sleep(4 * server.cp.settle)
	if len(inbox.all()) != 0 {
		t.Fatal("pending work pushed")
	}
	codexAppend(t, home, "busy.jsonl", codexBusy, codexEvent("task_started", `,"turn_id":"t10"`))
	server.codexTick(t.Context())
	codexAppend(t, home, "busy.jsonl", codexBusy, codexEvent("task_complete", `,"turn_id":"t10","last_agent_message":"Next:\n无"`))
	server.codexTick(t.Context())
	if got := inbox.waitPushes(t, 1); got[0].msg.Type != "done" {
		t.Fatal("missing final end")
	}
}

// A title that is a brief or a pasted message shows its first line with
// words, without Markdown marks.
func TestPushTitle(t *testing.T) {
	cases := []struct{ in, want string }{
		{"手机托管 | 部署设计与迁移", "手机托管 | 部署设计与迁移"},
		{"# 任务：刷机工位桌面应用的界面设计（可运行前端原型）\n\n（本简报由主 agent 拟写）\n\n## 背景", "任务：刷机工位桌面应用的界面设计（可运行前端原型）"},
		{"\n---\n## **背景**\n正文", "背景"},
		{"> 1. `go test` 挂了\r\n第二行", "go test 挂了"},
		{"- [x] 跑一下", "[x] 跑一下"},
		{"Issue  clarification\x7f", "Issue clarification"},
		{"---\n\n", ""},
		{"", ""},
		{strings.Repeat("长", 50), strings.Repeat("长", pushTitleRunes-1) + "…"},
	}
	for _, c := range cases {
		if got := pushTitle(c.in); got != c.want {
			t.Errorf("pushTitle(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// Spec: the payload names the computer, the host and the conversation with
// its title cut to 40 characters; the log names none of the title. A
// conversation the lists leave out (a subagent) gets no done.
func TestConvPushCursorDoneSkipsUnlisted(t *testing.T) {
	n, logs := newQueueNode(t, testConfig(t))
	n.cfg.Relay.Name = "书房"
	title := "SECRET-title " + strings.Repeat("长", 80)
	n.SetHistory(&fakeHistory{list: []db.Conversation{{ID: pushConvA, Title: title}}})
	inbox := newPushInbox(t)
	phone := pairConfirmDevice(t, n, capability.DefaultSet())
	pushTo(t, n, inbox, inbox.sub(phone.Device, "/p"))
	n.afterStop(hooks.Result{Hook: "stop", Known: true, Conversation: pushConvB, StopStatus: "completed"})
	n.afterStop(hooks.Result{Hook: "stop", Known: true, Conversation: pushConvA, StopStatus: "completed"})
	n.afterStop(hooks.Result{Hook: "stop", Known: true, Conversation: pushConvB, StopStatus: "aborted"})
	got := inbox.waitPushes(t, 1)
	m := got[0].msg
	if m.Type != "done" || m.Host != hostCursor || m.Conv != pushConvA || m.Computer != "书房" || m.Node != n.rem.id.ID() {
		t.Fatalf("push %+v", m)
	}
	if utf8.RuneCountInString(m.Title) != pushTitleRunes || !strings.HasPrefix(m.Title, "SECRET-title 长") || !strings.HasSuffix(m.Title, "…") {
		t.Fatalf("title %q", m.Title)
	}
	if strings.Contains(logs.String(), "SECRET") || strings.Contains(logs.String(), "长长") {
		t.Fatalf("the log has the title: %s", logs.String())
	}
	if !strings.Contains(logs.String(), `"msg":"conversation push","kind":"done","reason":"","host":"cursor","conversation":"`+pushConvA+`"`) {
		t.Fatalf("no push line: %s", logs.String())
	}
}

// Spec: a card that needs a person is an ask; a stop the clients are told
// about is an error, unless someone stopped the turn or automatic handling
// took it; the auto-resume cap is an error with reason limit.
func TestConvPushCursorCards(t *testing.T) {
	n, _ := newQueueNode(t, testConfig(t))
	inbox := newPushInbox(t)
	phone := pairConfirmDevice(t, n, capability.DefaultSet())
	pushTo(t, n, inbox, inbox.sub(phone.Device, "/p"))
	n.emitInterrupt("c1", interruptEvent{Type: eventInterrupt, Class: "network", Action: "resume", Auto: true, CardID: "k1"})
	n.emitInterrupt("c2", interruptEvent{Type: eventInterrupt, Class: "quota", Action: "notify", CardID: "k2", Text: "SECRET card words"})
	n.emitInterrupt("c3", interruptEvent{Type: eventInterrupt, Class: "stopped", Action: "notify", Reason: reasonHand, CardID: arStopPrefix + "c3", quiet: true})
	n.arLimit("c4", "", 30)
	n.emitInterrupt("c5", interruptEvent{Type: eventApproval, CardID: "k5"})
	n.emitInterrupt("c6", interruptEvent{Type: eventInterrupt, Class: askClass, Action: "notify", CardID: askCardPrefix + "tc6"})
	n.emitInterrupt("c7", interruptEvent{Type: eventInterrupt, Class: "model-terms", Action: "notify", CardID: "k7"})
	n.emitInterrupt("c8", interruptEvent{Type: eventInterrupt, Class: "stopped", Action: "notify", Reason: reasonPutBack, CardID: arStopPrefix + "c8"})
	n.emitInterrupt("c6", interruptEvent{Type: eventInterrupt, Class: askClass, Action: "answered", CardID: askCardPrefix + "tc6"})
	inbox.waitPushes(t, 6)
	if s := inbox.summary(); s != "/p ask cursor c5\n/p ask cursor c6\n/p ask cursor c7\n/p error cursor c2\n/p error cursor c4\n/p error cursor c8" {
		t.Fatalf("pushes:\n%s", s)
	}
	for _, g := range inbox.all() {
		if (g.msg.Conv == "c4") != (g.msg.Reason == "limit") {
			t.Fatalf("reason %+v", g.msg)
		}
		if strings.Contains(g.msg.Title, "SECRET") {
			t.Fatal("card words in a push")
		}
	}
}

// Spec: a stop card names only its conversation; one stop is pushed once
// even when a reloaded window reports it again, and the next stop (more
// steps) is pushed too.
func TestConvPushStopsByStep(t *testing.T) {
	n, _ := newQueueNode(t, testConfig(t))
	inbox := newPushInbox(t)
	phone := pairConfirmDevice(t, n, capability.DefaultSet())
	pushTo(t, n, inbox, inbox.sub(phone.Device, "/p"))
	card := arStopPrefix + "c9"
	for _, steps := range []int{4, 4, 7} {
		n.emitInterrupt("c9", interruptEvent{Type: eventInterrupt, Class: "stopped", Action: "notify", Reason: reasonPutBack, CardID: card, pushRef: stopRef(card, steps)})
		time.Sleep(50 * time.Millisecond)
	}
	inbox.waitPushes(t, 2)
}

// Spec: a billing card is pushed as an error when automatic resume leaves
// it to a person; while automatic resume tries it, only giving up pushes.
func TestConvPushBillingWaitsForAutoResume(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	inbox := newPushInbox(t)
	phone := pairConfirmDevice(t, n, capability.DefaultSet())
	pushTo(t, n, inbox, inbox.sub(phone.Device, "/p"))
	b1 := billingCard
	b1.Conversation = "c1"
	fb.show("c1", b1)
	got := inbox.waitPushes(t, 1)
	if m := got[0].msg; m.Type != "error" || m.Conv != "c1" || m.Reason != "" {
		t.Fatalf("push %+v", m)
	}
	rec := recordInterrupts(t, n)
	turnOn(t, n, time.Hour)
	setWaits(n, 40*time.Millisecond, time.Hour)
	fb.send(arGlass("c2", true, []RunningConv{{Conversation: "c2"}}, nil, map[string]string{"c2": "generating"}))
	waitFor(t, underLoad, func() bool { return n.ranRecently("c2") })
	b2 := billingCard
	b2.ID, b2.Conversation = "k7", "c2"
	stopped := arGlass("c2", false, []RunningConv{}, []StoppedConv{}, map[string]string{"c2": "aborted"})
	stopped.Cards = []Card{b2}
	fb.send(stopped)
	rec.wait(t, "c2", 1, atLimit)
	got = inbox.waitPushes(t, 2)
	if m := got[1].msg; m.Type != "error" || m.Conv != "c2" || m.Reason != "limit" {
		t.Fatalf("push %+v", m)
	}
}

// Spec: DSH: a bridge that connects repeats each idle session's last end,
// which is no news; an end after the node saw the session generate is. A
// question is an ask once.
func TestConvPushDSHEnds(t *testing.T) {
	const (
		da = "session-11111111-2222-4333-8444-555555555551"
		db = "session-11111111-2222-4333-8444-555555555552"
		dc = "session-11111111-2222-4333-8444-555555555553"
	)
	n, _ := newQueueNode(t, testConfig(t))
	inbox := newPushInbox(t)
	phone := pairConfirmDevice(t, n, capability.DefaultSet())
	pushTo(t, n, inbox, inbox.sub(phone.Device, "/p"))
	say := func(v map[string]any) {
		raw, _ := json.Marshal(v)
		n.dshApply(raw)
	}
	turn := func(id string, generating bool, reason string) {
		say(map[string]any{"kind": "generating", "id": id, "generating": generating, "reason": reason})
	}
	turn(da, false, "")
	turn(db, false, "error")
	time.Sleep(150 * time.Millisecond)
	if got := inbox.all(); len(got) != 0 {
		t.Fatalf("a replayed end pushed:\n%s", inbox.summary())
	}
	turn(da, true, "")
	turn(da, false, "")
	turn(db, true, "")
	turn(db, false, "error")
	turn(dc, true, "")
	turn(dc, false, "aborted")
	for range 2 {
		say(map[string]any{"kind": "ask", "id": dc, "ask": map[string]any{"tool_call_id": "q1", "kind": "question", "title": "SECRET"}})
	}
	inbox.waitPushes(t, 3)
	if s := inbox.summary(); s != "/p ask dsh "+dc+"\n/p done dsh "+da+"\n/p error dsh "+db {
		t.Fatalf("pushes:\n%s", s)
	}
}

// Spec: a device gets a host's conversation pushes only when it may read
// that host's conversations, and not the kinds it turned off.
func TestConvPushMuteAndGrants(t *testing.T) {
	n, _ := newQueueNode(t, testConfig(t))
	inbox := newPushInbox(t)
	all := pairConfirmDevice(t, n, capability.DefaultSet())
	quiet := pairConfirmDevice(t, n, capability.DefaultSet())
	blind := pairConfirmDevice(t, n, capability.Set{capability.ConfirmRead: true, capability.CodexConversationRead: true})
	pushTo(t, n, inbox, inbox.sub(all.Device, "/all"), inbox.sub(quiet.Device, "/quiet", webpush.KindDone), inbox.sub(blind.Device, "/blind"))
	n.convPush(webpush.KindDone, hostDSH, "d1", "")
	n.convPush(webpush.KindError, hostDSH, "d2", "")
	inbox.waitPushes(t, 3)
	if s := inbox.summary(); s != "/all done dsh d1\n/all error dsh d2\n/quiet error dsh d2" {
		t.Fatalf("pushes:\n%s", s)
	}
}

// Spec: Codex's end of a turn: completed is done, an error is error, a
// stop by hand says nothing.
func TestConvPushCodexEnds(t *testing.T) {
	home := codexTestHome(t)
	useFakeCodexIPC(t)
	n, _ := newQueueNode(t, codexQueueConfig(t, home))
	inbox := newPushInbox(t)
	phone := pairConfirmDevice(t, n, capability.DefaultSet())
	pushTo(t, n, inbox, inbox.sub(phone.Device, "/p"))
	ctx := context.Background()
	n.codexTick(ctx)
	codexAppend(t, home, "busy.jsonl", codexBusy, codexEvent("task_complete", `,"turn_id":"t9"`))
	n.codexTick(ctx)
	got := inbox.waitPushes(t, 1)
	if m := got[0].msg; m.Type != "done" || m.Host != hostCodex || m.Conv != codexBusy || m.Title != "title" {
		t.Fatalf("push %+v", m)
	}
	codexAppend(t, home, "busy.jsonl", codexBusy, codexEvent("task_started", `,"turn_id":"t10"`))
	n.codexTick(ctx)
	codexAppend(t, home, "busy.jsonl", codexBusy, codexEvent("turn_aborted", `,"turn_id":"t10"`))
	n.codexTick(ctx)
	codexAppend(t, home, "busy.jsonl", codexBusy, codexEvent("task_started", `,"turn_id":"t11"`))
	n.codexTick(ctx)
	codexAppend(t, home, "busy.jsonl", codexBusy, codexEvent("task_complete", `,"turn_id":"t11","error":{"message":"SECRET"}`))
	n.codexTick(ctx)
	got = inbox.waitPushes(t, 2)
	if m := got[1].msg; m.Type != "error" || m.Conv != codexBusy {
		t.Fatalf("push %+v", m)
	}
}

// Spec: Kiro's end of a turn: a normal end is done, a cancelled one says
// nothing, an error automatic 继续 does not take is error; a permission
// request is an ask, once.
func TestConvPushKiroEnds(t *testing.T) {
	settle := kiroAutoSettle
	kiroAutoSettle = 10 * time.Millisecond
	t.Cleanup(func() { kiroAutoSettle = settle })
	ws := t.TempDir()
	home := kiroTestHome(t, ws)
	n, _ := startKiroNode(t, home, func(c *config.Node) { c.Policy.NetworkResumeLimit = 0 })
	inbox := newPushInbox(t)
	phone := pairConfirmDevice(t, n, capability.DefaultSet())
	pushTo(t, n, inbox, inbox.sub(phone.Device, "/p"))
	srv := kirotest.Start(t, kiroToken)
	dialKiroBridge(t, n, []string{ws}, srv.Endpoint(1, ws))
	kiroWait(t, "the window connected", func() bool { return kiroConnected(n) == 1 })
	busyThenIdle := func() {
		srv.Notify("_kiro/sessions/changed", map[string]any{"upserted": []map[string]any{{"sessionId": kiroSess, "status": "in_progress"}}, "deleted": []string{}})
		kiroWait(t, "busy", func() bool { return kiro.Busy(n.kiro.status(kiroSess)) })
		srv.Notify("_kiro/sessions/changed", map[string]any{"upserted": []map[string]any{{"sessionId": kiroSess, "status": "idle"}}, "deleted": []string{}})
		kiroWait(t, "idle", func() bool { return !kiro.Busy(n.kiro.status(kiroSess)) })
	}
	kiroFailedTurn(t, home, "t1", "", "")
	busyThenIdle()
	got := inbox.waitPushes(t, 1)
	if m := got[0].msg; m.Type != "done" || m.Host != hostKiro || m.Conv != kiroSess {
		t.Fatalf("push %+v", m)
	}
	kiroTurn(t, home, "turn_start", "t2", "")
	kiroTurn(t, home, "turn_end", "t2", "cancelled")
	busyThenIdle()
	kiroFailedTurn(t, home, "t3", "ConnectionResetError", "SECRET connection was interrupted")
	busyThenIdle()
	got = inbox.waitPushes(t, 2)
	if m := got[1].msg; m.Type != "error" || m.Conv != kiroSess {
		t.Fatalf("push %+v", m)
	}
	for range 2 {
		n.kiroFlush(nil, nil, []kiro.Ask{{Session: kiroSess, ToolCallID: "tc-1", Kind: "permission", Title: "SECRET command"}})
	}
	got = inbox.waitPushes(t, 3)
	if m := got[2].msg; m.Type != "ask" || m.Conv != kiroSess || strings.Contains(m.Title, "SECRET") {
		t.Fatalf("push %+v", m)
	}
}

// Spec: an ask in a conversation an agent started names that agent's host
// and conversation title.
func TestConvPushOriginTitle(t *testing.T) {
	home := codexTestHome(t)
	n, _ := newQueueNode(t, codexQueueConfig(t, home))
	inbox := newPushInbox(t)
	phone := pairConfirmDevice(t, n, capability.DefaultSet())
	pushTo(t, n, inbox, inbox.sub(phone.Device, "/p"))
	n.keepOrigin(hostDSH, "d1", "/w", &Origin{Host: hostCodex, ID: codexBusy})
	n.convPush(webpush.KindAsk, hostDSH, "d1", "")
	n.convPush(webpush.KindAsk, hostDSH, "d2", "")
	got := inbox.waitPushes(t, 2)
	sort.Slice(got, func(i, j int) bool { return got[i].msg.Conv < got[j].msg.Conv })
	if m := got[0].msg; m.Origin != hostCodex || m.OriginTitle != "title" {
		t.Fatalf("push %+v", m)
	}
	if m := got[1].msg; m.Origin != "" || m.OriginTitle != "" {
		t.Fatalf("a conversation no agent started: %+v", m)
	}
}

// Spec: a device that may not read the origin's host gets its host name
// and no title.
func TestPushAllOriginTitlePerDevice(t *testing.T) {
	n, _ := newQueueNode(t, testConfig(t))
	inbox := newPushInbox(t)
	all := pairConfirmDevice(t, n, capability.DefaultSet())
	dshOnly := pairConfirmDevice(t, n, capability.Set{capability.ConfirmRead: true, convReadAction[hostDSH]: true})
	pushTo(t, n, inbox, inbox.sub(all.Device, "/all"), inbox.sub(dshOnly.Device, "/dsh"))
	n.pushAll(webpush.Message{Type: webpush.KindAsk, ID: "conv:dsh:d1", Host: hostDSH, Conv: "d1", Origin: hostCodex, OriginTitle: "fix the build"})
	got := inbox.waitPushes(t, 2)
	for _, g := range got {
		want := "fix the build"
		if g.path == "/dsh" {
			want = ""
		}
		if g.msg.Origin != hostCodex || g.msg.OriginTitle != want {
			t.Errorf("%s: %+v", g.path, g.msg)
		}
	}
}
