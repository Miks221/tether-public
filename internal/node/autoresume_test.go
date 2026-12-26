package node

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/cursorhold"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/queue"
	"github.com/Miks221/tether-public/internal/webpush"
)

// turnOn turns auto-resume on with every wait shortened to d. The question
// wait stays the default: these tests do not skip questions.
func turnOn(t *testing.T, n *Node, d time.Duration) {
	t.Helper()
	setWaits(n, d, d, d, d)
	if _, err := n.policySet(context.Background(), Caller{}, json.RawMessage(`{"auto_resume":true}`)); err != nil {
		t.Fatal(err)
	}
}

// setWaits replaces the waits before the first attempts in a row and the
// one between the later attempts.
func setWaits(n *Node, slow time.Duration, waits ...time.Duration) {
	n.ar.mu.Lock()
	n.ar.waits, n.ar.slow = waits, slow
	n.ar.mu.Unlock()
}

func arGlass(active string, generating bool, running []RunningConv, stopped []StoppedConv, statuses map[string]string) BridgeState {
	return BridgeState{
		Active: active, Generating: generating, InputReady: true, Focused: true,
		Glass: true, GlassReady: true,
		Running: &running, Stopped: &stopped, Statuses: statuses,
	}
}

// sawRunning reports conv generating, in front, so the node has seen it run.
func sawRunning(t *testing.T, n *Node, fb *fakeBridge, conv string) {
	t.Helper()
	fb.send(arGlass(conv, true, []RunningConv{{Conversation: conv}}, nil, map[string]string{conv: "generating"}))
	waitFor(t, underLoad, func() bool { return n.ranRecently(conv) })
}

func reportStop(fb *fakeBridge, conv string, s StoppedConv) {
	fb.send(arGlass(conv, false, []RunningConv{}, []StoppedConv{s}, map[string]string{conv: s.Status}))
}

func midturn(conv string, steps int) StoppedConv {
	return StoppedConv{Conversation: conv, Status: "aborted", Shape: stopMidturn, Steps: steps, LastAt: time.Now().UnixMilli()}
}

// resumable is an error stop Cursor resumes itself.
func resumable(conv string, steps int) StoppedConv {
	return StoppedConv{
		Conversation: conv, Status: "aborted", AbortReason: "error", Shape: stopError, Steps: steps, LastAt: time.Now().UnixMilli(),
		Error: &StopError{Retryable: true, ResumeOnRetry: true, Buttons: []string{"resume"}},
	}
}

func sentContinue(fb *fakeBridge, conv string) bool {
	for _, op := range fb.opList() {
		if strings.Contains(op, `"text":"继续"`) && strings.Contains(op, conv) {
			return true
		}
	}
	return false
}

// opsWith counts the window's ops that start with prefix and hold every part.
func opsWith(fb *fakeBridge, prefix string, parts ...string) int {
	count := 0
	for _, op := range fb.opList() {
		if !strings.HasPrefix(op, prefix) {
			continue
		}
		all := true
		for _, p := range parts {
			all = all && strings.Contains(op, p)
		}
		if all {
			count++
		}
	}
	return count
}

// arTrack is a copy of conv's track; false when there is none.
func arTrack(n *Node, conv string) (resumeTrack, bool) {
	n.ar.mu.Lock()
	defer n.ar.mu.Unlock()
	if t := n.ar.tracks[conv]; t != nil {
		return *t, true
	}
	return resumeTrack{}, false
}

// interrupts keeps every interrupt event a subscriber gets, by conversation.
type interrupts struct {
	mu  sync.Mutex
	evs map[string][]interruptEvent
}

func recordInterrupts(t *testing.T, n *Node) *interrupts {
	t.Helper()
	sub := n.Hub.Subscribe(256)
	t.Cleanup(sub.Close)
	r := &interrupts{evs: map[string][]interruptEvent{}}
	go func() {
		for ev := range sub.Events() {
			var d interruptEvent
			if ev.Type == protocol.EventConversation && json.Unmarshal(ev.Data, &d) == nil && d.Type == eventInterrupt {
				r.mu.Lock()
				r.evs[ev.Conversation] = append(r.evs[ev.Conversation], d)
				r.mu.Unlock()
			}
		}
	}()
	return r
}

// of is what conv got so far that pick takes.
func (r *interrupts) of(conv string, pick func(interruptEvent) bool) []interruptEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []interruptEvent
	for _, e := range r.evs[conv] {
		if pick(e) {
			out = append(out, e)
		}
	}
	return out
}

// wait waits until conv has got count events pick takes, and answers them.
func (r *interrupts) wait(t *testing.T, conv string, count int, pick func(interruptEvent) bool) []interruptEvent {
	t.Helper()
	var got []interruptEvent
	waitFor(t, underLoad, func() bool { got = r.of(conv, pick); return len(got) >= count })
	return got
}

func automatic(e interruptEvent) bool { return e.Auto }

func atLimit(e interruptEvent) bool { return e.Action == "notify" && e.Reason == reasonAutoCap }

// logLine is the first log line with message msg, "" when there is none.
func logLine(logs *syncBuffer, msg string) string {
	for _, l := range strings.Split(logs.String(), "\n") {
		if strings.Contains(l, `"msg":"`+msg+`"`) {
			return l
		}
	}
	return ""
}

// The switch is off by default: a stop the node has seen run is only logged.
func TestAutoResumeOffDoesNothing(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	sawRunning(t, n, fb, "c1")
	reportStop(fb, "c1", midturn("c1", 4))
	time.Sleep(200 * time.Millisecond)
	if sentContinue(fb, "c1") || strings.Contains(strings.Join(fb.opList(), "\n"), "resume ") {
		t.Fatalf("switch off acted: %v", fb.opList())
	}
}

