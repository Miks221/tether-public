package node

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/codex"
	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/dsh"
	"github.com/Miks221/tether-public/internal/kiro"
	"github.com/Miks221/tether-public/internal/kiro/kirotest"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/queue"
)

const testSettle = 20 * time.Millisecond

// fastSweep makes the queue sweep of a node the test starts afterwards run
// every few milliseconds, so it tries every window a turn end leaves.
func fastSweep(t *testing.T) {
	t.Helper()
	was := hostSweepEvery
	hostSweepEvery = 3 * time.Millisecond
	t.Cleanup(func() { hostSweepEvery = was })
}

// sweepLoop sweeps a node that is not started every 2 ms until the
// returned function or the test's end stops it.
func sweepLoop(t *testing.T, n *Node) func() {
	t.Helper()
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case <-time.After(2 * time.Millisecond):
				n.hostSweep()
			}
		}
	}()
	var once sync.Once
	end := func() { once.Do(func() { close(stop); <-done }) }
	t.Cleanup(end)
	return end
}

// queueCodexIPC plays the Codex desktop app's router for queue deliveries;
// unlike fakeCodexIPC its turns can fail.
type queueCodexIPC struct {
	mu       sync.Mutex
	turns    []string // texts of the turns started, in order
	pictures []int    // how many pictures each of them carried
	settings []string // model/effort set before them
	startErr error    // StartTurn's failure while set
	setErr   error    // UpdateThreadSettings' failure while set
	// hold runs in StartTurn before the turn is recorded, without the
	// mutex. Nil does nothing. An error it returns is the turn's failure
	// and the turn is not recorded.
	hold func(context.Context) error
}

func (f *queueCodexIPC) Owner(context.Context, string) error { return nil }

func (f *queueCodexIPC) UpdateThreadSettings(_ context.Context, _, model, effort string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.setErr != nil {
		return f.setErr
	}
	f.settings = append(f.settings, model+"/"+effort)
	return nil
}

func (f *queueCodexIPC) ReadModelSettings(context.Context, string) (codex.ModelSettings, error) {
	return codex.ModelSettings{}, codex.ErrNoOwner
}

func (f *queueCodexIPC) StartTurn(ctx context.Context, _ codex.Thread, text string, images []string, _ time.Time) (string, error) {
	f.mu.Lock()
	hold, startErr := f.hold, f.startErr
	f.mu.Unlock()
	if hold != nil {
		if err := hold(ctx); err != nil {
			return "", err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if startErr != nil {
		return "", startErr
	}
	f.turns = append(f.turns, text)
	f.pictures = append(f.pictures, len(images))
	return fmt.Sprintf("turn-%d", len(f.turns)), nil
}

func (f *queueCodexIPC) ContinueTurn(context.Context, codex.Thread) (string, error) {
	return "", fmt.Errorf("not in queue tests")
}

func (f *queueCodexIPC) Interrupt(context.Context, string, string) error { return nil }
func (f *queueCodexIPC) Close() error                                    { return nil }

func (f *queueCodexIPC) started() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.turns)
}

