package node

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/confirm"
	"github.com/Miks221/tether-public/internal/kiro"
	"github.com/Miks221/tether-public/internal/kiro/kirotest"
	"github.com/Miks221/tether-public/internal/mail"
)

// mailRig is a mailbox (the real one, over HTTP) and a node polling it,
// with a Kiro window that has kiroSess and seats kiro-mac (bound to it)
// and cursor-mac on machine mac.
type mailRig struct {
	t            *testing.T
	box          *mail.Store
	srv          *httptest.Server
	n            *Node
	logs         *syncBuffer
	win          *kirotest.Server
	keys         map[string]string
	markFail     atomic.Bool
	failHoldOnce atomic.Bool  // the next hold mark gets a 503
	marks        atomic.Int32 // calls to /mail/v1/mark
	mu           sync.Mutex
	prompts      []string
	cfg          config.Node
	token        string // mac's watch token
	boxPath      string // the mailbox's database
}

// noSecretsLogged: neither the watch token nor a participant key is in the
// node's log.
func (r *mailRig) noSecretsLogged() {
	r.t.Helper()
	logs := r.logs.String()
	if strings.Contains(logs, r.token) {
		r.t.Fatal("the watch token reached the node log")
	}
	for name, k := range r.keys {
		if strings.Contains(logs, k) {
			r.t.Fatalf("%s's key reached the node log", name)
		}
	}
}

// heldSeen is how many held messages of seat the node's last view lists.
func (r *mailRig) heldSeen(seat string) int {
	r.n.mail.mu.Lock()
	defer r.n.mail.mu.Unlock()
	if r.n.mail.view == nil {
		return 0
	}
	if sv := seatView(r.n.mail.view, seat); sv != nil {
		return len(sv.Held)
	}
	return 0
}

// ownerReq is the confirmation id the mailbox has a held message marked with.
func (r *mailRig) ownerReq(id string) string {
	r.t.Helper()
	v, err := r.box.Watch(context.Background(), "mac", "", 0)
	if err != nil {
		r.t.Fatal(err)
	}
	for _, sv := range v.Seats {
		for _, h := range sv.Held {
			if h.ID == id {
				return h.OwnerReq
			}
		}
	}
	return ""
}

// stopNode stops the rig's node; lose drops its mail-wake.json as well.
func (r *mailRig) stopNode(lose bool) {
	r.t.Helper()
	closeNode(r.t, r.n)
	if lose {
		if err := os.Remove(r.cfg.MailWakePath()); err != nil && !errors.Is(err, os.ErrNotExist) {
			r.t.Fatal(err)
		}
	}
}

// startNode starts a node on the rig's files (without the Kiro window).
func (r *mailRig) startNode() {
	r.t.Helper()
	n, err := New(r.cfg, Options{})
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { closeNode(r.t, n) })
	if err := n.Start(); err != nil {
		r.t.Fatal(err)
	}
	r.n = n
	kiroWait(r.t, "the new node polls the mailbox", func() bool { return r.status()["connection"] == "ok" })
}

func (r *mailRig) addParticipant(name, kind, host string) {
	r.t.Helper()
	key, _ := mail.NewKey(mail.KeyPrefix)
	if err := r.box.Add(mail.AddInput{Name: name, Kind: kind, Host: host, Intro: name, KeySHA256: mail.KeyHash(key)}); err != nil {
		r.t.Fatal(err)
	}
	r.keys[name] = key
}

func startMailRig(t *testing.T, edit ...func(*config.Node)) *mailRig {
	t.Helper()
	dir := t.TempDir()
	lim := config.DefaultMailbox().Limits
	boxPath := filepath.Join(dir, "box", "mail.db")
	box, err := mail.Open(config.MailboxStore{Path: boxPath, Backups: 3, MaxBytes: 64 << 20}, lim, mail.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { box.Close() })
	r := &mailRig{t: t, box: box, keys: map[string]string{}, boxPath: boxPath}
	entry := mail.NewEntry(box, "test", nil)
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/mail/v1/mark" {
			r.marks.Add(1)
			if r.markFail.Load() {
				http.Error(w, "down", http.StatusServiceUnavailable)
				return
			}
			body, _ := io.ReadAll(req.Body)
			req.Body = io.NopCloser(bytes.NewReader(body))
			if bytes.Contains(body, []byte(`"action":"hold"`)) && r.failHoldOnce.CompareAndSwap(true, false) {
				http.Error(w, "down", http.StatusServiceUnavailable)
				return
			}
		}
		entry.ServeHTTP(w, req)
	}))
	t.Cleanup(r.srv.Close)
	r.addParticipant("grok", mail.KindCloud, "")
	r.addParticipant("kiro-mac", mail.KindSeat, "kiro")
	r.addParticipant("cursor-mac", mail.KindSeat, "cursor")
	r.addParticipant("kiro-omen", mail.KindSeat, "kiro")
	token, _ := mail.NewKey(mail.WatchPrefix)
	if err := box.WatchAdd("mac", mail.KeyHash(token), []string{"kiro-mac", "cursor-mac"}); err != nil {
		t.Fatal(err)
	}
	r.token = token
	other, _ := mail.NewKey(mail.WatchPrefix)
	box.WatchAdd("omen", mail.KeyHash(other), []string{"kiro-omen"})
	for _, g := range [][2]string{{"grok", "kiro-mac"}, {"kiro-mac", "grok"}, {"cursor-mac", "kiro-mac"}, {"kiro-omen", "kiro-mac"}, {"kiro-omen", "cursor-mac"}, {"kiro-mac", "kiro-omen"}} {
		box.Grant(g[0], g[1], false)
	}
	ws := t.TempDir()
	home := kiroTestHome(t, ws)
	r.n, r.logs = startBridgeNodeLogs(t, append([]func(*config.Node){func(c *config.Node) {
		c.Kiro.Home = home
		c.Kiro.Executable = filepath.Join(home, "no-kiro")
		if err := os.MkdirAll(c.MailDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(c.KiroBridgeKeyPath(), []byte(bridgeKeyHex+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		os.WriteFile(c.MailWatchTokenPath(), []byte(token+"\n"), 0o600)
		seats := mail.Seats{Seats: []mail.Seat{
			{Name: "kiro-mac", Host: "kiro", KeyFile: filepath.Join(c.MailDir(), "kiro-mac.key"), Conversation: kiroSess},
			{Name: "cursor-mac", Host: "cursor", KeyFile: filepath.Join(c.MailDir(), "cursor-mac.key")},
		}}
		if err := seats.Save(c.MailSeatsPath()); err != nil {
			t.Fatal(err)
		}
		c.Mail.URL = r.srv.URL
	}}, edit...)...)
	r.cfg = r.n.cfg
	r.win = kirotest.Start(t, kiroToken)
	r.win.Prompt = func(_, text string, _ <-chan struct{}) string {
		r.mu.Lock()
		r.prompts = append(r.prompts, text)
		r.mu.Unlock()
		return "end_turn"
	}
	dialKiroBridge(t, r.n, []string{ws}, r.win.Endpoint(1, ws))
	kiroWait(t, "the window connected", func() bool { return kiroConnected(r.n) == 1 })
	r.win.Notify("_kiro/sessions/changed", map[string]any{"upserted": []map[string]any{{"sessionId": kiroSess, "status": "idle"}}, "deleted": []string{}})
	kiroWait(t, "the node polls the mailbox", func() bool { return r.status()["connection"] == "ok" })
	return r
}

func (r *mailRig) wakes() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.prompts...)
}