// Switch off, a stopped card is only told to the clients (a private box
// without its words) and logged once by its buttons and length;
// agent.continue presses the card's own Resume.
func TestAutoResumeOffAsksAboutAStoppedCard(t *testing.T) {
	n, logs := startBridgeNodeLogs(t)
	fb := clickingBridge(t, n)
	sub := n.Hub.Subscribe(16)
	defer sub.Close()
	words := "SYNTHETIC-PROVIDER-WORDS the model is overloaded"
	card := Card{ID: "s1", Conversation: "c1", Text: words, Buttons: []string{"Resume"}, Private: true}
	fb.send(BridgeState{Active: "c1", InputReady: true, Focused: true, Glass: true, GlassReady: true, Cards: []Card{card}})
	ev, _ := nextInterrupt(t, sub)
	if ev.Class != "stopped" || ev.Action != "notify" || ev.Auto || ev.Text != "" || ev.CardID != "s1" || strings.Join(ev.Buttons, ",") != "Resume" {
		t.Fatalf("a stopped card reaches the clients without its words: %+v", ev)
	}
	time.Sleep(100 * time.Millisecond)
	if ops := fb.opList(); len(ops) != 0 {
		t.Fatalf("switch off, nothing is pressed or sent unasked: %v", ops)
	}
	res, err := call(t, n, "agent.continue", `{"id":"c1"}`)
	if err != nil || res.(map[string]any)["action"] != "resume" {
		t.Fatalf("continue: %v %v", res, err)
	}
	if opsWith(fb, "click ", `"card_id":"s1"`, `"label":"Resume"`) != 1 || sentContinue(fb, "c1") {
		t.Fatalf("continue presses the card's Resume: %v", fb.opList())
	}
	line := logLine(logs, "stopped card")
	if !strings.Contains(line, `"buttons":["Resume"]`) || !strings.Contains(line, fmt.Sprintf(`"text_len":%d`, utf8.RuneCountInString(words))) || !strings.Contains(line, `"private":true`) {
		t.Fatalf("stopped card line: %s", line)
	}
	if strings.Contains(logs.String(), "SYNTHETIC") {
		t.Fatalf("card words in the log: %s", logs.String())
	}
}

// A mid-turn stop with no Resume button gets 继续, and only after the wait.
func TestAutoResumeSendsContinueForAMidturnStop(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	turnOn(t, n, 40*time.Millisecond)
	sawRunning(t, n, fb, "c1")
	reportStop(fb, "c1", midturn("c1", 4))
	waitFor(t, underLoad, func() bool { return sentContinue(fb, "c1") })
	ops := fb.opList()
	for _, op := range ops {
		if strings.HasPrefix(op, "resume ") || strings.HasPrefix(op, "click ") {
			t.Fatalf("a stop with no Resume button was not a 继续: %v", ops)
		}
	}
}

// A turn Cursor finished with a notice of its own on the answer (the model
// it switched to after a safety filter), as an older script reports it, is
// no stop: nothing is sent and nobody is told. The same notice on a turn
// that did not finish is still one.
func TestAutoResumeLeavesAFinishedTurnWithANotice(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	sub := n.Hub.Subscribe(16)
	defer sub.Close()
	turnOn(t, n, 40*time.Millisecond)
	sawRunning(t, n, fb, "c1")
	kind := 29
	notice := func(status string, steps int) StoppedConv {
		return StoppedConv{
			Conversation: "c1", Status: status, Shape: stopError, Steps: steps, LastAt: time.Now().UnixMilli(),
			Error: &StopError{Kind: &kind, Retryable: true, Detail: "Switched to another model"},
		}
	}
	reportStop(fb, "c1", notice("completed", 6))
	time.Sleep(300 * time.Millisecond)
	if sentContinue(fb, "c1") || opsWith(fb, "resume ", "c1") > 0 {
		t.Fatalf("a finished turn was continued: %v", fb.opList())
	}
	if _, ok := n.stopOf("c1"); ok {
		t.Fatal("a finished turn with a notice is kept as a stop")
	}
	for drained := false; !drained; {
		select {
		case ev := <-sub.Events():
			var d interruptEvent
			if json.Unmarshal(ev.Data, &d) == nil && d.Type == eventInterrupt {
				t.Fatalf("the clients were told of a finished turn: %s", ev.Data)
			}
		default:
			drained = true
		}
	}
	reportStop(fb, "c1", notice("aborted", 7))
	waitFor(t, underLoad, func() bool { return sentContinue(fb, "c1") })
}

// A stop by hand is told at once, with the draft when Cursor put one back,
// and nothing is sent. The switch being off does not hide it.
func TestAutoResumeTellsAHandStopWhileOff(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	sub := n.Hub.Subscribe(16)
	defer sub.Close()
	sawRunning(t, n, fb, "c1")
	reportStop(fb, "c1", StoppedConv{
		Conversation: "c1", Status: "aborted", AbortReason: "user", Shape: stopHand, Steps: 4, LastAt: time.Now().UnixMilli(),
		Error: &StopError{PutBack: true, Restored: "back in the box"},
	})
	ev, _ := nextInterrupt(t, sub)
	if ev.Action != "notify" || ev.Reason != reasonPutBack || ev.Restore != "back in the box" || ev.Auto {
		t.Fatalf("hand put-back %+v", ev)
	}
	time.Sleep(200 * time.Millisecond)
	if sentContinue(fb, "c1") {
		t.Fatalf("a hand stop was continued: %v", fb.opList())
	}
}