func (f *queueCodexIPC) set(fn func(*queueCodexIPC)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func useFakeCodexIPC(t *testing.T) *queueCodexIPC {
	t.Helper()
	f := &queueCodexIPC{}
	restoreDial, restoreOpen := dialCodexIPC, codex.OpenThread
	dialCodexIPC = func(context.Context, codex.Paths) (codexIPC, error) { return f, nil }
	codex.OpenThread = func(string) error { t.Error("a Codex deep link was opened"); return nil }
	t.Cleanup(func() { dialCodexIPC, codex.OpenThread = restoreDial, restoreOpen })
	return f
}

func codexQueueConfig(t *testing.T, home string) config.Node {
	t.Helper()
	cfg := testConfig(t)
	cfg.Codex.Home = home
	cfg.Codex.Executable = filepath.Join(t.TempDir(), "no-codex")
	return cfg
}

// newQueueNode builds a node that is not started (no sweep, no Codex poll:
// the test runs them).
func newQueueNode(t *testing.T, cfg config.Node) (*Node, *syncBuffer) {
	t.Helper()
	logs := &syncBuffer{}
	n, err := New(cfg, Options{Version: "test", Logger: slog.New(slog.NewJSONHandler(logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	n.hq.settle = testSettle
	t.Cleanup(n.Close)
	return n, logs
}

// codexAppend adds lines to a test conversation's rollout and moves its
// thread's update time, as Codex does.
func codexAppend(t *testing.T, home, file, id string, lines ...string) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(home, "sessions", file), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range lines {
		if _, err := f.WriteString(l + "\n"); err != nil {
			t.Fatal(err)
		}
	}
	f.Close()
	pool, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(home, "state_5.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	for try := 0; ; try++ { // the node's reads take the test file's lock for a moment
		_, err := pool.Exec(`UPDATE threads SET updated_at_ms = updated_at_ms + 1000 WHERE id = ?`, id)
		if err == nil {
			return
		}
		if try == 200 || !strings.Contains(err.Error(), "SQLITE_BUSY") {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// queueEvents collects the queue outcomes (conversation.event type queue)
// for conv.
type queueEvents struct {
	mu  sync.Mutex
	got []map[string]any
}

func watchQueue(t *testing.T, n *Node, conv string) *queueEvents {
	t.Helper()
	sub := n.Hub.Subscribe(256)
	sub.Watch(conv, true)
	q := &queueEvents{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ev := range sub.Events() {
			var d map[string]any
			if ev.Type != protocol.EventConversation || ev.Conversation != conv || json.Unmarshal(ev.Data, &d) != nil || d["type"] != "queue" {
				continue
			}
			q.mu.Lock()
			q.got = append(q.got, d)
			q.mu.Unlock()
		}
	}()
	t.Cleanup(func() { sub.Close(); <-done })
	return q
}

// has reports whether an event with these fields came.
func (q *queueEvents) has(fields map[string]string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, d := range q.got {
		ok := true
		for k, v := range fields {
			if d[k] != v {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

func (q *queueEvents) count() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.got)
}

func texts(items []queue.Item) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.Text)
	}
	return out
}

// wantQueued checks a queued reply at position; 0 takes any position (a
// sweep may have sent the head between the send's release and its queueing).
func wantQueued(t *testing.T, res json.RawMessage, err error, position int) string {
	t.Helper()
	var r struct {
		Queued   bool   `json:"queued"`
		ItemID   string `json:"item_id"`
		Position int    `json:"position"`
	}
	if err != nil || json.Unmarshal(res, &r) != nil || !r.Queued || position != 0 && r.Position != position || !strings.HasPrefix(r.ItemID, "q_") {
		t.Fatalf("want queued at %d, got %s %v", position, res, err)
	}
	return r.ItemID
}

func TestCodexQueueReleasesOneItemPerTurnEnd(t *testing.T) {
	home := codexTestHome(t)
	f := useFakeCodexIPC(t)
	n, logs := newQueueNode(t, codexQueueConfig(t, home))
	busyEvents, idleEvents := watchQueue(t, n, codexBusy), watchQueue(t, n, codexIdle)
	ctx := context.Background()
	n.codexTick(ctx)

	// busy: queued with its position, nothing sent
	res, err := doCodex(t, n, "codex.conversation.send", map[string]any{"id": codexBusy, "text": "first-secret", "model": "gpt-6-astra", "effort": "high"})
	first := wantQueued(t, res, err, 1)
	res, err = doCodex(t, n, "codex.conversation.send", map[string]any{"id": codexBusy, "text": "second-secret"})
	wantQueued(t, res, err, 2)
	if items := n.Queue.List(codexBusy); len(items) != 2 || items[0].Host != hostCodex || items[0].Model != "gpt-6-astra" || items[0].Effort != "high" {
		t.Fatalf("queue %+v", items)
	}

	// idle, but others already wait: queued behind them, and the head goes
	if _, _, err := n.Queue.EnqueueFor(hostCodex, codexIdle, "older-message", "local", "", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	res, err = doCodex(t, n, "codex.conversation.send", map[string]any{"id": codexIdle, "text": "newer-message"})
	wantQueued(t, res, err, 2)
	waitFor(t, 2*time.Second, func() bool { return slices.Equal(f.started(), []string{"older-message"}) })
	if got := texts(n.Queue.List(codexIdle)); !slices.Equal(got, []string{"newer-message"}) {
		t.Fatalf("idle queue %v", got)
	}
	waitFor(t, time.Second, func() bool { return idleEvents.has(map[string]string{"action": "sent", "via": "codex-ipc"}) })
	sweepLoop(t, n) // from here on sweeps try every window

	// the turn ends: exactly one goes, with its model and effort
	codexAppend(t, home, "busy.jsonl", codexBusy, codexEvent("task_complete", `,"turn_id":"t9"`))
	n.codexTick(ctx)
	waitFor(t, 2*time.Second, func() bool { return len(f.started()) == 2 })
	var settings []string
	f.set(func(f *queueCodexIPC) { settings = slices.Clone(f.settings) })
	if got := f.started(); got[1] != "first-secret" || !slices.Equal(settings, []string{"gpt-6-astra/high"}) {
		t.Fatalf("started %v settings %v", got, settings)
	}
	waitFor(t, time.Second, func() bool {
		return busyEvents.has(map[string]string{"action": "sent", "item_id": first, "via": "codex-ipc"})
	})
	time.Sleep(10 * testSettle)
	n.codexTick(ctx)
	if got := texts(n.Queue.List(codexBusy)); len(f.started()) != 2 || !slices.Equal(got, []string{"second-secret"}) {
		t.Fatalf("after one turn end: started %v queue %v", f.started(), got)
	}

	// the delivered turn runs and ends: the next goes
	codexAppend(t, home, "busy.jsonl", codexBusy, codexEvent("task_started", `,"turn_id":"t10"`))
	n.codexTick(ctx)
	time.Sleep(5 * testSettle)
	if len(f.started()) != 2 {
		t.Fatalf("sent while the turn ran: %v", f.started())
	}
	codexAppend(t, home, "busy.jsonl", codexBusy, codexEvent("task_complete", `,"turn_id":"t10"`))
	n.codexTick(ctx)
	waitFor(t, 2*time.Second, func() bool { return len(f.started()) == 3 && f.started()[2] == "second-secret" })
	if n.Queue.Len(codexBusy) != 0 {
		t.Fatalf("queue left %v", texts(n.Queue.List(codexBusy)))
	}
	for _, s := range []string{"first-secret", "second-secret", "older-message", "newer-message"} {
		if strings.Contains(logs.String(), s) {
			t.Fatalf("node.log holds %q", s)
		}
	}
}

func TestCodexQueueHoldsAfterAStopAcrossARestart(t *testing.T) {
	home := codexTestHome(t)
	f := useFakeCodexIPC(t)
	cfg := codexQueueConfig(t, home)
	n, _ := newQueueNode(t, cfg)
	stopSweeps := sweepLoop(t, n)
	ctx := context.Background()
	n.codexTick(ctx)
	for i, text := range []string{"a-msg", "b-msg"} {
		res, err := doCodex(t, n, "codex.conversation.send", map[string]any{"id": codexBusy, "text": text})
		wantQueued(t, res, err, i+1)
	}
	// the end line is written; many sweeps pass before the poll judges it
	codexAppend(t, home, "busy.jsonl", codexBusy, codexEvent("turn_aborted", `,"turn_id":"t9"`))
	time.Sleep(60 * time.Millisecond)
	if len(f.started()) != 0 || n.held(codexBusy) {
		t.Fatalf("before the poll: started %v held %v", f.started(), n.held(codexBusy))
	}
	n.codexTick(ctx)
	waitFor(t, time.Second, func() bool { return n.held(codexBusy) })
	time.Sleep(10 * testSettle)
	if len(f.started()) != 0 {
		t.Fatalf("a stopped turn let the queue go: %v", f.started())
	}
	marker := filepath.Join(cfg.QueueDir(), codexBusy+".hold")
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("hold not kept next to the queue: %v", err)
	}
	stopSweeps()
	n.Close()

	// rebuilt from the same directories: still held, nothing goes
	m, _ := newQueueNode(t, cfg)
	sweepLoop(t, m)
	if items := m.Queue.List(codexBusy); !m.held(codexBusy) || len(items) != 2 || items[0].Host != hostCodex {
		t.Fatalf("after the restart: held %v queue %+v", m.held(codexBusy), items)
	}
	m.hostSweep()
	time.Sleep(10 * testSettle)
	if len(f.started()) != 0 {
		t.Fatalf("a held queue went after the restart: %v", f.started())
	}

	// a client's send lets it go, in order: the oldest first, one per turn
	res, err := doCodex(t, m, "codex.conversation.send", map[string]any{"id": codexBusy, "text": "c-msg"})
	wantQueued(t, res, err, 0)
	waitFor(t, 2*time.Second, func() bool { return slices.Equal(f.started(), []string{"a-msg"}) })
	if got := texts(m.Queue.List(codexBusy)); m.held(codexBusy) || !slices.Equal(got, []string{"b-msg", "c-msg"}) {
		t.Fatalf("held %v queue %v", m.held(codexBusy), got)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("hold marker left: %v", err)
	}
}

// A task_complete that carries an error holds the queue the way a stop does,
// and the message is only in the conversation, not in an event or the log.
func TestCodexQueueHoldsWhenTheTurnErrors(t *testing.T) {
	const notice = "synthetic block: start a new session"
	home := codexTestHome(t)
	f := useFakeCodexIPC(t)
	n, logs := newQueueNode(t, codexQueueConfig(t, home))
	sub := n.Hub.Subscribe(32)
	sub.Watch(codexBusy, true)
	t.Cleanup(sub.Close)
	sweepLoop(t, n)
	ctx := context.Background()
	n.codexTick(ctx)
	for i, text := range []string{"a-msg", "b-msg"} {
		res, err := doCodex(t, n, "codex.conversation.send", map[string]any{"id": codexBusy, "text": text})
		wantQueued(t, res, err, i+1)
	}
	codexAppend(t, home, "busy.jsonl", codexBusy, codexEvent("task_complete", `,"turn_id":"t9","error":{"message":"`+notice+`","codex_error_info":{"http_connection_failed":{"http_status_code":403}}}`))
	n.codexTick(ctx)
	waitFor(t, time.Second, func() bool { return n.held(codexBusy) })
	time.Sleep(10 * testSettle)
	if len(f.started()) != 0 {
		t.Fatalf("an errored turn let the queue go: %v", f.started())
	}
	res, err := doCodex(t, n, "codex.conversation.read", map[string]any{"id": codexBusy})
	if err != nil || !strings.Contains(string(res), `"role":"notice"`) || !strings.Contains(string(res), notice) {
		t.Fatalf("read %s %v", res, err)
	}
	for {
		select {
		case ev := <-sub.Events():
			if strings.Contains(string(ev.Data), notice) {
				t.Fatalf("event carries the error text: %s", ev.Type)
			}
		default:
			if strings.Contains(logs.String(), notice) {
				t.Fatal("log carries the error text")
			}
			return
		}
	}
}

func TestCodexQueueAfterARestartAndItemsWithoutAHost(t *testing.T) {
	home := codexTestHome(t)
	f := useFakeCodexIPC(t)
	cfg := codexQueueConfig(t, home)
	n, _ := newQueueNode(t, cfg)
	res, err := doCodex(t, n, "codex.conversation.send", map[string]any{"id": codexBusy, "text": "while-down"})
	wantQueued(t, res, err, 1)
	n.Close()

	// the turn ends while the node is down; an item written before hosts
	// were recorded sits in another queue
	codexAppend(t, home, "busy.jsonl", codexBusy, codexEvent("task_complete", `,"turn_id":"t9"`))
	store, err := queue.Open(cfg.QueueDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.EnqueueModel(codexIdle, "legacy-item", "local", "", "", time.Now()); err != nil {
		t.Fatal(err)
	}

	m, _ := newQueueNode(t, cfg)
	sweepLoop(t, m) // what the sweep does once the node runs
	waitFor(t, 2*time.Second, func() bool { return slices.Equal(f.started(), []string{"while-down"}) })
	time.Sleep(10 * testSettle)
	if got := f.started(); len(got) != 1 {
		t.Fatalf("an item without a host went through Codex: %v", got)
	}
	if !m.cursorHead(codexIdle) || m.queueHostOf(codexIdle) != nil || m.Queue.Len(codexIdle) != 1 {
		t.Fatal("an item without a host is not Cursor's")
	}
}

func TestCodexQueueRefusedModelAndUnansweredDelivery(t *testing.T) {
	home := codexTestHome(t)
	f := useFakeCodexIPC(t)
	n, _ := newQueueNode(t, codexQueueConfig(t, home))
	sweepLoop(t, n)
	events := watchQueue(t, n, codexBusy)
	ctx := context.Background()
	n.codexTick(ctx)
	res, err := doCodex(t, n, "codex.conversation.send", map[string]any{"id": codexBusy, "text": "m1", "model": "gpt-gone"})
	refused := wantQueued(t, res, err, 1)
	res, err = doCodex(t, n, "codex.conversation.send", map[string]any{"id": codexBusy, "text": "m2"})
	wantQueued(t, res, err, 2)
	res, err = doCodex(t, n, "codex.conversation.send", map[string]any{"id": codexBusy, "text": "m3"})
	unanswered := wantQueued(t, res, err, 3)

	// a model the app refuses: dropped, and the next one goes
	f.set(func(f *queueCodexIPC) {
		f.setErr = &codex.RequestError{Method: "thread-follower-update-thread-settings", Reason: "unknown model"}
	})
	codexAppend(t, home, "busy.jsonl", codexBusy, codexEvent("task_complete", `,"turn_id":"t9"`))
	n.codexTick(ctx)
	waitFor(t, 2*time.Second, func() bool { return slices.Equal(f.started(), []string{"m2"}) })
	if !events.has(map[string]string{"action": "failed", "reason": "model_refused", "item_id": refused, "via": "codex-ipc"}) {
		t.Fatalf("events %v", events.got)
	}
	if got := texts(n.Queue.List(codexBusy)); !slices.Equal(got, []string{"m3"}) {
		t.Fatalf("queue %v", got)
	}

	// no answer in time: not sent again, not put back, the queue held
	f.set(func(f *queueCodexIPC) { f.startErr = context.DeadlineExceeded })
	codexAppend(t, home, "busy.jsonl", codexBusy, codexEvent("task_started", `,"turn_id":"t10"`))
	n.codexTick(ctx)
	codexAppend(t, home, "busy.jsonl", codexBusy, codexEvent("task_complete", `,"turn_id":"t10"`))
	n.codexTick(ctx)
	waitFor(t, 2*time.Second, func() bool {
		return events.has(map[string]string{"action": "failed", "reason": "uncertain", "item_id": unanswered, "via": "codex-ipc"})
	})
	if n.Queue.Len(codexBusy) != 0 || !n.held(codexBusy) {
		t.Fatalf("queue %v held %v", texts(n.Queue.List(codexBusy)), n.held(codexBusy))
	}
	f.set(func(f *queueCodexIPC) { f.startErr = nil })
	time.Sleep(10 * testSettle)
	if got := f.started(); len(got) != 1 {
		t.Fatalf("sent again: %v", got)
	}
}

// kiroTurn appends a turn record naming its turn to the test conversation.
func kiroTurn(t *testing.T, home, typ, turn, stop string) {
	t.Helper()
	p := map[string]any{"type": typ, "turnId": turn}
	if stop != "" {
		p["stopReason"] = stop
	}
	raw, _ := json.Marshal(map[string]any{"id": "r-" + typ + "-" + turn, "timestamp": "2026-10-23T00:00:03.000Z", "payload": p})
	f, err := os.OpenFile(filepath.Join(home, "sessions", "d596dd5e455b1d69", kiroSess, "messages.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write(append(raw, '\n')); err != nil {
		t.Fatal(err)
	}
}

func kiroPrompts(srv *kirotest.Server) []string {
	var out []string
	for _, c := range srv.Calls() {
		var p struct {
			Prompt []struct {
				Text string `json:"text"`
			} `json:"prompt"`
		}
		if c.Method == "session/prompt" && json.Unmarshal(c.Params, &p) == nil && len(p.Prompt) > 0 {
			out = append(out, p.Prompt[0].Text)
		}
	}
	return out
}

func TestKiroQueue(t *testing.T) {
	fastSweep(t)
	settle := kiroAutoSettle
	kiroAutoSettle = 30 * time.Millisecond
	t.Cleanup(func() { kiroAutoSettle = settle })
	ws := t.TempDir()
	home := kiroTestHome(t, ws)
	n, logs := startKiroNode(t, home)
	n.hq.settle = testSettle
	srv := kirotest.Start(t, kiroToken)
	ends := make(chan string, 8)
	srv.Prompt = func(_, _ string, cancel <-chan struct{}) string {
		select {
		case s := <-ends:
			return s
		case <-cancel:
			return "cancelled"
		}
	}
	events := watchQueue(t, n, kiroSess)
	dialKiroBridge(t, n, []string{ws}, srv.Endpoint(1, ws))
	kiroWait(t, "the window connected", func() bool { return kiroConnected(n) == 1 })
	notify := func(s string) {
		srv.Notify("_kiro/sessions/changed", map[string]any{"upserted": []map[string]any{{"sessionId": kiroSess, "status": s}}, "deleted": []string{}})
	}
	status := func(s string) {
		t.Helper()
		notify(s)
		kiroWait(t, "status "+s, func() bool { return n.kiro.status(kiroSess) == s })
	}
	prompts := func(want ...string) {
		t.Helper()
		kiroWait(t, fmt.Sprintf("prompts %v", want), func() bool { return slices.Equal(kiroPrompts(srv), want) })
	}

	// a turn tether started: sends meanwhile are queued, one goes when it ends
	if res, err := doCodex(t, n, "kiro.conversation.send", map[string]any{"id": kiroSess, "text": "first-k"}); err != nil || !strings.Contains(string(res), `"sent":true`) {
		t.Fatalf("send %s %v", res, err)
	}
	kiroWait(t, "the turn running", func() bool { return kiro.Busy(n.kiro.status(kiroSess)) })
	res, err := doCodex(t, n, "kiro.conversation.send", map[string]any{"id": kiroSess, "text": "q1-k"})
	wantQueued(t, res, err, 1)
	res, err = doCodex(t, n, "kiro.conversation.send", map[string]any{"id": kiroSess, "text": "q2-k", "model": "model-gone"})
	refused := wantQueued(t, res, err, 2)
	ends <- "end_turn"
	prompts("first-k", "q1-k")
	time.Sleep(10 * testSettle)
	if got := texts(n.Queue.List(kiroSess)); len(kiroPrompts(srv)) != 2 || !slices.Equal(got, []string{"q2-k"}) {
		t.Fatalf("after one turn end: prompts %v queue %v", kiroPrompts(srv), got)
	}
	if !events.has(map[string]string{"action": "sent", "via": "kiro-agent"}) {
		t.Fatalf("events %v", events.got)
	}
	// a model the conversation does not offer: dropped, nothing sent
	ends <- "end_turn"
	kiroWait(t, "the refused model", func() bool {
		return events.has(map[string]string{"action": "failed", "reason": "model_refused", "item_id": refused, "via": "kiro-agent"})
	})
	if n.Queue.Len(kiroSess) != 0 || len(kiroPrompts(srv)) != 2 {
		t.Fatalf("queue %v prompts %v", texts(n.Queue.List(kiroSess)), kiroPrompts(srv))
	}
	status("idle")

	// a turn started in Kiro that waits on an approval: nothing goes until
	// it is answered and the turn has ended
	status("in_progress")
	res, err = doCodex(t, n, "kiro.conversation.send", map[string]any{"id": kiroSess, "text": "q3-k"})
	wantQueued(t, res, err, 1)
	kiroTurn(t, home, "turn_start", "h1", "")
	status("waiting_on_user")
	srv.Ask("session/request_permission", "tc-q", map[string]any{
		"sessionId": kiroSess,
		"toolCall":  map[string]any{"toolCallId": "tc-q", "title": "Run command", "kind": "execute"},
		"options":   []map[string]any{{"optionId": "allow-once", "name": "Allow", "kind": "allow_once"}},
	})
	kiroWait(t, "the approval", func() bool { return n.kiro.asking(kiroSess) })
	time.Sleep(10 * testSettle)
	if _, err := doCodex(t, n, "kiro.interaction.respond", map[string]any{"id": kiroSess, "tool_call_id": "tc-q", "option_id": "allow-once"}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * testSettle)
	if got := kiroPrompts(srv); len(got) != 2 {
		t.Fatalf("sent during a turn waiting on the user: %v", got)
	}
	status("in_progress")
	kiroTurn(t, home, "turn_end", "h1", "end_turn")
	// q3-k goes once the turn reads ended and its turn starts at once, so idle
	// can pass between two polls
	notify("idle")
	kiroWait(t, "idle or q3-k sent", func() bool { return n.kiro.status(kiroSess) == "idle" || slices.Contains(kiroPrompts(srv), "q3-k") })
	prompts("first-k", "q1-k", "q3-k")
	ends <- "end_turn"
	kiroWait(t, "q3's turn over", func() bool { return !n.kiro.claimed(kiroSess) })
	status("idle")

	// a turn stopped in Kiro holds the queue; a client's send lets it go
	status("in_progress")
	kiroTurn(t, home, "turn_start", "h2", "")
	res, err = doCodex(t, n, "kiro.conversation.send", map[string]any{"id": kiroSess, "text": "q4-k"})
	wantQueued(t, res, err, 1)
	kiroTurn(t, home, "turn_end", "h2", "cancelled")
	status("idle")
	kiroWait(t, "the hold", func() bool { return n.held(kiroSess) })
	time.Sleep(10 * testSettle)
	if len(kiroPrompts(srv)) != 3 {
		t.Fatalf("a stopped turn let the queue go: %v", kiroPrompts(srv))
	}
	res, err = doCodex(t, n, "kiro.conversation.send", map[string]any{"id": kiroSess, "text": "q5-k"})
	wantQueued(t, res, err, 0)
	prompts("first-k", "q1-k", "q3-k", "q4-k")
	if got := texts(n.Queue.List(kiroSess)); n.held(kiroSess) || !slices.Equal(got, []string{"q5-k"}) {
		t.Fatalf("held %v queue %v", n.held(kiroSess), got)
	}
	ends <- "end_turn"
	prompts("first-k", "q1-k", "q3-k", "q4-k", "q5-k")
	ends <- "end_turn"
	for _, s := range []string{"q1-k", "q3-k", "q4-k", "q5-k"} {
		if strings.Contains(logs.String(), s) {
			t.Fatalf("node.log holds %q", s)
		}
	}
}

// startKiroNodeAt is startKiroNode with the node's clock.
func startKiroNodeAt(t *testing.T, home string, now func() time.Time) *Node {
	t.Helper()
	n, _ := startBridgeNodeWith(t, Options{Now: now}, func(c *config.Node) {
		c.Kiro.Home = home
		c.Kiro.Executable = filepath.Join(home, "no-kiro")
		if err := os.MkdirAll(c.Paths.Config, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(c.KiroBridgeKeyPath(), []byte(bridgeKeyHex+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	})
	return n
}

// A delivered turn that ends in the clock step its delivery is recorded in
// has still shown, so the next item goes when it ends. The node's clock here
// never moves (Windows' moves every 0.5 to 15.6 ms), and no sweep runs but
// the test's own.
func TestKiroQueueDeliveredTurnEndsInTheSameClockStep(t *testing.T) {
	for name, atOnce := range map[string]bool{"after the delivery returned": false, "before it returned": true} {
		t.Run(name, func(t *testing.T) {
			was := hostSweepEvery
			hostSweepEvery = time.Hour
			t.Cleanup(func() { hostSweepEvery = was })
			ws := t.TempDir()
			home := kiroTestHome(t, ws)
			still := time.Now()
			n := startKiroNodeAt(t, home, func() time.Time { return still })
			n.hq.settle = testSettle
			srv := kirotest.Start(t, kiroToken)
			ends := make(chan string, 8)
			srv.Prompt = func(_, text string, cancel <-chan struct{}) string {
				if atOnce && text == "k-1" {
					return "end_turn" // answered before the node sees the turn running
				}
				select {
				case s := <-ends:
					return s
				case <-cancel:
					return "cancelled"
				}
			}
			events := watchQueue(t, n, kiroSess)
			dialKiroBridge(t, n, []string{ws}, srv.Endpoint(1, ws))
			kiroWait(t, "the window connected", func() bool { return kiroConnected(n) == 1 })
			t.Cleanup(func() { close(ends) })
			if res, err := doCodex(t, n, "kiro.conversation.send", map[string]any{"id": kiroSess, "text": "first-k"}); err != nil || !strings.Contains(string(res), `"sent":true`) {
				t.Fatalf("send %s %v", res, err)
			}
			kiroWait(t, "the turn running", func() bool { return kiro.Busy(n.kiro.status(kiroSess)) })
			res, err := doCodex(t, n, "kiro.conversation.send", map[string]any{"id": kiroSess, "text": "k-1"})
			k1 := wantQueued(t, res, err, 1)
			res, err = doCodex(t, n, "kiro.conversation.send", map[string]any{"id": kiroSess, "text": "k-2"})
			wantQueued(t, res, err, 2)
			k1Sent := func() bool { return events.has(map[string]string{"action": "sent", "item_id": k1}) }
			ends <- "end_turn" // first-k's turn: k-1 goes
			if atOnce {
				kiroWait(t, "k-1's turn over", func() bool { return k1Sent() && !n.kiro.claimed(kiroSess) || len(kiroPrompts(srv)) == 3 })
				n.hostSweep() // in case k-1's end tried the queue while its claim was still held
			} else {
				kiroWait(t, "k-1 delivered", k1Sent)
				// k-1's end tries the queue only once its prompt's claim is
				// gone, so that try reads the conversation idle
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				done, _, err := n.lineUp(ctx, kiroSess)
				if err != nil {
					t.Fatal(err)
				}
				var once sync.Once
				letGo := func() { once.Do(done) }
				t.Cleanup(letGo)
				ends <- "end_turn"
				kiroWait(t, "k-1's turn over", func() bool { return !n.kiro.claimed(kiroSess) })
				letGo()
			}
			kiroWait(t, "k-2 sent once k-1's turn ended", func() bool { return slices.Equal(kiroPrompts(srv), []string{"first-k", "k-1", "k-2"}) })
		})
	}
}

func dshSends(b *fakeDSH) []map[string]any {
	var out []map[string]any
	for _, line := range strings.Split(b.opsJoined(), "\n") {
		args, ok := strings.CutPrefix(line, "send ")
		var m map[string]any
		if ok && json.Unmarshal([]byte(args), &m) == nil {
			out = append(out, m)
		}
	}
	return out
}

func dshSent(b *fakeDSH) []string {
	var out []string
	for _, m := range dshSends(b) {
		s, _ := m["text"].(string)
		out = append(out, s)
	}
	return out
}

func TestDSHQueue(t *testing.T) {
	fastSweep(t)
	n, logs := startDSHNode(t, false)
	n.hq.settle = testSettle
	b := dialDSH(t, n, dsh.BridgeProtocol)
	waitFor(t, 2*time.Second, func() bool { return n.dshBridge() != nil })
	events := watchQueue(t, n, dshSess)
	turn := func(reason string) {
		t.Helper()
		b.event(t, map[string]any{"kind": "generating", "id": dshSess, "generating": true})
		waitFor(t, time.Second, func() bool { gen, _ := n.dsh.busy(dshSess); return gen })
		if reason != "" {
			b.event(t, map[string]any{"kind": "generating", "id": dshSess, "generating": false, "reason": reason})
		}
	}
	sent := func(want ...string) {
		t.Helper()
		waitFor(t, 2*time.Second, func() bool { return slices.Equal(dshSent(b), want) })
	}

	// generating: queued with positions, nothing sent; one goes per turn end
	turn("")
	res, err := doCodex(t, n, "dsh.conversation.send", map[string]any{"id": dshSess, "text": "d1"})
	wantQueued(t, res, err, 1)
	res, err = doCodex(t, n, "dsh.conversation.send", map[string]any{"id": dshSess, "text": "d2", "model": "deepseek-official/deepseek-flash", "effort": "high"})
	wantQueued(t, res, err, 2)
	if len(dshSends(b)) != 0 {
		t.Fatalf("sent while generating %v", dshSent(b))
	}
	b.event(t, map[string]any{"kind": "generating", "id": dshSess, "generating": false, "reason": "completed"})
	sent("d1")
	time.Sleep(10 * testSettle)
	if got := texts(n.Queue.List(dshSess)); len(dshSends(b)) != 1 || !slices.Equal(got, []string{"d2"}) {
		t.Fatalf("after one turn end: sent %v queue %v", dshSent(b), got)
	}
	if !events.has(map[string]string{"action": "sent", "via": "dsh-bridge"}) {
		t.Fatalf("events %v", events.got)
	}
	turn("completed")
	sent("d1", "d2")
	if last := dshSends(b)[1]; last["model"] != "deepseek-official/deepseek-flash" || last["effort"] != "high" {
		t.Fatalf("model and effort not kept: %v", last)
	}

	// an interrupted turn holds the queue; a client's send lets it go in order
	turn("")
	res, err = doCodex(t, n, "dsh.conversation.send", map[string]any{"id": dshSess, "text": "d3"})
	wantQueued(t, res, err, 1)
	b.event(t, map[string]any{"kind": "generating", "id": dshSess, "generating": false, "reason": "interrupted"})
	waitFor(t, time.Second, func() bool { return n.held(dshSess) })
	time.Sleep(10 * testSettle)
	if len(dshSends(b)) != 2 {
		t.Fatalf("an interrupted turn let the queue go: %v", dshSent(b))
	}
	res, err = doCodex(t, n, "dsh.conversation.send", map[string]any{"id": dshSess, "text": "d4"})
	wantQueued(t, res, err, 0)
	sent("d1", "d2", "d3")
	if got := texts(n.Queue.List(dshSess)); n.held(dshSess) || !slices.Equal(got, []string{"d4"}) {
		t.Fatalf("held %v queue %v", n.held(dshSess), got)
	}

	// an item whose model DSH no longer lists is dropped; the next goes
	if _, _, err := n.Queue.EnqueueFor(hostDSH, dshSess, "d5", "local", "other/gone", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	items := n.Queue.List(dshSess)
	if _, err := doCodex(t, n, "queue.prioritize", map[string]any{"id": dshSess, "item_id": items[1].ID}); err != nil {
		t.Fatal(err)
	}
	turn("completed")
	sent("d1", "d2", "d3", "d4")
	if !events.has(map[string]string{"action": "failed", "reason": "model_refused", "item_id": items[1].ID, "via": "dsh-bridge"}) {
		t.Fatalf("events %v", events.got)
	}

	// DSH says busy at delivery: back at the head, nothing failed
	turn("")
	res, err = doCodex(t, n, "dsh.conversation.send", map[string]any{"id": dshSess, "text": "d6"})
	d6 := wantQueued(t, res, err, 1)
	b.mu.Lock()
	reply := b.reply
	b.reply = func(op string, args json.RawMessage) (any, string) {
		if op == "send" {
			return nil, "busy"
		}
		return reply(op, args)
	}
	b.mu.Unlock()
	failedBefore := events.count()
	b.event(t, map[string]any{"kind": "generating", "id": dshSess, "generating": false, "reason": "completed"})
	waitFor(t, 2*time.Second, func() bool { return len(dshSends(b)) == 5 })
	time.Sleep(5 * testSettle)
	if items := n.Queue.List(dshSess); len(items) != 1 || items[0].ID != d6 || events.count() != failedBefore || n.held(dshSess) {
		t.Fatalf("queue %+v events %v", items, events.got)
	}

	// the bridge drops after taking the send: not sent again, not put back, held
	b.mu.Lock()
	b.reply = func(op string, args json.RawMessage) (any, string) {
		if op == "send" {
			b.c.CloseNow()
			return nil, "failed"
		}
		return reply(op, args)
	}
	b.mu.Unlock()
	turn("completed")
	waitFor(t, 2*time.Second, func() bool {
		return events.has(map[string]string{"action": "failed", "reason": "uncertain", "item_id": d6, "via": "dsh-bridge"})
	})
	if n.Queue.Len(dshSess) != 0 || !n.held(dshSess) {
		t.Fatalf("queue %v held %v", texts(n.Queue.List(dshSess)), n.held(dshSess))
	}
	for _, s := range []string{"d1", "d2", "d3", "d4", "d6"} {
		if strings.Contains(logs.String(), `"`+s+`"`) {
			t.Fatalf("node.log holds %q", s)
		}
	}
}

func TestDSHBridgeDropClearsGenerating(t *testing.T) {
	fastSweep(t)
	n, _ := startDSHNode(t, false)
	b := dialDSH(t, n, dsh.BridgeProtocol)
	waitFor(t, 2*time.Second, func() bool { return n.dshBridge() != nil })
	sub := n.Hub.Subscribe(32)
	defer sub.Close()
	sub.Watch(dshSess, true)
	b.event(t, map[string]any{"kind": "generating", "id": dshSess, "generating": true})
	if d := nextDSH(t, sub); d["generating"] != true {
		t.Fatalf("event %v", d)
	}
	b.c.CloseNow()
	if d := nextDSH(t, sub); d["generating"] != false || d["action"] != nil {
		t.Fatalf("event after the drop %v", d)
	}
	if gen, _ := n.dsh.busy(dshSess); gen {
		t.Fatal("still generating after the bridge dropped")
	}
	res, err := doCodex(t, n, "dsh.status", map[string]any{})
	if err != nil || !strings.Contains(string(res), `"generating":0`) {
		t.Fatalf("status %s %v", res, err)
	}
}

func TestQueueActionsOnACodexConversation(t *testing.T) {
	fastSweep(t)
	home := codexTestHome(t)
	n, _, srv := startRemote(t, func(c *config.Node) {
		c.Codex.Home = home
		c.Codex.Executable = filepath.Join(home, "no-codex")
	})
	id := pairDevice(t, n, srv)
	cl := dialRemote(t, srv)
	sub := n.Hub.Subscribe(64)
	defer sub.Close()
	sub.Watch(codexBusy, true)

	// a paired device queues with codex.conversation.send, as it sends
	for i, text := range []string{"one", "two", "three"} {
		res := cl.do(signed(n, id, "codex.conversation.send", `{"id":"`+codexBusy+`","text":"`+text+`"}`))
		if !res.OK || !strings.Contains(string(res.Result), fmt.Sprintf(`"position":%d`, i+1)) {
			t.Fatalf("remote send %s: %+v", text, res)
		}
	}
	items := n.Queue.List(codexBusy)
	res := cl.do(signed(n, id, "queue.list", `{"id":"`+codexBusy+`"}`))
	var listed []queueEntry
	if !res.OK || json.Unmarshal(res.Result, &listed) != nil || len(listed) != 3 || listed[0].Preview != "one" {
		t.Fatalf("list %+v", res)
	}
	for _, step := range []struct{ action, args string }{
		{"queue.move", `{"id":"` + codexBusy + `","item_id":"` + items[2].ID + `","position":1}`},
		{"queue.prioritize", `{"id":"` + codexBusy + `","item_id":"` + items[1].ID + `"}`},
		{"queue.edit", `{"id":"` + codexBusy + `","item_id":"` + items[1].ID + `","text":"two-edited"}`},
		{"queue.cancel", `{"id":"` + codexBusy + `","item_id":"` + items[0].ID + `"}`},
	} {
		if res := cl.do(signed(n, id, step.action, step.args)); !res.OK {
			t.Fatalf("%s: %+v", step.action, res)
		}
	}
	if got := texts(n.Queue.List(codexBusy)); !slices.Equal(got, []string{"two-edited", "three"}) {
		t.Fatalf("queue %v", got)
	}
	changed := 0
	for done := false; !done; {
		select {
		case ev := <-sub.Events():
			if ev.Type == protocol.EventQueueChanged && ev.Conversation == codexBusy {
				changed++
			}
		case <-time.After(200 * time.Millisecond):
			done = true
		}
	}
	if changed < 6 {
		t.Fatalf("queue.changed %d times", changed)
	}

	// without the grants a device can neither queue nor change the queue
	if _, err := n.rem.roster.SetGrants(id.ID(), nil, []capability.Action{capability.QueueCancel, capability.CodexConversationSend}); err != nil {
		t.Fatal(err)
	}
	refused(t, cl.do(signed(n, id, "queue.cancel", `{"id":"`+codexBusy+`","item_id":"`+items[1].ID+`"}`)))
	refused(t, cl.do(signed(n, id, "codex.conversation.send", `{"id":"`+codexBusy+`","text":"four"}`)))
	if n.Queue.Len(codexBusy) != 2 {
		t.Fatalf("queue %v", texts(n.Queue.List(codexBusy)))
	}
}

// Nothing releases a queue between a turn's end and the node's judgement of
// it, a client's send in that window still wins, and a stop made through
// tether holds whatever word the app gives for the end.

func TestCodexSendBetweenAStopAndItsJudgement(t *testing.T) {
	home := codexTestHome(t)
	f := useFakeCodexIPC(t)
	n, _ := newQueueNode(t, codexQueueConfig(t, home))
	sweepLoop(t, n)
	ctx := context.Background()
	n.codexTick(ctx)
	res, err := doCodex(t, n, "codex.conversation.send", map[string]any{"id": codexBusy, "text": "old-msg"})
	wantQueued(t, res, err, 1)
	codexAppend(t, home, "busy.jsonl", codexBusy, codexEvent("turn_aborted", `,"turn_id":"t9"`))
	time.Sleep(30 * time.Millisecond)
	if len(f.started()) != 0 {
		t.Fatalf("sent before the stop was judged: %v", f.started())
	}
	// the owner sends before the poll has judged the stop
	res, err = doCodex(t, n, "codex.conversation.send", map[string]any{"id": codexBusy, "text": "new-msg"})
	wantQueued(t, res, err, 0)
	waitFor(t, 2*time.Second, func() bool { return slices.Equal(f.started(), []string{"old-msg"}) })
	n.codexTick(ctx) // the poll comes late: the end is not judged again
	time.Sleep(10 * testSettle)
	if got := texts(n.Queue.List(codexBusy)); n.held(codexBusy) || len(f.started()) != 1 || !slices.Equal(got, []string{"new-msg"}) {
		t.Fatalf("held %v started %v queue %v", n.held(codexBusy), f.started(), got)
	}
}

func TestCodexInterruptThroughTetherHolds(t *testing.T) {
	for name, sendBeforeEnd := range map[string]bool{"then the end": false, "then a send": true} {
		t.Run(name, func(t *testing.T) {
			home := codexTestHome(t)
			f := useFakeCodexIPC(t)
			n, _ := newQueueNode(t, codexQueueConfig(t, home))
			sweepLoop(t, n)
			ctx := context.Background()
			n.codexTick(ctx)
			for i, text := range []string{"a-msg", "b-msg"} {
				res, err := doCodex(t, n, "codex.conversation.send", map[string]any{"id": codexBusy, "text": text})
				wantQueued(t, res, err, i+1)
			}
			if res, err := doCodex(t, n, "codex.conversation.interrupt", map[string]any{"id": codexBusy}); err != nil || !strings.Contains(string(res), `"stopped":true`) {
				t.Fatalf("interrupt %s %v", res, err)
			}
			if sendBeforeEnd {
				// he stops, then sends while the turn winds down: queued, and
				// the end that follows lets the queue go
				res, err := doCodex(t, n, "codex.conversation.send", map[string]any{"id": codexBusy, "text": "c-msg"})
				wantQueued(t, res, err, 3)
				if n.held(codexBusy) {
					t.Fatal("held after the send")
				}
			} else if !n.held(codexBusy) {
				t.Fatal("not held once the app took the stop")
			}
			// Codex calls the end complete, a word that holds nothing
			codexAppend(t, home, "busy.jsonl", codexBusy, codexEvent("task_complete", `,"turn_id":"t9"`))
			n.codexTick(ctx)
			if !sendBeforeEnd {
				time.Sleep(60 * time.Millisecond)
				if len(f.started()) != 0 || !n.held(codexBusy) {
					t.Fatalf("after the end: started %v held %v", f.started(), n.held(codexBusy))
				}
				res, err := doCodex(t, n, "codex.conversation.send", map[string]any{"id": codexBusy, "text": "c-msg"})
				wantQueued(t, res, err, 0)
			}
			waitFor(t, 2*time.Second, func() bool { return slices.Equal(f.started(), []string{"a-msg"}) })
			time.Sleep(10 * testSettle)
			if got := texts(n.Queue.List(codexBusy)); n.held(codexBusy) || len(f.started()) != 1 || !slices.Equal(got, []string{"b-msg", "c-msg"}) {
				t.Fatalf("held %v started %v queue %v", n.held(codexBusy), f.started(), got)
			}
		})
	}
}

// kiroRig is a started node with one fake Kiro window whose prompts end when
// the test says: a word on ends, or, once cancelled, a word on afterCancel.
type kiroRig struct {
	t                 *testing.T
	n                 *Node
	srv               *kirotest.Server
	home              string
	ends, afterCancel chan string
}

func newKiroRig(t *testing.T, autoSettle time.Duration) *kiroRig {
	t.Helper()
	fastSweep(t)
	was := kiroAutoSettle
	kiroAutoSettle = autoSettle
	t.Cleanup(func() { kiroAutoSettle = was })
	ws := t.TempDir()
	home := kiroTestHome(t, ws)
	n, _ := startKiroNode(t, home)
	n.hq.settle = testSettle
	srv := kirotest.Start(t, kiroToken)
	g := &kiroRig{t: t, n: n, srv: srv, home: home, ends: make(chan string, 8), afterCancel: make(chan string, 8)}
	srv.Prompt = func(_, _ string, cancel <-chan struct{}) string {
		select {
		case s := <-g.ends:
			return s
		case <-cancel:
			return <-g.afterCancel
		}
	}
	dialKiroBridge(t, n, []string{ws}, srv.Endpoint(1, ws))
	kiroWait(t, "the window connected", func() bool { return kiroConnected(n) == 1 })
	t.Cleanup(func() { close(g.ends); close(g.afterCancel) })
	return g
}

func (g *kiroRig) status(s string) {
	g.t.Helper()
	g.srv.Notify("_kiro/sessions/changed", map[string]any{"upserted": []map[string]any{{"sessionId": kiroSess, "status": s}}, "deleted": []string{}})
	kiroWait(g.t, "status "+s, func() bool { return g.n.kiro.status(kiroSess) == s })
}

func (g *kiroRig) send(text string) (json.RawMessage, error) {
	return doCodex(g.t, g.n, "kiro.conversation.send", map[string]any{"id": kiroSess, "text": text})
}

func (g *kiroRig) prompts(want ...string) {
	g.t.Helper()
	kiroWait(g.t, fmt.Sprintf("prompts %v", want), func() bool { return slices.Equal(kiroPrompts(g.srv), want) })
}

// startTurn sends the first message directly and waits for its turn to run.
func (g *kiroRig) startTurn(text string) {
	g.t.Helper()
	if res, err := g.send(text); err != nil || !strings.Contains(string(res), `"sent":true`) {
		g.t.Fatalf("send %s %v", res, err)
	}
	kiroWait(g.t, "the turn running", func() bool { return kiro.Busy(g.n.kiro.status(kiroSess)) })
}

func TestKiroStopHoldsWhileItsRecordIsLate(t *testing.T) {
	g := newKiroRig(t, 150*time.Millisecond)
	g.status("in_progress")
	kiroTurn(t, g.home, "turn_start", "h1", "")
	res, err := g.send("k-old")
	wantQueued(t, res, err, 1)
	g.status("idle")
	time.Sleep(100 * time.Millisecond) // many sweeps pass; the turn record is not written yet
	if len(kiroPrompts(g.srv)) != 0 || g.n.held(kiroSess) {
		t.Fatalf("before the record: prompts %v held %v", kiroPrompts(g.srv), g.n.held(kiroSess))
	}
	kiroTurn(t, g.home, "turn_end", "h1", "cancelled")
	kiroWait(t, "the hold", func() bool { return g.n.held(kiroSess) })
	time.Sleep(50 * time.Millisecond)
	if len(kiroPrompts(g.srv)) != 0 || g.n.Queue.Len(kiroSess) != 1 {
		t.Fatalf("prompts %v queue %v", kiroPrompts(g.srv), texts(g.n.Queue.List(kiroSess)))
	}
}

func TestKiroPromptReturningCancelledHoldsAtOnce(t *testing.T) {
	g := newKiroRig(t, 30*time.Millisecond)
	g.startTurn("first-k")
	res, err := g.send("k-q")
	wantQueued(t, res, err, 1)
	g.ends <- "cancelled"
	kiroWait(t, "the prompt's return", func() bool { return !g.n.kiro.claimed(kiroSess) })
	if !g.n.held(kiroSess) { // judged before the claim went
		t.Fatal("not held when the prompt's return let the conversation go")
	}
	time.Sleep(60 * time.Millisecond)
	if got := kiroPrompts(g.srv); len(got) != 1 || g.n.Queue.Len(kiroSess) != 1 {
		t.Fatalf("prompts %v queue %v", got, texts(g.n.Queue.List(kiroSess)))
	}
}

func TestKiroSendBeforeTheStopsRecord(t *testing.T) {
	g := newKiroRig(t, 150*time.Millisecond)
	g.status("in_progress")
	kiroTurn(t, g.home, "turn_start", "h1", "")
	res, err := g.send("k-old")
	wantQueued(t, res, err, 1)
	g.status("idle")
	time.Sleep(30 * time.Millisecond)
	// the owner sends while the stop waits for its record
	res, err = g.send("k-new")
	wantQueued(t, res, err, 2)
	time.Sleep(30 * time.Millisecond)
	if len(kiroPrompts(g.srv)) != 0 {
		t.Fatalf("sent before the end was judged: %v", kiroPrompts(g.srv))
	}
	kiroTurn(t, g.home, "turn_end", "h1", "cancelled")
	g.prompts("k-old")
	time.Sleep(10 * testSettle)
	if got := texts(g.n.Queue.List(kiroSess)); g.n.held(kiroSess) || !slices.Equal(got, []string{"k-new"}) || len(kiroPrompts(g.srv)) != 1 {
		t.Fatalf("held %v queue %v prompts %v", g.n.held(kiroSess), got, kiroPrompts(g.srv))
	}
}

func TestKiroInterruptThroughTetherHolds(t *testing.T) {
	for name, sendBeforeEnd := range map[string]bool{"then the end": false, "then a send": true} {
		t.Run(name, func(t *testing.T) {
			g := newKiroRig(t, 30*time.Millisecond)
			g.startTurn("first-k")
			for i, text := range []string{"k-a", "k-b"} {
				res, err := g.send(text)
				wantQueued(t, res, err, i+1)
			}
			if res, err := doCodex(t, g.n, "kiro.conversation.interrupt", map[string]any{"id": kiroSess}); err != nil || !strings.Contains(string(res), `"stopped":true`) {
				t.Fatalf("interrupt %s %v", res, err)
			}
			if sendBeforeEnd {
				res, err := g.send("k-c")
				wantQueued(t, res, err, 3)
				if g.n.held(kiroSess) {
					t.Fatal("held after the send")
				}
			} else if !g.n.held(kiroSess) {
				t.Fatal("not held once the window took the stop")
			}
			g.afterCancel <- "end_turn" // Kiro calls the stopped turn's end a normal one
			if !sendBeforeEnd {
				kiroWait(t, "the prompt's return", func() bool { return !g.n.kiro.claimed(kiroSess) })
				time.Sleep(60 * time.Millisecond)
				if len(kiroPrompts(g.srv)) != 1 || !g.n.held(kiroSess) {
					t.Fatalf("after the end: prompts %v held %v", kiroPrompts(g.srv), g.n.held(kiroSess))
				}
				res, err := g.send("k-c")
				wantQueued(t, res, err, 0)
			}
			g.prompts("first-k", "k-a")
			time.Sleep(10 * testSettle)
			if got := texts(g.n.Queue.List(kiroSess)); g.n.held(kiroSess) || !slices.Equal(got, []string{"k-b", "k-c"}) {
				t.Fatalf("held %v queue %v", g.n.held(kiroSess), got)
			}
		})
	}
}

// dshRig is a started node with a fake DSH bridge.
func dshRig(t *testing.T) (*Node, *fakeDSH) {
	t.Helper()
	fastSweep(t)
	n, _ := startDSHNode(t, false)
	n.hq.settle = testSettle
	b := dialDSH(t, n, dsh.BridgeProtocol)
	waitFor(t, 2*time.Second, func() bool { return n.dshBridge() != nil })
	return n, b
}

func dshTurn(t *testing.T, n *Node, b *fakeDSH, generating bool, reason string) {
	t.Helper()
	ev := map[string]any{"kind": "generating", "id": dshSess, "generating": generating}
	if reason != "" {
		ev["reason"] = reason
	}
	b.event(t, ev)
	if generating {
		waitFor(t, time.Second, func() bool { gen, _ := n.dsh.busy(dshSess); return gen })
	}
}

func TestDSHStopHoldsUnderFastSweeps(t *testing.T) {
	n, b := dshRig(t)
	dshTurn(t, n, b, true, "")
	res, err := doCodex(t, n, "dsh.conversation.send", map[string]any{"id": dshSess, "text": "d-old"})
	wantQueued(t, res, err, 1)
	dshTurn(t, n, b, false, "aborted")
	waitFor(t, time.Second, func() bool { return n.held(dshSess) })
	time.Sleep(60 * time.Millisecond)
	if len(dshSends(b)) != 0 || n.Queue.Len(dshSess) != 1 {
		t.Fatalf("sent %v queue %v", dshSent(b), texts(n.Queue.List(dshSess)))
	}
}

func TestDSHInterruptThroughTetherHolds(t *testing.T) {
	for name, sendBeforeEnd := range map[string]bool{"then the end": false, "then a send": true} {
		t.Run(name, func(t *testing.T) {
			n, b := dshRig(t)
			dshTurn(t, n, b, true, "")
			for i, text := range []string{"d-a", "d-b"} {
				res, err := doCodex(t, n, "dsh.conversation.send", map[string]any{"id": dshSess, "text": text})
				wantQueued(t, res, err, i+1)
			}
			if _, err := doCodex(t, n, "dsh.conversation.interrupt", map[string]any{"id": dshSess}); err != nil {
				t.Fatal(err)
			}
			if sendBeforeEnd {
				res, err := doCodex(t, n, "dsh.conversation.send", map[string]any{"id": dshSess, "text": "d-c"})
				wantQueued(t, res, err, 3)
				if n.held(dshSess) {
					t.Fatal("held after the send")
				}
			} else if !n.held(dshSess) {
				t.Fatal("not held once DSH took the stop")
			}
			dshTurn(t, n, b, false, "completed") // a word that holds nothing
			if !sendBeforeEnd {
				time.Sleep(60 * time.Millisecond)
				if len(dshSends(b)) != 0 || !n.held(dshSess) {
					t.Fatalf("after the end: sent %v held %v", dshSent(b), n.held(dshSess))
				}
				res, err := doCodex(t, n, "dsh.conversation.send", map[string]any{"id": dshSess, "text": "d-c"})
				wantQueued(t, res, err, 0)
			}
			waitFor(t, 2*time.Second, func() bool { return slices.Equal(dshSent(b), []string{"d-a"}) })
			time.Sleep(10 * testSettle)
			if got := texts(n.Queue.List(dshSess)); n.held(dshSess) || len(dshSends(b)) != 1 || !slices.Equal(got, []string{"d-b", "d-c"}) {
				t.Fatalf("held %v sent %v queue %v", n.held(dshSess), dshSent(b), got)
			}
		})
	}
}

func (g *kiroRig) notify(status string) {
	g.srv.Notify("_kiro/sessions/changed", map[string]any{"upserted": []map[string]any{{"sessionId": kiroSess, "status": status}}, "deleted": []string{}})
}

// ownerTurn plays a turn the owner runs in the window: it starts, its record
// is written, and it ends normally.
func (g *kiroRig) ownerTurn(turn string) {
	g.t.Helper()
	g.status("in_progress")
	kiroTurn(g.t, g.home, "turn_start", turn, "")
	kiroTurn(g.t, g.home, "turn_end", turn, "end_turn")
	g.status("idle")
}

// A window end seen while a delivery holds the claim is owed to its prompt;
// when the load fails no prompt runs, and the end is judged as any other.
func TestKiroFailedLoadSettlesWhatIsOwed(t *testing.T) {
	g := newKiroRig(t, 30*time.Millisecond)
	g.status("idle")
	var loads atomic.Int32
	g.srv.SetBefore(func(method, _ string) (int, string) {
		if method == "session/load" && loads.Add(1) == 1 {
			g.notify("completed") // a status change while the claim is held
			return -32603, "load failed"
		}
		return 0, ""
	})
	if _, _, err := g.n.Queue.EnqueueFor(hostKiro, kiroSess, "k-1", "local", "", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	kiroWait(t, "the failed load", func() bool { return loads.Load() >= 1 })
	kiroWait(t, "the owed end judged", func() bool { return !g.n.hq.judging(kiroSess) && !g.n.kiro.claimed(kiroSess) })
	time.Sleep(100 * time.Millisecond) // fast sweeps: the back-off holds
	if got := texts(g.n.Queue.List(kiroSess)); loads.Load() != 1 || len(kiroPrompts(g.srv)) != 0 || g.n.held(kiroSess) || !slices.Equal(got, []string{"k-1"}) {
		t.Fatalf("loads %d prompts %v held %v queue %v", loads.Load(), kiroPrompts(g.srv), g.n.held(kiroSess), got)
	}
	g.ownerTurn("h1") // the end of a turn ends the back-off
	g.prompts("k-1")
	if g.n.Queue.Len(kiroSess) != 0 {
		t.Fatalf("queue %v", texts(g.n.Queue.List(kiroSess)))
	}
}

// A prompt the window refuses before the start is acknowledged is a failed
// delivery: back at the head, not held, no turn end, tried again at the
// next end of a turn.
func TestKiroPromptRefusedAtOnceIsAFailedDelivery(t *testing.T) {
	for name, items := range map[string][]string{"one waiting": {"k-1"}, "two waiting": {"k-1", "k-2"}} {
		t.Run(name, func(t *testing.T) {
			g := newKiroRig(t, 30*time.Millisecond)
			g.status("idle")
			var tries atomic.Int32
			g.srv.SetBefore(func(method, _ string) (int, string) {
				if method == "session/prompt" && tries.Add(1) == 1 {
					return -32603, "a turn is already running"
				}
				return 0, ""
			})
			for _, text := range items {
				if _, _, err := g.n.Queue.EnqueueFor(hostKiro, kiroSess, text, "local", "", "", time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			kiroWait(t, "the refused prompt", func() bool { return tries.Load() >= 1 })
			kiroWait(t, "the item back at the head", func() bool {
				return g.n.Queue.Len(kiroSess) == len(items) && !g.n.kiro.claimed(kiroSess)
			})
			time.Sleep(100 * time.Millisecond) // fast sweeps: the back-off holds
			g.n.hq.mu.Lock()
			rpcEnded := g.n.hq.rpcEnded[kiroSess]
			g.n.hq.mu.Unlock()
			if got := texts(g.n.Queue.List(kiroSess)); tries.Load() != 1 || g.n.held(kiroSess) || rpcEnded || !slices.Equal(got, items) {
				t.Fatalf("tries %d held %v rpcEnded %v queue %v", tries.Load(), g.n.held(kiroSess), rpcEnded, got)
			}
			// the owner's turn (why the window refused) ends normally: the head goes
			g.ownerTurn("h1")
			g.prompts("k-1", "k-1")
			if got := texts(g.n.Queue.List(kiroSess)); g.n.held(kiroSess) || !slices.Equal(got, items[1:]) {
				t.Fatalf("held %v queue %v", g.n.held(kiroSess), got)
			}
		})
	}
}