func (r *mailRig) status() map[string]any {
	res, err := r.n.Do(context.Background(), Caller{}, actionMailStatus, nil)
	if err != nil {
		r.t.Fatal(err)
	}
	raw, _ := json.Marshal(res)
	var m map[string]any
	json.Unmarshal(raw, &m)
	return m
}

func (r *mailRig) send(from string, in mail.SendInput) mail.SendResult {
	r.t.Helper()
	if in.Body == "" {
		in.Body = "正文"
	}
	res, err := r.box.Send(from, in)
	if err != nil {
		r.t.Fatalf("send: %v", err)
	}
	return res
}

func (r *mailRig) mailRequests() []confirm.Request {
	var out []confirm.Request
	for _, q := range r.n.cf.store.List() {
		if q.Source == sourceMail {
			out = append(out, q)
		}
	}
	return out
}

func (r *mailRig) pendingRequest(t *testing.T) confirm.Request {
	t.Helper()
	var got confirm.Request
	kiroWait(t, "a tether-mail confirmation", func() bool {
		for _, q := range r.mailRequests() {
			if q.State == confirm.Pending {
				got = q
				return true
			}
		}
		return false
	})
	return got
}

func (r *mailRig) record(id string) mail.Record {
	r.t.Helper()
	rec, err := r.box.Show(id)
	if err != nil {
		r.t.Fatal(err)
	}
	return rec
}

func (r *mailRig) phone() Caller {
	return pairStored(r.t, r.n, "pwa", capability.KeyNonExportable, answerAndRead())
}

func (r *mailRig) answer(c Caller, id, choice string) {
	r.t.Helper()
	if _, err := r.n.Do(context.Background(), c, string(capability.ConfirmAnswer), json.RawMessage(`{"id":"`+id+`","result":"choose","choice":"`+choice+`"}`)); err != nil {
		r.t.Fatalf("answer %s: %v", choice, err)
	}
}

func TestMailPollStopsOn401(t *testing.T) {
	r := startMailRig(t)
	if err := r.box.WatchRemove("mac"); err != nil {
		t.Fatal(err)
	}
	r.send("cursor-mac", mail.SendInput{To: "kiro-mac"}) // the poll returns, the next is refused
	kiroWait(t, "the refused token is told", func() bool { return r.status()["connection"] == "token_refused" })
}

func TestMailWakeKiroIdleOnly(t *testing.T) {
	r := startMailRig(t)
	r.win.Notify("_kiro/sessions/changed", map[string]any{"upserted": []map[string]any{{"sessionId": kiroSess, "status": "in_progress"}}, "deleted": []string{}})
	kiroWait(t, "busy", func() bool { return kiro.Busy(r.n.kiro.status(kiroSess)) })
	r.send("cursor-mac", mail.SendInput{To: "kiro-mac", Subject: "构建好了"})
	time.Sleep(300 * time.Millisecond)
	if w := r.wakes(); len(w) != 0 {
		t.Fatalf("woken while generating: %q", w)
	}
	r.win.Notify("_kiro/sessions/changed", map[string]any{"upserted": []map[string]any{{"sessionId": kiroSess, "status": "idle"}}, "deleted": []string{}})
	kiroWait(t, "the wake", func() bool { return len(r.wakes()) == 1 })
	want := strings.NewReplacer("{seat}", "kiro-mac", "{n}", "1").Replace(mail.WakeTemplate)
	if got := r.wakes()[0]; got != want {
		t.Fatalf("wake text:\n%s", got)
	}
	time.Sleep(300 * time.Millisecond)
	r.n.mail.kick()
	time.Sleep(300 * time.Millisecond)
	if w := r.wakes(); len(w) != 1 {
		t.Fatalf("woken %d times", len(w))
	}
	if strings.Contains(r.logs.String(), "构建好了") {
		t.Fatal("a subject reached the node log")
	}
	r.noSecretsLogged()
}

func TestMailWakeCursorCodexNever(t *testing.T) {
	r := startMailRig(t)
	r.send("kiro-omen", mail.SendInput{To: "cursor-mac"})
	kiroWait(t, "the count", func() bool {
		seats, _ := r.status()["seats"].([]any)
		for _, s := range seats {
			if sm := s.(map[string]any); sm["seat"] == "cursor-mac" && sm["pending"] == float64(1) {
				return true
			}
		}
		return false
	})
	if w := r.wakes(); len(w) != 0 {
		t.Fatalf("a Cursor seat was woken through Kiro: %q", w)
	}
}