// A message Cursor put back into the input box is told to the clients and
// never answered with 继续.
func TestAutoResumeDoesNotContinueAPutBack(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	sub := n.Hub.Subscribe(16)
	defer sub.Close()
	turnOn(t, n, 40*time.Millisecond)
	sawRunning(t, n, fb, "c1")
	reportStop(fb, "c1", StoppedConv{
		Conversation: "c1", Status: "aborted", Shape: stopError, Steps: 3, LastAt: time.Now().UnixMilli(),
		Error: &StopError{PutBack: true, Retryable: true},
	})
	ev, _ := nextInterrupt(t, sub)
	if ev.Action != "notify" || ev.Reason != reasonPutBack || ev.Auto || ev.Text != "没有具体原因" {
		t.Fatalf("put-back %+v", ev)
	}
	time.Sleep(200 * time.Millisecond)
	if sentContinue(fb, "c1") {
		t.Fatalf("put-back was answered with 继续: %v", fb.opList())
	}
}

// A hook that blocked the turn is told to the clients, with the hook's
// sentence, and nothing is sent or pressed.
func TestAutoResumeTellsAHookBlock(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	sub := n.Hub.Subscribe(16)
	defer sub.Close()
	turnOn(t, n, 40*time.Millisecond)
	sawRunning(t, n, fb, "c1")
	kind := 53
	reportStop(fb, "c1", StoppedConv{
		Conversation: "c1", Status: "aborted", Shape: stopError, Steps: 2, LastAt: time.Now().UnixMilli(),
		Error: &StopError{Kind: &kind, Detail: "blocked by the guard", ResumeOnRetry: true, Buttons: []string{"resume"}},
	})
	ev, _ := nextInterrupt(t, sub)
	if ev.Action != "notify" || ev.Reason != reasonHook || ev.Auto || ev.Text != "blocked by the guard" {
		t.Fatalf("hook block %+v", ev)
	}
	time.Sleep(200 * time.Millisecond)
	if sentContinue(fb, "c1") || opsWith(fb, "resume ", "c1") > 0 || opsWith(fb, "click ", "resume") > 0 {
		t.Fatalf("a hook block was retried: %v", fb.opList())
	}
}

// A put-back names the error kind and the short detail Cursor kept.
func TestAutoResumeNamesAPutBack(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	sub := n.Hub.Subscribe(16)
	defer sub.Close()
	turnOn(t, n, 40*time.Millisecond)
	sawRunning(t, n, fb, "c1")
	kind := 2
	reportStop(fb, "c1", StoppedConv{
		Conversation: "c1", Status: "aborted", Shape: stopError, Steps: 1, LastAt: time.Now().UnixMilli(),
		Error: &StopError{Kind: &kind, PutBack: true, Detail: "session expired"},
	})
	ev, _ := nextInterrupt(t, sub)
	if ev.Action != "notify" || ev.Reason != reasonPutBack || ev.Text != "未登录：session expired" || ev.Restore != "" {
		t.Fatalf("named put-back %+v", ev)
	}
}

// A put-back carries the draft Cursor put back, and the log does not.
func TestAutoResumeReturnsAPutBackDraft(t *testing.T) {
	n, logs := startBridgeNodeLogs(t)
	fb := clickingBridge(t, n)
	sub := n.Hub.Subscribe(16)
	defer sub.Close()
	turnOn(t, n, 40*time.Millisecond)
	sawRunning(t, n, fb, "c1")
	reportStop(fb, "c1", StoppedConv{
		Conversation: "c1", Status: "aborted", Shape: stopError, Steps: 1, LastAt: time.Now().UnixMilli(),
		Error: &StopError{PutBack: true, Detail: "session expired", Restored: "PUT-BACK-DRAFT"},
	})
	ev, _ := nextInterrupt(t, sub)
	if ev.Action != "notify" || ev.Reason != reasonPutBack || ev.Restore != "PUT-BACK-DRAFT" {
		t.Fatalf("draft %+v", ev)
	}
	if strings.Contains(logs.String(), "PUT-BACK-DRAFT") {
		t.Fatalf("the draft was logged: %s", logs.String())
	}
}

// Cursor's own Resume is pressed; 继续 is not sent beside it.
func TestAutoResumePressesResumeBeforeContinue(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	turnOn(t, n, 40*time.Millisecond)
	sawRunning(t, n, fb, "c1")
	fb.send(arGlass("c1", false, []RunningConv{}, nil, map[string]string{"c1": "aborted"}))
	fb.show("c1", Card{ID: "s1", Conversation: "c1", Text: "", Buttons: []string{"Resume"}})
	waitFor(t, underLoad, func() bool { return opsWith(fb, "click ", `"card_id":"s1"`, `"label":"Resume"`) > 0 })
	if sentContinue(fb, "c1") {
		t.Fatalf("Resume was skipped for 继续: %v", fb.opList())
	}
}

// An error Cursor would resume itself is the script's resume op, not 继续.
func TestAutoResumeUsesTheResumeOp(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	turnOn(t, n, 40*time.Millisecond)
	sawRunning(t, n, fb, "c1")
	reportStop(fb, "c1", StoppedConv{
		Conversation: "c1", Status: "aborted", Shape: stopError, Steps: 5, LastAt: time.Now().UnixMilli(),
		Error: &StopError{ResumeOnRetry: true, Retryable: true},
	})
	waitFor(t, underLoad, func() bool { return opsWith(fb, "resume ", `"conversation":"c1"`) > 0 })
	if sentContinue(fb, "c1") {
		t.Fatalf("resume op fell through to 继续: %v", fb.opList())
	}
}

// Spec: the waits before the attempts in a row are 10 s, 30 s and 90 s,
// then 5 minutes. Each attempt tells the clients its number and the wait
// before it; at policy.auto_resume_limit attempts the node stops, tells
// them the count after the last attempt, and pushes once.
func TestAutoResumeWaitsThenStopsAtTheLimit(t *testing.T) {
	if a := newAutoResume(); !slices.Equal(a.waits, []time.Duration{10 * time.Second, 30 * time.Second, 90 * time.Second}) || a.slow != 5*time.Minute || a.wait != 0 {
		t.Fatalf("waits %v, then %v; questions skipped after %v", a.waits, a.slow, a.wait)
	}
	var pushes atomic.Int32
	push := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		pushes.Add(1)
		w.WriteHeader(http.StatusCreated)
	}))
	defer push.Close()
	n, logs := startBridgeNodeLogs(t, func(c *config.Node) {
		c.Policy.AutoResumeLimit = 5
		c.Push.Enabled = true
		if _, _, err := webpush.Init(c.VAPIDPath()); err != nil {
			t.Fatal(err)
		}
	})
	n.cf.push.Client = push.Client()
	phone := pairConfirmDevice(t, n, capability.DefaultSet())
	p, a := testKeys(t)
	raw, _ := json.Marshal([]webpush.Subscription{{Device: phone.Device, Endpoint: push.URL + "/ok", P256dh: p, Auth: a}})
	if err := os.WriteFile(n.cfg.PushSubsPath(), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	subs, err := webpush.OpenSubs(n.cfg.PushSubsPath())
	if err != nil {
		t.Fatal(err)
	}
	n.cf.subs = subs

	fb := clickingBridge(t, n)
	rec := recordInterrupts(t, n)
	turnOn(t, n, time.Hour)
	setWaits(n, 160*time.Millisecond, 40*time.Millisecond, 80*time.Millisecond, 120*time.Millisecond)
	sawRunning(t, n, fb, "c1")
	reportStop(fb, "c1", resumable("c1", 5))
	limit := rec.wait(t, "c1", 1, atLimit)[0]
	if limit.Class != "stopped" || limit.CardID != "stop:c1" || limit.Attempt != 5 || limit.Auto {
		t.Fatalf("limit %+v", limit)
	}
	var got []string
	for _, e := range rec.of("c1", func(e interruptEvent) bool { return e.Auto || atLimit(e) }) {
		got = append(got, fmt.Sprintf("%s %d %d", e.Action, e.Attempt, e.WaitMS))
	}
	if want := "resume 1 40,resume 2 80,resume 3 120,resume 4 160,resume 5 160,notify 5 0"; strings.Join(got, ",") != want {
		t.Fatalf("attempts %q, want %q", strings.Join(got, ","), want)
	}
	waitFor(t, underLoad, func() bool { return pushes.Load() == 1 })
	time.Sleep(400 * time.Millisecond)
	if c := opsWith(fb, "resume ", `"conversation":"c1"`); c != 5 || pushes.Load() != 1 || sentContinue(fb, "c1") {
		t.Fatalf("past the limit: %d resumes, %d pushes, ops %v", c, pushes.Load(), fb.opList())
	}
	if !strings.Contains(logs.String(), `"attempt":5,"wait_ms":160`) {
		t.Fatalf("the interrupt line names the attempt and the wait: %s", logs.String())
	}
}

// At most three 继续 in a row: where a fourth would go, the clients are
// told the limit with the count instead.
func TestAutoResumeSendsAtMostThreeContinuesInARow(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	rec := recordInterrupts(t, n)
	turnOn(t, n, 30*time.Millisecond)
	sawRunning(t, n, fb, "c1")
	reportStop(fb, "c1", midturn("c1", 4))
	limit := rec.wait(t, "c1", 1, atLimit)[0]
	time.Sleep(200 * time.Millisecond)
	auto := rec.of("c1", automatic)
	if limit.Attempt != 3 || limit.CardID != "stop:c1" || len(auto) != 3 || auto[2].Action != "continue" || auto[2].Attempt != 3 {
		t.Fatalf("limit %+v after %+v", limit, auto)
	}
	if c := opsWith(fb, "submit ", `"conversation":"c1"`, `"text":"继续"`); c != 3 {
		t.Fatalf("%d 继续: %v", c, fb.opList())
	}
}

// The count starts again when the turn ran on (more messages than the
// attempt itself adds), when it completed, and when a person sends; the
// attempt's own message and an empty answer do not.
func TestAutoResumeCountsAgainAfterProgress(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	rec := recordInterrupts(t, n)
	turnOn(t, n, time.Hour)
	setWaits(n, time.Hour, 30*time.Millisecond, time.Hour, time.Hour)
	sawRunning(t, n, fb, "c1")
	reportStop(fb, "c1", midturn("c1", 4))
	rec.wait(t, "c1", 1, automatic)

	reportStop(fb, "c1", midturn("c1", 6)) // our 继续 and an empty answer
	var tr resumeTrack
	waitFor(t, underLoad, func() bool {
		var ok bool
		tr, ok = arTrack(n, "c1")
		return ok && tr.steps == 6 && !tr.busy
	})
	if tr.attempts != 1 || tr.continues != 1 {
		t.Fatalf("an attempt's own messages counted as progress: %+v", tr)
	}
	reportStop(fb, "c1", midturn("c1", 9))
	if e := rec.wait(t, "c1", 2, automatic)[1]; e.Attempt != 1 || e.WaitMS != 30 {
		t.Fatalf("after progress %+v", e)
	}

	fb.send(arGlass("c1", false, []RunningConv{}, []StoppedConv{}, map[string]string{"c1": "completed"}))
	waitFor(t, underLoad, func() bool { _, ok := arTrack(n, "c1"); return !ok })
	reportStop(fb, "c1", midturn("c1", 12))
	if e := rec.wait(t, "c1", 3, automatic)[2]; e.Attempt != 1 {
		t.Fatalf("after a completed turn %+v", e)
	}

	send(t, n, `{"id":"c1","text":"SYNTHETIC next step"}`)
	if tr, ok := arTrack(n, "c1"); ok {
		t.Fatalf("a person's send leaves the count: %+v", tr)
	}
	reportStop(fb, "c1", midturn("c1", 12))
	if e := rec.wait(t, "c1", 4, automatic)[3]; e.Attempt != 1 {
		t.Fatalf("after a person's send %+v", e)
	}
}