func TestMailWakeSkipsWaiting(t *testing.T) {
	r := startMailRig(t)
	ask := r.send("kiro-mac", mail.SendInput{To: "kiro-omen"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got := make(chan []mail.Delivered, 1)
	go func() {
		out, _ := r.box.Thread(ctx, "kiro-mac", mail.KeyHash(r.keys["kiro-mac"]), ask.Thread, ask.ID, 20, 30*time.Second)
		got <- out
	}()
	time.Sleep(100 * time.Millisecond)
	r.box.Inbox(context.Background(), "kiro-omen", "", 20, 0)
	r.send("kiro-omen", mail.SendInput{ReplyTo: ask.ID})
	<-got // taken by the waiting thread call
	time.Sleep(400 * time.Millisecond)
	if w := r.wakes(); len(w) != 0 {
		t.Fatalf("woken for mail someone waited for: %q", w)
	}
	// mail in another thread wakes as usual
	r.send("cursor-mac", mail.SendInput{To: "kiro-mac"})
	kiroWait(t, "the wake for the other thread", func() bool { return len(r.wakes()) == 1 })
}

func TestMailWakeAfterAutoContinue(t *testing.T) {
	r := startMailRig(t)
	r.n.kiro.mu.Lock()
	r.n.kiro.autoPending[kiroSess] = 1
	r.n.kiro.mu.Unlock()
	r.send("cursor-mac", mail.SendInput{To: "kiro-mac"})
	time.Sleep(400 * time.Millisecond)
	if w := r.wakes(); len(w) != 0 {
		t.Fatalf("woken while an automatic 继续 was decided: %q", w)
	}
	r.n.kiroAutoEnded(kiroSess) // the check is over: the hook asks the mail wake to look again
	kiroWait(t, "the wake after the check", func() bool { return len(r.wakes()) == 1 })
}

func TestMailConfirmNoQualifiedDevice(t *testing.T) {
	r := startMailRig(t)
	pairStored(t, r.n, "cli", capability.KeyExportable, answerAndRead())
	r.send("grok", mail.SendInput{To: "kiro-mac"})
	kiroWait(t, "the warning", func() bool {
		ws, _ := r.status()["warnings"].([]any)
		for _, w := range ws {
			if w == "no_qualified_device" {
				return true
			}
		}
		return false
	})
	if len(r.mailRequests()) != 0 || len(r.wakes()) != 0 {
		t.Fatal("asked or woken without a device to answer")
	}
}

func TestMailConfirmApproveReleasesAndWakes(t *testing.T) {
	r := startMailRig(t)
	phone := r.phone()
	m := r.send("grok", mail.SendInput{To: "kiro-mac", Subject: "云端主题"})
	q := r.pendingRequest(t)
	if q.Title != "kiro-mac" || !strings.Contains(q.Body, "云端主题") || !strings.Contains(q.Body, "对方自填") || !strings.HasPrefix(q.ID, r.n.mail.prefix) {
		t.Fatalf("the request: %+v", q)
	}
	if rec := r.record(m.ID); rec.OwnerHold != 1 {
		t.Fatalf("not marked as waiting on the owner: %+v", rec)
	}
	if len(r.wakes()) != 0 {
		t.Fatal("woken before the owner answered")
	}
	r.answer(phone, q.ID, mailChoiceWake)
	kiroWait(t, "released", func() bool { return !r.record(m.ID).Held })
	if rec := r.record(m.ID); rec.ReleasedVia != "confirm" {
		t.Fatalf("released via %q", rec.ReleasedVia)
	}
	kiroWait(t, "the wake", func() bool { return len(r.wakes()) == 1 })
	if strings.Contains(r.logs.String(), "云端主题") {
		t.Fatal("the subject reached the node log")
	}
	r.noSecretsLogged()
}

func TestMailConfirmScopeFixed(t *testing.T) {
	r := startMailRig(t)
	phone := r.phone()
	first := r.send("grok", mail.SendInput{To: "kiro-mac"})
	q := r.pendingRequest(t)
	second := r.send("grok", mail.SendInput{To: "kiro-mac"})
	time.Sleep(300 * time.Millisecond)
	r.answer(phone, q.ID, mailChoiceWake)
	kiroWait(t, "the first released", func() bool { return !r.record(first.ID).Held })
	if !r.record(second.ID).Held {
		t.Fatal("mail that came while the request was open was released by it")
	}
	kiroWait(t, "a second request for the second", func() bool {
		for _, x := range r.mailRequests() {
			if x.State == confirm.Pending && x.ID != q.ID {
				return true
			}
		}
		return false
	})
}

func TestMailConfirmHoldMarksOwnerHold(t *testing.T) {
	r := startMailRig(t)
	phone := r.phone()
	ask := r.send("kiro-mac", mail.SendInput{To: "grok"})
	r.box.Inbox(context.Background(), "grok", "", 20, 0)
	reply := r.send("grok", mail.SendInput{ReplyTo: ask.ID})
	q := r.pendingRequest(t)
	r.answer(phone, q.ID, mailChoiceHold)
	kiroWait(t, "held by the owner", func() bool { return r.record(reply.ID).OwnerHold == 2 })
	out, _ := r.box.Thread(context.Background(), "kiro-mac", "", ask.Thread, "", 20, 0)
	for _, d := range out {
		if d.ID == reply.ID {
			t.Fatal("the reply went out through the exception after the owner held it")
		}
	}
	time.Sleep(300 * time.Millisecond)
	if n := len(r.mailRequests()); n != 1 || len(r.wakes()) != 0 {
		t.Fatalf("asked again (%d) or woken", n)
	}
}

func TestMailConfirmSkipsWaiting(t *testing.T) {
	r := startMailRig(t)
	r.phone()
	ask := r.send("kiro-mac", mail.SendInput{To: "grok"})
	r.box.Inbox(context.Background(), "grok", "", 20, 0)
	got := make(chan []mail.Delivered, 1)
	go func() {
		out, _ := r.box.Thread(context.Background(), "kiro-mac", mail.KeyHash(r.keys["kiro-mac"]), ask.Thread, ask.ID, 20, 30*time.Second)
		got <- out
	}()
	time.Sleep(100 * time.Millisecond)
	reply := r.send("grok", mail.SendInput{ReplyTo: ask.ID})
	if out := <-got; len(out) != 1 || out[0].ID != reply.ID {
		t.Fatalf("the waiting thread call: %+v", out)
	}
	time.Sleep(400 * time.Millisecond)
	if n := len(r.mailRequests()); n != 0 {
		t.Fatalf("asked about a reply someone waited for: %d", n)
	}
}

func TestMailConfirmAwaitFailureNoSubmit(t *testing.T) {
	r := startMailRig(t)
	r.phone()
	r.markFail.Store(true)
	m := r.send("grok", mail.SendInput{To: "kiro-mac"})
	kiroWait(t, "a failed mark and a wait after it", func() bool {
		r.n.mail.mu.Lock()
		defer r.n.mail.mu.Unlock()
		b := r.n.mail.st.Backoff["kiro-mac"]
		return b.Tries == 1 && b.Until > time.Now().UnixMilli()
	})
	if n := len(r.mailRequests()); n != 0 {
		t.Fatalf("submitted without the mark: %d", n)
	}
	if st := r.status(); !strings.Contains(asJSON(t, st["seats"]), "confirm_wait") {
		t.Fatalf("the status does not tell the wait: %v", st["seats"])
	}
	r.markFail.Store(false)
	r.n.mail.mu.Lock()
	for i := range r.n.mail.st.Queue {
		r.n.mail.st.Queue[i].Next = 0 // send the retired id's clear now
	}
	r.n.mail.st.Backoff = map[string]submitWait{} // and the wait is over
	r.n.mail.mu.Unlock()
	r.n.mail.kick()
	q := r.pendingRequest(t)
	if rec := r.record(m.ID); rec.OwnerHold != 1 {
		t.Fatalf("the mark: %+v", rec)
	}
	_ = q
}

func TestMailConfirmWithdrawnWhenAllGone(t *testing.T) {
	r := startMailRig(t)
	r.phone()
	m := r.send("grok", mail.SendInput{To: "kiro-mac"})
	q := r.pendingRequest(t)
	// as if the node had stopped right after submitting, before writing that down
	r.n.mail.mu.Lock()
	r.n.mail.st.Requests[q.ID].Submitted = false
	r.n.mail.mu.Unlock()
	if res, _ := r.box.AdminRelease([]string{m.ID}); res[m.ID] != mail.MarkReleased {
		t.Fatalf("admin release: %v", res)
	}
	kiroWait(t, "the request withdrawn", func() bool {
		x, err := r.n.cf.store.Get(q.ID)
		return err == nil && x.State == confirm.Withdrawn
	})
}

func TestMailConfirmNoThreadGrantAcrossThreads(t *testing.T) {
	r := startMailRig(t)
	r.phone()
	r.n.mail.mu.Lock()
	r.n.mail.st.PauseUntil = time.Now().Add(time.Hour).UnixMilli() // let both arrive first
	r.n.mail.mu.Unlock()
	r.send("grok", mail.SendInput{To: "kiro-mac"})
	r.send("grok", mail.SendInput{To: "kiro-mac"})
	kiroWait(t, "the node sees both", func() bool { return r.heldSeen("kiro-mac") == 2 })
	r.n.mail.mu.Lock()
	r.n.mail.st.PauseUntil = 0
	r.n.mail.mu.Unlock()
	r.n.mail.kick()
	q := r.pendingRequest(t)
	for _, c := range q.Choices {
		if c.ID == mailChoiceThread {
			t.Fatalf("a thread grant offered across threads: %+v", q.Choices)
		}
	}
	if len(q.Choices) != 3 {
		t.Fatalf("choices: %+v", q.Choices)
	}
}

func TestMailConfirmPauseCancelsGrants(t *testing.T) {
	r := startMailRig(t)
	phone := r.phone()
	ask := r.send("kiro-mac", mail.SendInput{To: "grok"})
	r.box.Inbox(context.Background(), "grok", "", 20, 0)
	r.box.Thread(context.Background(), "grok", "", ask.Thread, "", 20, 0)
	first := r.send("grok", mail.SendInput{ReplyTo: ask.ID})
	q := r.pendingRequest(t)
	if !strings.Contains(asJSON(t, q.Choices), mailChoiceThread) {
		t.Fatalf("no thread grant offered for one thread: %+v", q.Choices)
	}
	r.answer(phone, q.ID, mailChoiceThread)
	kiroWait(t, "released", func() bool { return !r.record(first.ID).Held })
	// within the hour, more in the same thread is released without asking
	second := r.send("grok", mail.SendInput{ReplyTo: ask.ID})
	kiroWait(t, "released by the grant", func() bool { return !r.record(second.ID).Held })
	// another confirmation answered with a pause ends the grant
	other := r.send("grok", mail.SendInput{To: "kiro-mac"})
	var q2 confirm.Request
	kiroWait(t, "the second request", func() bool {
		for _, x := range r.mailRequests() {
			if x.State == confirm.Pending && x.ID != q.ID {
				q2 = x
				return true
			}
		}
		return false
	})
	r.answer(phone, q2.ID, mailChoicePause)
	kiroWait(t, "held by the owner", func() bool { return r.record(other.ID).OwnerHold == 2 })
	third := r.send("grok", mail.SendInput{ReplyTo: ask.ID})
	time.Sleep(500 * time.Millisecond)
	if !r.record(third.ID).Held {
		t.Fatal("the grant outlived the pause")
	}
	if st := r.status(); st["paused_until"] == nil {
		t.Fatalf("status: %v", st)
	}
}

func TestMailConfirmReplayAfterRestart(t *testing.T) {
	r := startMailRig(t)
	phone := r.phone()
	m := r.send("grok", mail.SendInput{To: "kiro-mac"})
	q := r.pendingRequest(t)
	r.markFail.Store(true)
	r.answer(phone, q.ID, mailChoiceHold)
	time.Sleep(300 * time.Millisecond)
	if rec := r.record(m.ID); rec.OwnerHold != 1 {
		t.Fatalf("before the hold reached the mailbox: %+v", rec)
	}
	// a new node with the same files, after the first stopped
	cfg := r.n.cfg
	closeNode(t, r.n)
	r.markFail.Store(false)
	n2, err := New(cfg, Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeNode(t, n2) })
	if err := n2.Start(); err != nil {
		t.Fatal(err)
	}
	n2.mail.mu.Lock()
	for i := range n2.mail.st.Queue {
		n2.mail.st.Queue[i].Next = 0
	}
	n2.mail.mu.Unlock()
	n2.mail.kick()
	kiroWait(t, "the hold sent after the restart", func() bool { return r.record(m.ID).OwnerHold == 2 })
}

func TestMailLeavesOtherNodesMarks(t *testing.T) {
	r := startMailRig(t)
	r.phone()
	r.n.mail.mu.Lock()
	r.n.mail.st.PauseUntil = time.Now().Add(time.Hour).UnixMilli()
	r.n.mail.mu.Unlock()
	m := r.send("grok", mail.SendInput{To: "kiro-mac"})
	if res, _ := r.box.Mark(context.Background(), "mac", mail.ActionAwait, "mail.OTHERNODE.1", []string{m.ID}); res[m.ID] != mail.MarkMarked {
		t.Fatalf("mark: %v", res)
	}
	r.n.mail.mu.Lock()
	r.n.mail.st.PauseUntil = 0
	r.n.mail.mu.Unlock()
	r.n.mail.kick()
	time.Sleep(500 * time.Millisecond)
	if rec := r.record(m.ID); rec.OwnerHold != 1 {
		t.Fatalf("another node's mark was touched: %+v", rec)
	}
	if n := len(r.mailRequests()); n != 0 {
		t.Fatalf("asked about mail another node asks about: %d", n)
	}
}

// TestMailConfirmRecoverLostState: without mail-wake.json the node takes
// back what the mailbox shows marked with its own ids: a mark its store
// does not know is retired and the mail asked about again, a request still
// waiting is adopted, and one answered meanwhile is carried out (without
// making a thread grant from it).
func TestMailConfirmRecoverLostState(t *testing.T) {
	r := startMailRig(t)
	phone := r.phone()
	r.n.mail.mu.Lock()
	r.n.mail.st.PauseUntil = time.Now().Add(time.Hour).UnixMilli()
	r.n.mail.mu.Unlock()
	lost := r.send("grok", mail.SendInput{To: "kiro-mac"})
	unknown := r.n.mail.prefix + "00000000deadbeef"
	if res, _ := r.box.Mark(context.Background(), "mac", mail.ActionAwait, unknown, []string{lost.ID}); res[lost.ID] != mail.MarkMarked {
		t.Fatalf("mark: %v", res)
	}
	// the node retires the unknown mark (while paused too) before it asks
	kiroWait(t, "the unknown mark cleared", func() bool { return r.ownerReq(lost.ID) == "" })
	kiroWait(t, "the node sees it unmarked", func() bool {
		r.n.mail.mu.Lock()
		defer r.n.mail.mu.Unlock()
		sv := seatView(r.n.mail.view, "kiro-mac")
		return sv != nil && len(sv.Held) == 1 && sv.Held[0].OwnerReq == ""
	})
	r.n.mail.mu.Lock()
	r.n.mail.st.PauseUntil = 0
	r.n.mail.mu.Unlock()
	r.n.mail.kick()
	q1 := r.pendingRequest(t)
	if q1.ID == unknown || r.ownerReq(lost.ID) != q1.ID {
		t.Fatalf("the unknown mark: request %s, mark %s", q1.ID, r.ownerReq(lost.ID))
	}

	// the state is lost while q1 waits: q1 is adopted, not asked again
	r.stopNode(true)
	r.startNode()
	kiroWait(t, "q1 adopted", func() bool {
		r.n.mail.mu.Lock()
		defer r.n.mail.mu.Unlock()
		q := r.n.mail.st.Requests[q1.ID]
		return q != nil && q.Submitted && len(q.Items) == 1 && q.Items[0].ID == lost.ID
	})
	if n := len(r.mailRequests()); n != 1 {
		t.Fatalf("requests after the adoption: %d", n)
	}
	r.answer(phone, q1.ID, mailChoiceWake)
	kiroWait(t, "released after the adoption", func() bool { return !r.record(lost.ID).Held })

	// answered, then the state is lost before the release reached the
	// mailbox: carried out after the restart, and no thread grant
	ask := r.send("kiro-mac", mail.SendInput{To: "grok"})
	r.box.Inbox(context.Background(), "grok", "", 20, 0)
	reply := r.send("grok", mail.SendInput{ReplyTo: ask.ID})
	q2 := r.pendingRequest(t)
	if !strings.Contains(asJSON(t, q2.Choices), mailChoiceThread) {
		t.Fatalf("no thread grant offered: %+v", q2.Choices)
	}
	r.markFail.Store(true)
	r.answer(phone, q2.ID, mailChoiceThread)
	time.Sleep(300 * time.Millisecond)
	if !r.record(reply.ID).Held {
		t.Fatal("released while the marks fail")
	}
	r.stopNode(true)
	r.markFail.Store(false)
	r.startNode()
	kiroWait(t, "carried out after the restart", func() bool { return !r.record(reply.ID).Held })
	if rec := r.record(reply.ID); rec.ReleasedVia != "confirm" {
		t.Fatalf("released via %q", rec.ReleasedVia)
	}
	r.n.mail.mu.Lock()
	grants := len(r.n.mail.st.Grants)
	r.n.mail.mu.Unlock()
	if grants != 0 {
		t.Fatalf("a thread grant made from an answer carried out after the restart: %d", grants)
	}
}

// TestMailThreadGrantRules: a thread grant lasts until the answer's time
// plus an hour; holding mail in its thread ends it; an answer carried out
// after a restart makes none; a pause on this computer ends every grant
// and none is made while it lasts.
func TestMailThreadGrantRules(t *testing.T) {
	r := startMailRig(t)
	m := r.n.mail
	settled := time.Now().UnixMilli()
	answer := func(choice string) confirm.Request {
		return confirm.Request{State: confirm.Chosen, Settled: settled, Answer: &confirm.Answer{Result: "choose", Choice: choice}}
	}
	item := mailItem{ID: "m_00000000000000000000000001", Thread: "m_00000000000000000000000001", From: "grok"}
	apply := func(id string, it mailItem, choice string, recovered bool) []mailGrant {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.st.Requests[id] = &mailReq{Seat: "kiro-mac", Items: []mailItem{it}, Submitted: true}
		m.applyLocked(id, answer(choice), recovered)
		return append([]mailGrant(nil), m.st.Grants...)
	}
	if g := apply("mail.t.1", item, mailChoiceThread, false); len(g) != 1 || g[0].Until != settled+time.Hour.Milliseconds() || g[0].Thread != item.Thread || g[0].From != "grok" {
		t.Fatalf("the grant: %+v", g)
	}
	other := mailItem{ID: "m_00000000000000000000000002", Thread: item.Thread, From: "muse"}
	if g := apply("mail.t.2", other, mailChoiceHold, false); len(g) != 0 {
		t.Fatalf("holding mail in the thread left its grant: %+v", g)
	}
	if g := apply("mail.t.3", item, mailChoiceThread, true); len(g) != 0 {
		t.Fatalf("a grant made from an answer carried out after a restart: %+v", g)
	}
	if g := apply("mail.t.4", item, mailChoiceThread, false); len(g) != 1 {
		t.Fatalf("the grant: %+v", g)
	}
	if _, err := r.n.Do(context.Background(), Caller{}, actionMailPause, nil); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	left := len(m.st.Grants)
	m.mu.Unlock()
	if left != 0 {
		t.Fatalf("tether mail pause left %d grants", left)
	}
	if g := apply("mail.t.5", item, mailChoiceThread, false); len(g) != 0 {
		t.Fatalf("a grant made while paused: %+v", g)
	}
}

// hasWarning: tether mail status lists w.
func (r *mailRig) hasWarning(w string) bool {
	ws, _ := r.status()["warnings"].([]any)
	for _, x := range ws {
		if x == w {
			return true
		}
	}
	return false
}

// TestMailConfirmSubmitFailureBacksOff: a confirmation the store does not
// take is not tried again at once: its marks are cleared and the seat
// waits; mail whose confirmation was refused as invalid is not asked about
// again, and the status says so.
func TestMailConfirmSubmitFailureBacksOff(t *testing.T) {
	r := startMailRig(t)
	r.phone()
	var calls atomic.Int32
	r.n.mail.mu.Lock()
	r.n.mail.submit = func(confirm.Input) (confirm.Request, bool, error) {
		calls.Add(1)
		return confirm.Request{}, false, errors.New("the store cannot write")
	}
	r.n.mail.mu.Unlock()
	m := r.send("grok", mail.SendInput{To: "kiro-mac"})
	kiroWait(t, "a first try", func() bool { return calls.Load() == 1 })
	kiroWait(t, "its mark cleared", func() bool { return r.record(m.ID).OwnerHold == 0 })
	time.Sleep(time.Second)
	if n := calls.Load(); n != 1 {
		t.Fatalf("tried %d times without waiting", n)
	}
	r.n.mail.mu.Lock()
	r.n.mail.submit = func(confirm.Input) (confirm.Request, bool, error) {
		calls.Add(1)
		return confirm.Request{}, false, confirm.ErrInvalid
	}
	r.n.mail.st.Backoff = map[string]submitWait{} // the wait is over
	r.n.mail.mu.Unlock()
	r.n.mail.kick()
	kiroWait(t, "a second try", func() bool { return calls.Load() == 2 })
	kiroWait(t, "the warning", func() bool { return r.hasWarning("confirm_invalid") })
	r.n.mail.kick()
	time.Sleep(500 * time.Millisecond)
	if n := calls.Load(); n != 2 {
		t.Fatalf("asked again about mail refused as invalid: %d tries", n)
	}
}

// TestMailConfirmInputFits: a request for 20 messages from 20 senders with
// the longest names and subjects still fits the confirmation store.
func TestMailConfirmInputFits(t *testing.T) {
	n, _ := newTestNode(t)
	var items []mail.WatchItem
	for i := 0; i < 20; i++ {
		id := fmt.Sprintf("m_%026d", i)
		items = append(items, mail.WatchItem{ID: id, Thread: id, From: fmt.Sprintf("s%02d", i) + strings.Repeat("x", 29), Subject40: strings.Repeat("长", 40)})
	}
	in := mailConfirmInput("mail.t.0123456789abcdef", strings.Repeat("k", 32), items)
	if _, created, err := n.cf.store.Submit(in); err != nil || !created {
		t.Fatalf("submit: %v %v (summary %d bytes)", created, err, len(in.Summary))
	}
	if !strings.Contains(in.Summary, "等 20 个发信方") {
		t.Fatalf("summary: %s", in.Summary)
	}
}

// TestMailOutcomeNotResentOverOtherMarks: an outcome is not sent again for
// mail another node's confirmation marks now.
func TestMailOutcomeNotResentOverOtherMarks(t *testing.T) {
	r := startMailRig(t)
	r.phone()
	r.n.mail.mu.Lock()
	r.n.mail.st.PauseUntil = time.Now().Add(time.Hour).UnixMilli()
	r.n.mail.mu.Unlock()
	m := r.send("grok", mail.SendInput{To: "kiro-mac"})
	if res, _ := r.box.Mark(context.Background(), "mac", mail.ActionAwait, "mail.OTHERNODE.1", []string{m.ID}); res[m.ID] != mail.MarkMarked {
		t.Fatalf("mark: %v", res)
	}
	kiroWait(t, "the node sees the mark", func() bool {
		r.n.mail.mu.Lock()
		defer r.n.mail.mu.Unlock()
		sv := seatView(r.n.mail.view, "kiro-mac")
		return sv != nil && len(sv.Held) == 1 && sv.Held[0].OwnerReq == "mail.OTHERNODE.1"
	})
	r.n.mail.mu.Lock()
	r.n.mail.st.Decided[m.ID] = mailDecision{Outcome: "released", Req: r.n.mail.prefix + "0000000000000001", At: time.Now().UnixMilli()}
	r.n.mail.mu.Unlock()
	r.marks.Store(0)
	for i := 0; i < 5; i++ {
		r.n.mail.kick()
		time.Sleep(100 * time.Millisecond)
	}
	if n := r.marks.Load(); n != 0 {
		t.Fatalf("%d mark calls for mail another node marks", n)
	}
}

// TestMailStatusWarnsStoreFull: with 50 requests waiting no confirmation is
// made, and the status says why.
func TestMailStatusWarnsStoreFull(t *testing.T) {
	r := startMailRig(t)
	r.phone()
	for i := 0; i < confirm.MaxPending; i++ {
		if _, _, err := r.n.cf.store.Submit(confirm.Input{ID: fmt.Sprintf("test:%d", i), Source: "test", Title: "t",
			Choices: []confirm.Choice{{ID: "ok", Label: "好"}}}); err != nil {
			t.Fatal(err)
		}
	}
	r.send("grok", mail.SendInput{To: "kiro-mac"})
	kiroWait(t, "the warning", func() bool { return r.hasWarning("confirm_store_full") })
	if n := len(r.mailRequests()); n != 0 {
		t.Fatalf("%d tether-mail requests in a full store", n)
	}
}

// TestMailCloudWakeOff: with cloud_wake = "off" the node asks nothing and
// cloud mail wakes nobody, even once released on the mailbox's computer;
// mail from a seat still wakes.
func TestMailCloudWakeOff(t *testing.T) {
	r := startMailRig(t, func(c *config.Node) { c.Mail.CloudWake = "off" })
	r.phone()
	m := r.send("grok", mail.SendInput{To: "kiro-mac"})
	time.Sleep(300 * time.Millisecond)
	if n := len(r.mailRequests()); n != 0 {
		t.Fatalf("asked with cloud_wake off: %d", n)
	}
	if res, _ := r.box.AdminRelease([]string{m.ID}); res[m.ID] != mail.MarkReleased {
		t.Fatalf("admin release: %v", res)
	}
	kiroWait(t, "the node sees it can be taken", func() bool {
		r.n.mail.mu.Lock()
		defer r.n.mail.mu.Unlock()
		sv := seatView(r.n.mail.view, "kiro-mac")
		return sv != nil && len(sv.Pending) == 1
	})
	r.n.mail.kick()
	time.Sleep(300 * time.Millisecond)
	if w := r.wakes(); len(w) != 0 {
		t.Fatalf("cloud mail woke a seat: %q", w)
	}
	seatMsg := r.send("cursor-mac", mail.SendInput{To: "kiro-mac"})
	kiroWait(t, "the wake for mail from a seat", func() bool { return len(r.wakes()) == 1 })
	// the wake counts the seat's message only, and the cloud message took
	// part in no wake (read once the wake is booked: the prompt reaches the
	// window before the node writes it down)
	if want := strings.NewReplacer("{seat}", "kiro-mac", "{n}", "1").Replace(mail.WakeTemplate); r.wakes()[0] != want {
		t.Fatalf("the wake: %s", r.wakes()[0])
	}
	kiroWait(t, "the wake booked", func() bool {
		r.n.mail.mu.Lock()
		defer r.n.mail.mu.Unlock()
		return r.n.mail.st.Wakes["kiro-mac"] == 1
	})
	r.n.mail.mu.Lock()
	cloudWakes, seatWakes := r.n.mail.st.MsgWakes[m.ID], r.n.mail.st.MsgWakes[seatMsg.ID]
	r.n.mail.mu.Unlock()
	if cloudWakes != 0 || seatWakes != 1 {
		t.Fatalf("wakes counted: cloud message %d, seat message %d", cloudWakes, seatWakes)
	}
}

// TestMailDecidedOutcomeSurvivesRestore: after the mailbox came back from a
// backup with a stale mark of this node's on mail the owner already
// released, the stale mark is cleared and the release is sent again; the
// owner is not asked again.
func TestMailDecidedOutcomeSurvivesRestore(t *testing.T) {
	r := startMailRig(t)
	r.phone()
	r.n.mail.mu.Lock()
	r.n.mail.st.PauseUntil = time.Now().Add(time.Hour).UnixMilli() // nothing is asked meanwhile
	r.n.mail.mu.Unlock()
	m := r.send("grok", mail.SendInput{To: "kiro-mac"})
	decided := r.n.mail.prefix + "00000000000000a1"
	r.n.mail.mu.Lock()
	r.n.mail.st.Decided[m.ID] = mailDecision{Outcome: "released", Req: decided, At: time.Now().UnixMilli()}
	r.n.mail.mu.Unlock()
	stale := r.n.mail.prefix + "00000000000000a0" // the store no longer knows it
	if res, _ := r.box.Mark(context.Background(), "mac", mail.ActionAwait, stale, []string{m.ID}); res[m.ID] != mail.MarkMarked {
		t.Fatalf("mark: %v", res)
	}
	// from here the node may ask: it must carry out the decided outcome instead
	r.n.mail.mu.Lock()
	r.n.mail.st.PauseUntil = 0
	r.n.mail.mu.Unlock()
	r.n.mail.kick()
	kiroWait(t, "released again", func() bool { return !r.record(m.ID).Held })
	if rec := r.record(m.ID); rec.ReleasedVia != "confirm" {
		t.Fatalf("released via %q", rec.ReleasedVia)
	}
	r.n.mail.kick()
	time.Sleep(300 * time.Millisecond)
	if n := len(r.mailRequests()); n != 0 {
		t.Fatalf("the owner was asked again: %d", n)
	}
}

// TestMailHeldOutcomeOverStaleMark: after the mailbox came back from a
// backup, a reply the owner held carries a stale mark of this node's. The
// hold is sent at once, so the reply never stands unmarked and a seat
// waiting in its thread does not get it through the reply exception.
func TestMailHeldOutcomeOverStaleMark(t *testing.T) { heldOverStaleMark(t, false) }

// TestMailHeldOutcomeOverStaleMarkAfterFailure: the same, with the first
// hold unanswered: the clear of the stale mark waits behind it.
func TestMailHeldOutcomeOverStaleMarkAfterFailure(t *testing.T) { heldOverStaleMark(t, true) }

func heldOverStaleMark(t *testing.T, failFirst bool) {
	r := startMailRig(t)
	r.phone()
	r.n.mail.mu.Lock()
	r.n.mail.st.PauseUntil = time.Now().Add(time.Hour).UnixMilli() // no confirmation: only the outcome
	r.n.mail.mu.Unlock()
	ask := r.send("kiro-mac", mail.SendInput{To: "grok"})
	r.box.Inbox(context.Background(), "grok", "", 20, 0)
	reply := r.send("grok", mail.SendInput{ReplyTo: ask.ID})
	// the node takes no step until the scene is set: the stale mark, the
	// decided hold and a seat waiting in the thread
	r.n.mail.stepMu.Lock()
	stale := r.n.mail.prefix + "00000000000000b0"
	if res, _ := r.box.Mark(context.Background(), "mac", mail.ActionAwait, stale, []string{reply.ID}); res[reply.ID] != mail.MarkMarked {
		r.n.mail.stepMu.Unlock()
		t.Fatalf("mark: %v", res)
	}
	r.n.mail.mu.Lock()
	r.n.mail.st.Decided[reply.ID] = mailDecision{Outcome: "held", Req: r.n.mail.prefix + "00000000000000b1", At: time.Now().UnixMilli()}
	r.n.mail.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got := make(chan []mail.Delivered, 1)
	go func() {
		out, _ := r.box.Thread(ctx, "kiro-mac", mail.KeyHash(r.keys["kiro-mac"]), ask.Thread, ask.ID, 20, 30*time.Second)
		got <- out
	}()
	// the watch view cannot show this wait (it marks a held message as
	// waited for only when the exception would hand it over); the call
	// registers its wait before it first looks, well within this
	time.Sleep(300 * time.Millisecond)
	// the node's next step sees the stale mark (a poll that ended before the
	// mark is over by now; one ending later shows the mark too)
	v, err := r.box.Watch(context.Background(), "mac", "", 0)
	if err != nil {
		r.n.mail.stepMu.Unlock()
		t.Fatal(err)
	}
	r.n.mail.mu.Lock()
	r.n.mail.view = &v
	r.n.mail.mu.Unlock()
	r.failHoldOnce.Store(failFirst)
	r.n.mail.stepMu.Unlock()
	r.n.mail.kick()
	if failFirst {
		kiroWait(t, "the first hold unanswered", func() bool {
			r.n.mail.mu.Lock()
			defer r.n.mail.mu.Unlock()
			return slices.ContainsFunc(r.n.mail.st.Queue, func(op markOp) bool { return op.Action == mail.ActionHold && op.Tries == 1 })
		})
		r.n.mail.kick()
		time.Sleep(300 * time.Millisecond)
		if rec := r.record(reply.ID); rec.OwnerHold != 1 {
			t.Fatalf("the stale mark's clear overtook the hold: %+v", rec)
		}
		select {
		case out := <-got:
			t.Fatalf("the reply went out while the hold waited: %+v", out)
		default:
		}
		r.n.mail.mu.Lock()
		for i := range r.n.mail.st.Queue {
			r.n.mail.st.Queue[i].Next = 0 // the hold's wait is over
		}
		r.n.mail.mu.Unlock()
		r.n.mail.kick()
	}
	kiroWait(t, "held by the owner again", func() bool { return r.record(reply.ID).OwnerHold == 2 })
	cancel()
	if out := <-got; len(out) != 0 {
		t.Fatalf("the reply went out through the exception: %+v", out)
	}
	if rec := r.record(reply.ID); !rec.Held || rec.ReleasedVia != "" {
		t.Fatalf("the reply: %+v", rec)
	}
}

// TestMailMarksKeepOrderAcrossMessages: a mark waits behind any earlier
// mark of one of its messages, and passes that wait on: with A{x} waiting,
// B{x,y} waits, and so does C{y} behind B.
func TestMailMarksKeepOrderAcrossMessages(t *testing.T) {
	r := startMailRig(t)
	m := r.n.mail
	m.stepMu.Lock() // no step runs meanwhile: only these flushes
	defer m.stepMu.Unlock()
	x, y := "m_00000000000000000000000071", "m_00000000000000000000000072"
	later := time.Now().Add(time.Hour).UnixMilli()
	m.mu.Lock()
	m.st.Queue = []markOp{
		{Action: mail.ActionHold, Req: m.prefix + "a", IDs: []string{x}, Next: later, Tries: 1},
		{Action: mail.ActionRelease, Req: m.prefix + "b", IDs: []string{x, y}},
		{Action: mail.ActionClear, Req: m.prefix + "c", IDs: []string{y}},
	}
	m.mu.Unlock()
	r.marks.Store(0)
	m.flushQueue(context.Background())
	if n := r.marks.Load(); n != 0 {
		t.Fatalf("%d marks went out ahead of an earlier one for the same message", n)
	}
	m.mu.Lock()
	m.st.Queue[0].Next = 0 // A's wait is over
	m.mu.Unlock()
	m.flushQueue(context.Background())
	m.mu.Lock()
	left := len(m.st.Queue)
	m.mu.Unlock()
	if n := r.marks.Load(); n != 3 || left != 0 {
		t.Fatalf("after the wait: %d marks sent, %d queued", n, left)
	}
}

// TestMailHeldOutcomeOverRetiredMark: a reply the owner held shows up again
// marked by an id this node retired, whose clear is due now. The clear does
// not go for that reply (it would leave it unmarked before the hold lands):
// the hold is sent, and a seat waiting in the thread gets nothing.
func TestMailHeldOutcomeOverRetiredMark(t *testing.T) {
	r := startMailRig(t)
	r.phone()
	m := r.n.mail
	m.mu.Lock()
	m.st.PauseUntil = time.Now().Add(time.Hour).UnixMilli() // no confirmation: only the outcome
	m.mu.Unlock()
	ask := r.send("kiro-mac", mail.SendInput{To: "grok"})
	r.box.Inbox(context.Background(), "grok", "", 20, 0)
	reply := r.send("grok", mail.SendInput{ReplyTo: ask.ID})
	m.stepMu.Lock()
	retired := m.prefix + "00000000000000c0"
	if res, _ := r.box.Mark(context.Background(), "mac", mail.ActionAwait, retired, []string{reply.ID}); res[reply.ID] != mail.MarkMarked {
		m.stepMu.Unlock()
		t.Fatalf("mark: %v", res)
	}
	m.mu.Lock()
	m.st.Retired[retired] = []string{reply.ID}
	m.st.Queue = []markOp{{Action: mail.ActionClear, Req: retired, IDs: []string{reply.ID}, Tries: 1}} // its wait just ended
	m.st.Decided[reply.ID] = mailDecision{Outcome: "held", Req: m.prefix + "00000000000000c1", At: time.Now().UnixMilli()}
	m.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got := make(chan []mail.Delivered, 1)
	go func() {
		out, _ := r.box.Thread(ctx, "kiro-mac", mail.KeyHash(r.keys["kiro-mac"]), ask.Thread, ask.ID, 20, 30*time.Second)
		got <- out
	}()
	time.Sleep(300 * time.Millisecond) // the thread call registers its wait
	v, err := r.box.Watch(context.Background(), "mac", "", 0)
	if err != nil {
		m.stepMu.Unlock()
		t.Fatal(err)
	}
	m.mu.Lock()
	m.view = &v
	m.mu.Unlock()
	m.stepMu.Unlock()
	m.kick()
	kiroWait(t, "held by the owner again", func() bool { return r.record(reply.ID).OwnerHold == 2 })
	cancel()
	if out := <-got; len(out) != 0 {
		t.Fatalf("the reply went out through the exception: %+v", out)
	}
	kiroWait(t, "the retired id forgotten", func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		_, still := m.st.Retired[retired]
		return !still && len(m.st.Queue) == 0
	})
}