// Spec: per computer at most policy.auto_resume_hourly automatic actions an
// hour; past it the attempt waits, with one log line, until the hour has
// passed.
func TestAutoResumeHoldsAtTheHourlyCap(t *testing.T) {
	clock := &testClock{}
	n, logs := startBridgeNodeWith(t, Options{Now: clock.Now}, func(c *config.Node) { c.Policy.AutoResumeHourly = 2 })
	fb := clickingBridge(t, n)
	rec := recordInterrupts(t, n)
	turnOn(t, n, 30*time.Millisecond)
	sawRunning(t, n, fb, "c1")
	reportStop(fb, "c1", resumable("c1", 5))
	rec.wait(t, "c1", 2, automatic)
	const held = `"msg":"auto-resume held by the hourly cap"`
	waitFor(t, underLoad, func() bool { return strings.Contains(logs.String(), held) })
	time.Sleep(300 * time.Millisecond)
	if got, lines := len(rec.of("c1", automatic)), strings.Count(logs.String(), held); got != 2 || lines != 1 {
		t.Fatalf("past the cap: %d attempts, %d log lines", got, lines)
	}
	if st := n.policyStatus(); st.Recoveries24h != 2 {
		t.Fatalf("status %+v", st)
	}
	clock.Skip(time.Hour)
	if e := rec.wait(t, "c1", 4, automatic); e[2].Attempt != 3 || e[3].Attempt != 4 {
		t.Fatalf("after the hour %+v", e[2:])
	}
	waitFor(t, underLoad, func() bool { return strings.Count(logs.String(), held) == 2 })
	time.Sleep(300 * time.Millisecond)
	if got := len(rec.of("c1", automatic)); got != 4 {
		t.Fatalf("past the cap again: %d attempts", got)
	}
	if st := n.policyStatus(); st.Recoveries24h != 4 {
		t.Fatalf("status %+v", st)
	}
}

// Nothing is done while a conversation runs, waits on a question or an
// approval, or has a task running in the background, nor for a subagent
// in front; what was still going on is recovered once it stops.
func TestAutoResumeLeavesWhatIsStillGoingOn(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	turnOn(t, n, 30*time.Millisecond)
	convs := []string{"c-run", "c-ask", "c-appr", "c-bg", "c-sub"}
	running, statuses := []RunningConv{}, map[string]string{}
	for _, c := range convs {
		running = append(running, RunningConv{Conversation: c})
		statuses[c] = "generating"
	}
	fb.send(arGlass("c-front", false, running, nil, statuses))
	waitFor(t, underLoad, func() bool { return !slices.ContainsFunc(convs, func(c string) bool { return !n.ranRecently(c) }) })
	report := func(over bool) {
		bg := midturn("c-bg", 3)
		bg.Background = !over
		run := []RunningConv{{Conversation: "c-run"}}
		statuses := map[string]string{"c-run": "generating", "c-ask": "aborted", "c-appr": "aborted", "c-bg": "aborted", "c-sub": "aborted"}
		if over {
			run, statuses["c-run"] = []RunningConv{}, "aborted"
		}
		st := arGlass("c-sub", false, run, []StoppedConv{midturn("c-ask", 3), midturn("c-appr", 3), bg}, statuses)
		st.ActiveSubagent = true
		st.Asks = []CursorAsk{sampleAsk("c-ask", "call-1", false)}
		st.Cards = []Card{
			{ID: "s-run", Conversation: "c-run", Buttons: []string{"Resume"}},
			{ID: "s-sub", Buttons: []string{"Resume"}},
			{ID: "a-appr", Conversation: "c-appr", Text: approvalCard.Text, Buttons: approvalCard.Buttons},
		}
		fb.send(st)
	}
	report(false)
	time.Sleep(300 * time.Millisecond)
	if ops := fb.opList(); len(ops) != 0 {
		t.Fatalf("acted on what is still going on: %v", ops)
	}
	report(true)
	waitFor(t, underLoad, func() bool { return opsWith(fb, "click ", `"card_id":"s-run"`) > 0 && sentContinue(fb, "c-bg") })
	time.Sleep(200 * time.Millisecond)
	if sentContinue(fb, "c-ask") || sentContinue(fb, "c-appr") || opsWith(fb, "click ", `"card_id":"s-sub"`) > 0 || opsWith(fb, "click ", `"card_id":"a-appr"`) > 0 {
		t.Fatalf("acted on a question, an approval or a subagent: %v", fb.opList())
	}
}

// A plan or account error is told to the clients and left to a person.
func TestAutoResumeLeavesQuota(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	sub := n.Hub.Subscribe(16)
	defer sub.Close()
	turnOn(t, n, 40*time.Millisecond)
	sawRunning(t, n, fb, "c1")
	kind := 7
	reportStop(fb, "c1", StoppedConv{
		Conversation: "c1", Status: "aborted", Shape: stopError, Steps: 2, LastAt: time.Now().UnixMilli(),
		Error: &StopError{Kind: &kind, ResumeOnRetry: true, Retryable: true},
	})
	ev, _ := nextInterrupt(t, sub)
	if ev.Action != "notify" || ev.Class != adapters.ClassQuota || ev.Reason != reasonAccount || ev.Text != "频率到了上限" || ev.Restore != "" || ev.Auto {
		t.Fatalf("quota %+v", ev)
	}
	time.Sleep(200 * time.Millisecond)
	if sentContinue(fb, "c1") || strings.Contains(strings.Join(fb.opList(), "\n"), "resume ") {
		t.Fatalf("a quota error was recovered: %v", fb.opList())
	}
}

// A Free-plan stop is not a quota stop. 继续 waits until the stored plan
// leaves free, and nothing goes out on the failure itself.
func TestAutoResumeRetriesAFreePlanWhenItReturns(t *testing.T) {
	if a := newAutoResume(); a.freeWatch != 60*time.Second || a.freeFallback != 15*time.Minute {
		t.Fatalf("free watch %s fallback %s", a.freeWatch, a.freeFallback)
	}
	n, logs := startBridgeNodeLogs(t)
	fb := clickingBridge(t, n)
	rec := recordInterrupts(t, n)
	turnOn(t, n, time.Hour)
	var plan atomic.Value
	plan.Store("free")
	n.ar.mu.Lock()
	n.ar.freeWatch = 200 * time.Millisecond
	n.ar.freeFallback = time.Hour
	n.ar.planRead = func(context.Context) (string, bool) {
		return plan.Load().(string), true
	}
	n.ar.mu.Unlock()
	sawRunning(t, n, fb, "c1")
	kind := 67
	reportStop(fb, "c1", StoppedConv{
		Conversation: "c1", Status: "aborted", Shape: stopError, Steps: 2, LastAt: time.Now().UnixMilli(),
		Error: &StopError{Kind: &kind, Detail: "Model unavailable on Free SYNTHETIC-FREE-TITLE", ResumeOnRetry: true, Retryable: true},
	})
	waitFor(t, underLoad, func() bool { return strings.Contains(logs.String(), `"signal":"watch"`) })
	time.Sleep(50 * time.Millisecond)
	if sentContinue(fb, "c1") {
		t.Fatal("sent before the plan returned")
	}
	plan.Store("pro")
	ev := rec.wait(t, "c1", 1, automatic)[0]
	if ev.Action != "continue" || ev.Class != adapters.ClassStopped || !ev.Auto || ev.WaitMS != 200 || ev.Text != "" {
		t.Fatalf("%+v", ev)
	}
	if opsWith(fb, "resume ") > 0 || len(rec.of("c1", func(e interruptEvent) bool { return e.Reason == reasonAccount })) != 0 {
		t.Fatalf("resume or quota: %v", fb.opList())
	}
	if strings.Contains(logs.String(), "SYNTHETIC-FREE-TITLE") || strings.Contains(ev.Text, "SYNTHETIC-FREE-TITLE") {
		t.Fatal("the server text was logged or sent")
	}
	time.Sleep(300 * time.Millisecond)
	if opsWith(fb, "", `"text":"继续"`) != 1 {
		t.Fatalf("continues %v", fb.opList())
	}
}

// A plan that stays free is not a fallback: nothing is sent.
func TestAutoResumeLeavesAFreePlanThatStaysFree(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	turnOn(t, n, time.Hour)
	n.ar.mu.Lock()
	n.ar.freeWatch = 20 * time.Millisecond
	n.ar.freeFallback = 30 * time.Millisecond
	n.ar.planRead = func(context.Context) (string, bool) { return "free", true }
	n.ar.mu.Unlock()
	sawRunning(t, n, fb, "c1")
	kind := 67
	reportStop(fb, "c1", StoppedConv{
		Conversation: "c1", Status: "aborted", Shape: stopError, Steps: 2, LastAt: time.Now().UnixMilli(),
		Error: &StopError{Kind: &kind, Detail: "Model unavailable on Free", ResumeOnRetry: true},
	})
	time.Sleep(200 * time.Millisecond)
	if sentContinue(fb, "c1") || strings.Contains(strings.Join(fb.opList(), "\n"), "resume ") {
		t.Fatalf("a plan that stayed free was continued: %v", fb.opList())
	}
}

// A maintenance hold skips the plan database. The stop is not continued
// while the plan stays unknown.
func TestAutoResumeTreatsThePlanAsUnknownWhileHeld(t *testing.T) {
	n, logs := startBridgeNodeLogs(t)
	fb := clickingBridge(t, n)
	turnOn(t, n, time.Hour)
	var reads atomic.Int32
	n.ar.mu.Lock()
	n.ar.freeWatch = 20 * time.Millisecond
	n.ar.freeFallback = time.Hour
	n.ar.planRead = func(context.Context) (string, bool) {
		reads.Add(1)
		return "free", true
	}
	n.ar.mu.Unlock()
	hold, err := cursorhold.New(n.now(), time.Hour, "vacuum")
	if err != nil {
		t.Fatal(err)
	}
	n.mu.Lock()
	n.cursorHold = hold
	n.mu.Unlock()
	sawRunning(t, n, fb, "c1")
	kind := 67
	reportStop(fb, "c1", StoppedConv{
		Conversation: "c1", Status: "aborted", Shape: stopError, Steps: 2, LastAt: time.Now().UnixMilli(),
		Error: &StopError{Kind: &kind, Detail: "Model unavailable on Free"},
	})
	waitFor(t, underLoad, func() bool { return strings.Contains(logs.String(), `"signal":"watch"`) })
	time.Sleep(80 * time.Millisecond)
	if reads.Load() != 0 || strings.Contains(logs.String(), `"plan":"free"`) || !strings.Contains(logs.String(), `"plan":""`) {
		t.Fatalf("reads %d log %s", reads.Load(), logs.String())
	}
	if sentContinue(fb, "c1") {
		t.Fatal("sent while the plan was unknown")
	}
}