// unmarkInBox puts a held message back to unmarked in the mailbox's
// database, as a restore from a backup made before any mark would.
func (r *mailRig) unmarkInBox(id string) error {
	db, err := sql.Open("sqlite", r.boxPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.Exec(`UPDATE messages SET owner_hold = 0, owner_req = NULL WHERE id = ?`, id)
	return err
}

// TestMailHeldOutcomeOverWithdrawnMark: a reply the owner held shows up
// again marked by an id of this node's that it no longer tracks, and the
// confirmation store has that request, withdrawn. The node does not take
// the request over (carrying it out would turn the outcome into a clear):
// the hold is sent, the outcome stays held, and when the reply shows up
// unmarked once more the hold is sent again.
func TestMailHeldOutcomeOverWithdrawnMark(t *testing.T) {
	r := startMailRig(t)
	r.phone()
	m := r.n.mail
	m.mu.Lock()
	m.st.PauseUntil = time.Now().Add(time.Hour).UnixMilli() // no confirmation: only the outcome
	m.mu.Unlock()
	ask := r.send("kiro-mac", mail.SendInput{To: "grok"})
	r.box.Inbox(context.Background(), "grok", "", 20, 0)
	reply := r.send("grok", mail.SendInput{ReplyTo: ask.ID})
	// the node's next step sees the mailbox as it is now
	show := func() error {
		v, err := r.box.Watch(context.Background(), "mac", "", 0)
		if err != nil {
			return err
		}
		m.mu.Lock()
		m.view = &v
		m.mu.Unlock()
		return nil
	}
	m.stepMu.Lock()
	stale := m.prefix + "00000000000000d0"
	setUp := func() error {
		if _, _, err := r.n.cf.store.Submit(confirm.Input{ID: stale, Source: sourceMail, Title: "kiro-mac",
			Choices: []confirm.Choice{{ID: mailChoiceWake, Label: "放行"}}}); err != nil {
			return err
		}
		if _, err := r.n.cf.store.Withdraw(stale); err != nil {
			return err
		}
		if res, err := r.box.Mark(context.Background(), "mac", mail.ActionAwait, stale, []string{reply.ID}); err != nil || res[reply.ID] != mail.MarkMarked {
			return fmt.Errorf("mark: %v %v", res, err)
		}
		return show()
	}
	held := mailDecision{Outcome: "held", Req: m.prefix + "00000000000000d1", At: time.Now().UnixMilli()}
	m.mu.Lock()
	m.st.Decided[reply.ID] = held
	m.mu.Unlock()
	err := setUp()
	m.stepMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	m.kick()
	kiroWait(t, "held by the owner again", func() bool { return r.record(reply.ID).OwnerHold == 2 })
	m.mu.Lock()
	got, adopted := m.st.Decided[reply.ID], m.st.Requests[stale]
	m.mu.Unlock()
	if got.Outcome != "held" || got.Req != held.Req || adopted != nil {
		t.Fatalf("the withdrawn request was taken over: outcome %+v, tracked %v", got, adopted != nil)
	}
	// the mailbox comes back from a backup once more, the reply unmarked
	m.stepMu.Lock()
	err = r.unmarkInBox(reply.ID)
	if err == nil {
		if rec, _ := r.box.Show(reply.ID); rec.OwnerHold != 0 {
			err = fmt.Errorf("not unmarked: %+v", rec)
		}
	}
	if err == nil {
		err = show()
	}
	m.stepMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	m.kick()
	kiroWait(t, "held again after the second restore", func() bool { return r.record(reply.ID).OwnerHold == 2 })
	if rec := r.record(reply.ID); !rec.Held || rec.ReleasedVia != "" {
		t.Fatalf("the reply: %+v", rec)
	}
}