// An unpaid invoice is told as a billing problem and is not resumed.
func TestAutoResumeTellsAnUnpaidInvoice(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	sub := n.Hub.Subscribe(16)
	defer sub.Close()
	turnOn(t, n, 40*time.Millisecond)
	sawRunning(t, n, fb, "c1")
	kind := 41
	reportStop(fb, "c1", StoppedConv{
		Conversation: "c1", Status: "aborted", Shape: stopError, Steps: 2, LastAt: time.Now().UnixMilli(),
		Error: &StopError{Kind: &kind, Detail: "You have an unpaid invoice", ResumeOnRetry: true, PutBack: true, Restored: "try again later"},
	})
	ev, _ := nextInterrupt(t, sub)
	if ev.Action != "notify" || ev.Class != adapters.ClassBilling || ev.Reason != reasonPutBack || ev.Text != "资源用尽：You have an unpaid invoice" || ev.Restore != "try again later" {
		t.Fatalf("unpaid %+v", ev)
	}
	time.Sleep(200 * time.Millisecond)
	if sentContinue(fb, "c1") || strings.Contains(strings.Join(fb.opList(), "\n"), "resume ") {
		t.Fatalf("an unpaid invoice was recovered: %v", fb.opList())
	}
}

// A stop by hand never reaches the engine: the node drops that abort reason.
func TestAutoResumeIgnoresAStopByHand(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	turnOn(t, n, 40*time.Millisecond)
	sawRunning(t, n, fb, "c1")
	s := midturn("c1", 4)
	s.AbortReason = "user"
	reportStop(fb, "c1", s)
	time.Sleep(200 * time.Millisecond)
	if sentContinue(fb, "c1") {
		t.Fatalf("a stop by hand was continued: %v", fb.opList())
	}
}

// A stop of a conversation this node has not seen run is left alone.
func TestAutoResumeIgnoresWhatItNeverSawRun(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	turnOn(t, n, 40*time.Millisecond)
	reportStop(fb, "c1", midturn("c1", 4))
	time.Sleep(200 * time.Millisecond)
	if sentContinue(fb, "c1") {
		t.Fatalf("an unseen conversation was continued: %v", fb.opList())
	}
}

// A conversation that ran while another was in front is still continued.
func TestAutoResumeContinuesOneThatRanOutOfFront(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	turnOn(t, n, 40*time.Millisecond)
	fb.send(arGlass("c-front", true, []RunningConv{{Conversation: "c-front"}, {Conversation: "c-back"}}, nil, map[string]string{"c-front": "generating", "c-back": "generating"}))
	waitFor(t, underLoad, func() bool { return n.ranRecently("c-back") })
	fb.send(arGlass("c-front", true, []RunningConv{{Conversation: "c-front"}}, []StoppedConv{midturn("c-back", 6)}, map[string]string{"c-front": "generating", "c-back": "aborted"}))
	waitFor(t, underLoad, func() bool { return sentContinue(fb, "c-back") })
	if sentContinue(fb, "c-front") {
		t.Fatalf("the conversation still running was continued: %v", fb.opList())
	}
}

func sampleAsk(conv, call string, sub bool) CursorAsk {
	return CursorAsk{
		Conversation: conv, ToolCallID: call, Subagent: sub,
		Questions: []AskQuestion{{ID: "q1", Prompt: "synthetic question", Options: []AskOption{{ID: "o1", Label: "A"}}}},
	}
}

func skipped(fb *fakeBridge, conv, call string) bool {
	for _, op := range fb.opList() {
		if strings.Contains(op, "answer_question ") && strings.Contains(op, `"skip":true`) && strings.Contains(op, conv) && strings.Contains(op, call) {
			return true
		}
	}
	return false
}

// An unanswered question is skipped once, after the wait, and the clients
// are told. A subagent's question is not, nor an approval, and the same
// question is not skipped again.
func TestAutoResumeSkipsAQuestionOnce(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	rec := recordInterrupts(t, n)
	turnOn(t, n, time.Hour)
	n.ar.mu.Lock()
	n.ar.wait = 40 * time.Millisecond
	n.ar.mu.Unlock()
	st := arGlass("c1", false, nil, nil, map[string]string{"c1": "generating"})
	st.Asks = []CursorAsk{sampleAsk("c1", "call-1", false), sampleAsk("c-sub", "call-sub", true)}
	st.Cards = []Card{{ID: "a1", Conversation: "c2", Text: approvalCard.Text, Buttons: approvalCard.Buttons}}
	fb.send(st)
	waitFor(t, underLoad, func() bool { return skipped(fb, "c1", "call-1") })
	if e := rec.wait(t, "c1", 1, automatic)[0]; e.Class != askClass || e.Action != actionSkip || e.CardID != "ask:call-1" || e.WaitMS != 40 {
		t.Fatalf("skip event %+v", e)
	}
	if skipped(fb, "c-sub", "call-sub") {
		t.Fatalf("a subagent question was skipped: %v", fb.opList())
	}
	gone := arGlass("c1", false, nil, nil, map[string]string{"c1": "generating"})
	fb.send(gone)
	fb.send(st)
	time.Sleep(200 * time.Millisecond)
	nSkip := 0
	for _, op := range fb.opList() {
		if strings.Contains(op, "answer_question ") && strings.Contains(op, `"skip":true`) {
			nSkip++
		}
	}
	if nSkip != 1 || len(clicks(fb)) != 0 {
		t.Fatalf("the question was skipped %d times: %v", nSkip, fb.opList())
	}
}

// The switch off does not skip a question.
func TestAutoResumeOffDoesNotSkipAQuestion(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	n.ar.mu.Lock()
	n.ar.wait = 40 * time.Millisecond
	n.ar.mu.Unlock()
	st := arGlass("c1", false, nil, nil, map[string]string{"c1": "generating"})
	st.Asks = []CursorAsk{sampleAsk("c1", "call-1", false)}
	fb.send(st)
	time.Sleep(200 * time.Millisecond)
	if skipped(fb, "c1", "call-1") {
		t.Fatalf("switch off skipped a question: %v", fb.opList())
	}
}

// Turning the switch off cancels the waits that have not ended: neither
// the attempt nor the question skip follows.
func TestAutoResumeOffCancelsAPendingAttempt(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	turnOn(t, n, 300*time.Millisecond)
	n.ar.mu.Lock()
	n.ar.wait = 300 * time.Millisecond
	n.ar.mu.Unlock()
	sawRunning(t, n, fb, "c1")
	st := arGlass("c1", false, []RunningConv{}, []StoppedConv{midturn("c1", 4)}, map[string]string{"c1": "aborted"})
	st.Asks = []CursorAsk{sampleAsk("c2", "call-1", false)}
	fb.send(st)
	waitFor(t, underLoad, func() bool {
		n.ar.mu.Lock()
		defer n.ar.mu.Unlock()
		tr := n.ar.tracks["c1"]
		return tr != nil && tr.timer != nil && len(n.ar.asks) == 1
	})
	if _, err := n.policySet(context.Background(), Caller{}, json.RawMessage(`{"auto_resume":false}`)); err != nil {
		t.Fatal(err)
	}
	if tr, ok := arTrack(n, "c1"); ok {
		t.Fatalf("a track outlived the switch: %+v", tr)
	}
	time.Sleep(500 * time.Millisecond)
	if sentContinue(fb, "c1") || skipped(fb, "c2", "call-1") {
		t.Fatalf("a cancelled wait still acted: %v", fb.opList())
	}
}

// Each stop a window reports is logged once, switch off or on: its shape,
// Cursor's status and abort reason, the error's kind and code and whether
// the kind is about the plan, never any text. An entry that is not plain
// words is not taken at all.
func TestAutoResumeLogsAStopOnceWithoutText(t *testing.T) {
	n, logs := startBridgeNodeLogs(t)
	fb := clickingBridge(t, n)
	kind := 57
	s := StoppedConv{
		Conversation: "c1", Status: "aborted", AbortReason: "error", Shape: stopError, Steps: 7, LastAt: time.Now().UnixMilli(),
		Error: &StopError{Kind: &kind, Code: "unavailable", Retryable: true, ResumeOnRetry: true, Buttons: []string{"resume"}},
	}
	bad := midturn("c2", 3)
	bad.Status = "SYNTHETIC words someone wrote"
	fb.send(arGlass("c-front", false, []RunningConv{}, []StoppedConv{s, bad}, nil))
	fb.send(arGlass("c-front", false, []RunningConv{}, []StoppedConv{s, bad}, nil))
	fb.send(arGlass("c-front", false, []RunningConv{}, []StoppedConv{s, bad, midturn("c3", 2)}, nil))
	waitFor(t, underLoad, func() bool { return strings.Contains(logs.String(), `"conversation":"c3"`) })
	var lines []string
	for _, l := range strings.Split(logs.String(), "\n") {
		if strings.Contains(l, `"msg":"cursor stop"`) && strings.Contains(l, `"conversation":"c1"`) {
			lines = append(lines, l)
		}
	}
	if len(lines) != 1 {
		t.Fatalf("a stop is logged once: %q", lines)
	}
	for _, want := range []string{`"shape":"error"`, `"status":"aborted"`, `"abort_reason":"error"`, `"kind":"PROVIDER_ERROR"`, `"code":"unavailable"`, `"quota":false`, `"steps":7`} {
		if !strings.Contains(lines[0], want) {
			t.Fatalf("stop line lacks %s: %s", want, lines[0])
		}
	}
	if strings.Contains(logs.String(), "SYNTHETIC") || strings.Contains(logs.String(), `"conversation":"c2"`) {
		t.Fatalf("an entry that is not plain words was taken: %s", logs.String())
	}
}

// A row of a conversation a window has loaded shows the status the window
// holds, so a turn that ended normally stops showing a stored "aborted";
// a row no window has loaded keeps the stored status.
func TestCursorRowShowsTheStatusAWindowHolds(t *testing.T) {
	n := startBridgeNode(t)
	n.SetHistory(&fakeHistory{list: []db.Conversation{
		{ID: "c1", Title: "Loaded", UpdatedAt: 2, Status: "aborted"},
		{ID: "c2", Title: "Not loaded", UpdatedAt: 1, Status: "aborted"},
	}})
	fb := clickingBridge(t, n)
	fb.send(arGlass("c-front", false, []RunningConv{}, []StoppedConv{}, map[string]string{"c1": "completed"}))
	waitFor(t, underLoad, func() bool { return rowOf(t, n, "c1").Status == "completed" })
	if row := rowOf(t, n, "c2"); row.Status != "aborted" {
		t.Fatalf("a row no window has loaded: %+v", row)
	}
}

// Only a put-back keeps the draft, and only when it fits.
func TestStoppedKeepsOnlyAPutBackDraft(t *testing.T) {
	long := strings.Repeat("x", queue.MaxText+1)
	list := []StoppedConv{
		{Conversation: "c-back", Status: "aborted", Shape: stopError, Steps: 1, LastAt: 1, Error: &StopError{PutBack: true, Restored: "hello"}},
		{Conversation: "c-err", Status: "aborted", Shape: stopError, Steps: 1, LastAt: 1, Error: &StopError{Restored: "not this"}},
		{Conversation: "c-long", Status: "aborted", Shape: stopError, Steps: 1, LastAt: 1, Error: &StopError{PutBack: true, Restored: long}},
	}
	got := stoppedOf(BridgeState{Stopped: &list})
	if len(got) != 3 || got[0].Error == nil || got[1].Error == nil || got[2].Error == nil {
		t.Fatalf("%d stops", len(got))
	}
	if got[0].Error.Restored != "hello" || got[1].Error.Restored != "" || got[2].Error.Restored != "" || got[0].LastAt <= 0 {
		t.Fatalf("%q %q %q", got[0].Error.Restored, got[1].Error.Restored, got[2].Error.Restored)
	}
}
