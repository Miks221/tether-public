package node

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/adapters"
	moltenspec "github.com/Miks221/tether-public/internal/cursor/adapters/v3_32_24/molten"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc/rpctest"
	"github.com/Miks221/tether-public/internal/cursor/moltendb/moltentest"
	"github.com/Miks221/tether-public/internal/cursorhold"
)

const freeMarker = "SYNTHETIC-FREE-TITLE"

// resumeEnv is one Molten conversation on a fake daemon, with a plan and a
// catalog the test can change. Nothing here dials a real Cursor.
type resumeEnv struct {
	t    *testing.T
	f    *moltenFixture
	d    *rpctest.Daemon
	logs *syncBuffer
	rec  *interrupts
	spec adapters.Bundle

	mu        sync.Mutex
	plan      string
	planOK    bool
	planReads int
	models    []string
	updated   int64
	kind      string
}

func newResumeEnv(t *testing.T, opt Options, mods ...func(*config.Node)) *resumeEnv {
	t.Helper()
	logs := &syncBuffer{}
	opt.Logger = slog.New(slog.NewJSONHandler(logs, nil))
	home := shortHome(t)
	user, setUser := moltenUserData(t)
	n := newMoltenNode(t, home, opt, append([]func(*config.Node){setUser}, mods...)...)
	f := moltenFixtureOf(t, n, home, user)
	d := f.daemon()
	e := &resumeEnv{
		t: t, f: f, d: d, logs: logs, spec: moltenspec.Spec(),
		plan: "pro", planOK: true, models: []string{"grok-4.7"}, updated: 1_700_000_000_000,
	}
	n.ar.mu.Lock()
	n.ar.planRead = func(context.Context) (string, bool) {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.planReads++
		return e.plan, e.planOK
	}
	n.ar.mu.Unlock()
	d.On(rpc.AttachSession(), func(call rpctest.Call) rpctest.Reply {
		body := decodeBody(t, call.Body)
		if _, ok := body["lastEventId"]; ok {
			return rpctest.Reply{Frames: []any{
				map[string]any{"eventId": "20", "turnStarted": map[string]any{}},
			}}
		}
		return rpctest.Reply{Frames: []any{
			map[string]any{
				"eventId": "11",
				"turnSettled": map[string]any{
					"turnId": "turn-a", "outcome": e.spec.Enums.OutcomeFailed, "error": e.settledError(),
				},
			},
		}}
	})
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return moltenLanded("turn-a", "turn-a") })
	d.On(rpc.ListModels(), func(rpctest.Call) rpctest.Reply { return rpctest.Reply{Body: e.catalog()} })
	f.cur.run(true)
	f.write(moltentest.Native("mol1"))
	onSessions(d, e.row(e.spec.Enums.SessionIdle, ""))
	f.step()
	if r, why := n.moltenRoute(context.Background(), "mol1"); r != routeMolten {
		t.Fatalf("route %v (%s)", r, why)
	}
	e.rec = recordInterrupts(t, n)
	return e
}

func (e *resumeEnv) on(wait time.Duration) { turnOn(e.t, e.f.n, wait) }

func (e *resumeEnv) freeEvery(watch, fallback time.Duration) {
	e.f.n.ar.mu.Lock()
	e.f.n.ar.freeWatch = watch
	e.f.n.ar.freeFallback = fallback
	e.f.n.ar.mu.Unlock()
}

func (e *resumeEnv) setPlan(plan string, ok bool) {
	e.mu.Lock()
	e.plan, e.planOK = plan, ok
	e.mu.Unlock()
}

func (e *resumeEnv) setModels(ids ...string) {
	e.mu.Lock()
	e.models = append([]string(nil), ids...)
	e.mu.Unlock()
}

func (e *resumeEnv) setKind(kind string) {
	e.mu.Lock()
	e.kind = kind
	e.mu.Unlock()
}

func (e *resumeEnv) reads() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.planReads
}

func (e *resumeEnv) settledError() map[string]any {
	e.mu.Lock()
	kind := e.kind
	e.mu.Unlock()
	switch kind {
	case "free":
		return map[string]any{
			"kind": "ActionRequiredError", "action": "upgrade", "connectCode": "resource_exhausted",
			"title": "Model unavailable on Free " + freeMarker, "detail": "Free includes a smaller set",
		}
	case "login":
		return map[string]any{"kind": "ActionRequiredError", "action": "login", "title": "sign in"}
	case "payment":
		return map[string]any{"kind": "ActionRequiredError", "action": "payment", "title": "pay"}
	default:
		return map[string]any{"kind": "RetriableError", "isRetryable": true, "detail": "temporary"}
	}
}

func (e *resumeEnv) catalog() map[string]any {
	m := e.spec.Models
	e.mu.Lock()
	ids := append([]string(nil), e.models...)
	e.mu.Unlock()
	rows := make([]any, 0, len(ids))
	for _, id := range ids {
		rows = append(rows, map[string]any{m.ID: id, m.Name: id})
	}
	return map[string]any{m.Models: rows}
}

func (e *resumeEnv) row(status, outcome string) map[string]any {
	b := e.spec.List
	e.mu.Lock()
	up := e.updated
	e.mu.Unlock()
	kv := []any{b.UpdatedAt, up, b.Model, "grok-4.7"}
	if outcome != "" {
		kv = append(kv, b.LastOutcome, outcome)
	}
	return daemonRow("mol1", status, kv...)
}

func (e *resumeEnv) show(status, outcome string) {
	onSessions(e.d, e.row(status, outcome))
	e.f.step()
}

func (e *resumeEnv) showRows(rows ...map[string]any) {
	onSessions(e.d, rows...)
	e.f.step()
}

func (e *resumeEnv) run() { e.show(e.spec.Enums.SessionRunning, "") }

func (e *resumeEnv) fail() {
	e.mu.Lock()
	e.updated += 1000
	e.mu.Unlock()
	e.show(e.spec.Enums.SessionIdle, e.spec.Enums.OutcomeFailed)
}

func (e *resumeEnv) texts() []string {
	s := e.spec.Send
	var out []string
	for _, c := range e.d.CallsTo(rpc.SendMessage()) {
		body := decodeBody(e.t, c.Body)
		if text, ok := body[s.Text].(string); ok {
			out = append(out, text)
		}
	}
	return out
}

func (e *resumeEnv) continues() int {
	n := 0
	for _, text := range e.texts() {
		if text == continueText {
			n++
		}
	}
	return n
}

func (e *resumeEnv) waitContinues(n int) {
	e.t.Helper()
	waitFor(e.t, underLoad, func() bool { return e.continues() >= n })
}

func moltenTracked(n *Node, id string) bool {
	n.ar.mu.Lock()
	defer n.ar.mu.Unlock()
	return n.ar.molten[id] != nil
}

func TestClassifyMolten(t *testing.T) {
	if a := newAutoResume(); a.freeWatch != 60*time.Second || a.freeFallback != 15*time.Minute {
		t.Fatalf("free watch %s fallback %s", a.freeWatch, a.freeFallback)
	}
	failed := moltenspec.Spec().Enums.OutcomeFailed
	free := &rpc.TurnError{
		Kind: "ActionRequiredError", Action: "upgrade", ConnectCode: "resource_exhausted",
		Title: "Model unavailable on Free", Detail: "Free includes tools",
	}
	lane, class, _, action, code, _ := classifyMolten(&rpc.TurnSettled{Outcome: failed, Err: free}, failed)
	if lane != moltenLaneSlow || class != "" || action != "upgrade" || code != "resource_exhausted" {
		t.Fatalf("free %s %s %s %s", lane, class, action, code)
	}
	detailOnly := &rpc.TurnError{Kind: "ActionRequiredError", ConnectCode: "resource_exhausted", Detail: "Free includes this model"}
	if lane, _, _, _, _, _ = classifyMolten(&rpc.TurnSettled{Err: detailOnly}, failed); lane != moltenLaneSlow {
		t.Fatalf("detail %s", lane)
	}
	cases := []struct {
		name  string
		st    *rpc.TurnSettled
		lane  string
		class string
	}{
		{"retriable", &rpc.TurnSettled{Outcome: failed, Err: &rpc.TurnError{Kind: "RetriableError"}}, moltenLaneNormal, ""},
		{"retryable flag", &rpc.TurnSettled{Err: &rpc.TurnError{Kind: "ActionRequiredError", Retryable: true}}, moltenLaneNormal, ""},
		{"payment", &rpc.TurnSettled{Outcome: failed, Err: &rpc.TurnError{Kind: "ActionRequiredError", Action: "payment"}}, moltenLaneNotify, adapters.ClassQuota},
		{"upgrade", &rpc.TurnSettled{Outcome: failed, Err: &rpc.TurnError{Action: "upgrade"}}, moltenLaneNotify, adapters.ClassQuota},
		{"exhausted", &rpc.TurnSettled{Outcome: failed, Err: &rpc.TurnError{ConnectCode: "resource_exhausted", Title: "busy"}}, moltenLaneNotify, adapters.ClassQuota},
		{"login", &rpc.TurnSettled{Outcome: failed, Err: &rpc.TurnError{Action: "login"}}, moltenLaneNotify, adapters.ClassStopped},
		{"config", &rpc.TurnSettled{Outcome: failed, Err: &rpc.TurnError{Action: "config"}}, moltenLaneNotify, adapters.ClassStopped},
		{"proxy", &rpc.TurnSettled{Outcome: failed, Err: &rpc.TurnError{Action: "proxy_sign_in"}}, moltenLaneNotify, adapters.ClassStopped},
		{"non-retriable", &rpc.TurnSettled{Outcome: failed, Err: &rpc.TurnError{Kind: "NonRetriableError"}}, moltenLaneNotify, adapters.ClassStopped},
		{"no error", &rpc.TurnSettled{Outcome: failed}, moltenLaneNotify, adapters.ClassStopped},
		{"nil", nil, moltenLaneNotify, adapters.ClassStopped},
		{"other outcome", &rpc.TurnSettled{Outcome: "AGENT_HOST_TURN_OUTCOME_COMPLETED", Err: &rpc.TurnError{Kind: "RetriableError", Retryable: true}}, moltenLaneSkip, ""},
	}
	for _, tc := range cases {
		lane, class, _, _, _, _ := classifyMolten(tc.st, failed)
		if lane != tc.lane || class != tc.class {
			t.Fatalf("%s: %s %s", tc.name, lane, class)
		}
	}
}

func TestMoltenAutoResumeContinuesARetriableFailure(t *testing.T) {
	e := newResumeEnv(t, Options{})
	e.on(40 * time.Millisecond)
	e.run()
	e.fail()
	ev := e.rec.wait(t, "mol1", 1, automatic)[0]
	if ev.Action != "continue" || ev.Class != adapters.ClassStopped || ev.Attempt != 1 || ev.WaitMS != 40 || ev.Text != "" {
		t.Fatalf("%+v", ev)
	}
	if e.continues() != 1 {
		t.Fatalf("continues %d", e.continues())
	}
	time.Sleep(120 * time.Millisecond)
	if e.continues() != 1 {
		t.Fatalf("continues %d", e.continues())
	}
}

func TestMoltenAutoResumeSendsOnceWhenThePlanReturns(t *testing.T) {
	e := newResumeEnv(t, Options{})
	e.on(time.Hour)
	e.freeEvery(200*time.Millisecond, time.Hour)
	e.setPlan("free", true)
	e.setKind("free")
	e.run()
	e.fail()
	waitFor(t, underLoad, func() bool { return strings.Contains(e.logs.String(), `"signal":"watch"`) })
	time.Sleep(50 * time.Millisecond)
	if e.continues() != 0 {
		t.Fatal("sent before the plan returned")
	}
	e.setPlan("pro", true)
	ev := e.rec.wait(t, "mol1", 1, automatic)[0]
	if ev.Action != "continue" || ev.Class != adapters.ClassStopped || ev.Attempt != 1 || ev.WaitMS != 200 || ev.Text != "" {
		t.Fatalf("%+v", ev)
	}
	if e.continues() != 1 {
		t.Fatalf("continues %d", e.continues())
	}
	log := e.logs.String()
	if strings.Contains(log, freeMarker) || !strings.Contains(log, `"signal":"plan"`) || !strings.Contains(log, `"connect_code":"resource_exhausted"`) || !strings.Contains(log, `"lane":"slow"`) {
		t.Fatalf("log %s", log)
	}
	time.Sleep(300 * time.Millisecond)
	if e.continues() != 1 {
		t.Fatalf("continues %d", e.continues())
	}
	e.setPlan("free", true)
	e.run()
	e.show(e.spec.Enums.SessionIdle, e.spec.Enums.OutcomeCompleted)
	waitFor(t, underLoad, func() bool { return !moltenTracked(e.f.n, "mol1") })
	e.run()
	e.fail()
	waitFor(t, underLoad, func() bool { return strings.Count(e.logs.String(), `"signal":"watch"`) >= 2 })
	e.setPlan("pro", true)
	evs := e.rec.wait(t, "mol1", 2, automatic)
	if evs[1].Attempt != 1 || e.continues() != 2 {
		t.Fatalf("attempt %+v continues %d", evs[1], e.continues())
	}
}

func TestMoltenAutoResumeSendsWhenTheModelReturns(t *testing.T) {
	e := newResumeEnv(t, Options{})
	e.on(time.Hour)
	e.freeEvery(200*time.Millisecond, time.Hour)
	e.setPlan("", false)
	e.setModels()
	e.setKind("free")
	e.run()
	e.fail()
	waitFor(t, underLoad, func() bool { return strings.Contains(e.logs.String(), `"signal":"watch"`) })
	time.Sleep(50 * time.Millisecond)
	if e.continues() != 0 {
		t.Fatal("sent before the model returned")
	}
	e.setModels("grok-4.7")
	e.waitContinues(1)
	if !strings.Contains(e.logs.String(), `"signal":"catalog"`) || strings.Contains(e.logs.String(), freeMarker) {
		t.Fatalf("log %s", e.logs.String())
	}
	time.Sleep(300 * time.Millisecond)
	if e.continues() != 1 {
		t.Fatalf("continues %d", e.continues())
	}
}

func TestMoltenAutoResumeFallsBackWhenTheDropIsNeverSeen(t *testing.T) {
	e := newResumeEnv(t, Options{})
	e.on(time.Hour)
	e.freeEvery(20*time.Millisecond, 120*time.Millisecond)
	e.setKind("free")
	e.run()
	e.fail()
	waitFor(t, underLoad, func() bool { return strings.Contains(e.logs.String(), `"signal":"watch"`) })
	time.Sleep(40 * time.Millisecond)
	if e.continues() != 0 {
		t.Fatal("sent before the fallback")
	}
	e.waitContinues(1)
	if !strings.Contains(e.logs.String(), `"signal":"fallback"`) {
		t.Fatalf("log %s", e.logs.String())
	}
	time.Sleep(200 * time.Millisecond)
	if e.continues() != 1 {
		t.Fatalf("continues %d", e.continues())
	}
}

func TestMoltenAutoResumeSendsNothingWhileThePlanStaysFree(t *testing.T) {
	e := newResumeEnv(t, Options{})
	e.on(time.Hour)
	e.freeEvery(15*time.Millisecond, 20*time.Millisecond)
	e.setPlan("free", true)
	e.setKind("free")
	e.run()
	e.fail()
	waitFor(t, underLoad, func() bool { return strings.Contains(e.logs.String(), `"signal":"watch"`) })
	time.Sleep(200 * time.Millisecond)
	if e.continues() != 0 {
		t.Fatalf("sent while the plan stayed free: %d", e.continues())
	}
}

func TestMoltenAutoResumeDoesNotReadThePlanWhileHeld(t *testing.T) {
	e := newResumeEnv(t, Options{})
	e.on(time.Hour)
	e.freeEvery(20*time.Millisecond, time.Hour)
	e.setPlan("free", true)
	e.setKind("free")
	hold, err := cursorhold.New(e.f.n.now(), time.Hour, "vacuum")
	if err != nil {
		t.Fatal(err)
	}
	e.f.n.mu.Lock()
	e.f.n.cursorHold = hold
	e.f.n.mu.Unlock()
	e.run()
	e.fail()
	waitFor(t, underLoad, func() bool { return strings.Contains(e.logs.String(), `"signal":"watch"`) })
	time.Sleep(80 * time.Millisecond)
	log := e.logs.String()
	if e.reads() != 0 || strings.Contains(log, `"plan":"free"`) || !strings.Contains(log, `"plan":""`) || e.continues() != 0 {
		t.Fatalf("reads %d continues %d log %s", e.reads(), e.continues(), log)
	}
}

func TestMoltenAutoResumeNotifiesALoginFailure(t *testing.T) {
	e := newResumeEnv(t, Options{})
	e.on(40 * time.Millisecond)
	e.setKind("login")
	e.run()
	e.fail()
	ev := e.rec.wait(t, "mol1", 1, func(ev interruptEvent) bool { return ev.Action == "notify" })[0]
	if ev.Class != adapters.ClassStopped || ev.Reason != "" || ev.Text != "" || ev.Auto {
		t.Fatalf("%+v", ev)
	}
	time.Sleep(150 * time.Millisecond)
	if e.continues() != 0 || len(e.rec.of("mol1", automatic)) != 0 {
		t.Fatalf("continued a login failure: %d", e.continues())
	}
}

func TestMoltenAutoResumeNotifiesAPaymentFailure(t *testing.T) {
	e := newResumeEnv(t, Options{})
	e.on(40 * time.Millisecond)
	e.setKind("payment")
	e.run()
	e.fail()
	ev := e.rec.wait(t, "mol1", 1, func(ev interruptEvent) bool { return ev.Action == "notify" })[0]
	if ev.Class != adapters.ClassQuota || ev.Reason != reasonAccount || ev.Text != "" || ev.Auto {
		t.Fatalf("%+v", ev)
	}
	time.Sleep(150 * time.Millisecond)
	if e.continues() != 0 {
		t.Fatalf("continued a payment failure: %d", e.continues())
	}
}

func TestMoltenAutoResumeDropsTheTrackWhenAPersonSends(t *testing.T) {
	e := newResumeEnv(t, Options{})
	e.on(300 * time.Millisecond)
	e.run()
	e.fail()
	if _, err := call(e.t, e.f.n, "conversation.send", `{"id":"mol1","text":"hello from me"}`); err != nil {
		t.Fatal(err)
	}
	time.Sleep(400 * time.Millisecond)
	if e.continues() != 0 || moltenTracked(e.f.n, "mol1") {
		t.Fatalf("continues %d tracked %v texts %v", e.continues(), moltenTracked(e.f.n, "mol1"), e.texts())
	}
	if texts := e.texts(); len(texts) != 1 || texts[0] != "hello from me" {
		t.Fatalf("%v", texts)
	}
}

func TestMoltenAutoResumeDoesNotSendWhileGenerating(t *testing.T) {
	e := newResumeEnv(t, Options{})
	e.on(40 * time.Millisecond)
	e.run()
	e.fail()
	e.run()
	time.Sleep(150 * time.Millisecond)
	if e.continues() != 0 {
		t.Fatalf("sent while generating: %d", e.continues())
	}
}

func TestMoltenAutoResumeDoesNothingWhenSwitchedOff(t *testing.T) {
	e := newResumeEnv(t, Options{})
	e.on(40 * time.Millisecond)
	e.run()
	e.fail()
	if _, err := e.f.n.policySet(context.Background(), Caller{}, json.RawMessage(`{"auto_resume":false}`)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	if e.continues() != 0 {
		t.Fatalf("sent with the switch off: %d", e.continues())
	}
}

func TestMoltenAutoResumeHoldsAtTheHourlyCap(t *testing.T) {
	clock := &testClock{}
	e := newResumeEnv(t, Options{Now: clock.Now}, func(c *config.Node) { c.Policy.AutoResumeHourly = 1 })
	e.on(30 * time.Millisecond)
	e.run()
	e.fail()
	e.rec.wait(t, "mol1", 1, automatic)
	if e.continues() != 1 {
		t.Fatalf("continues %d", e.continues())
	}
	e.run()
	e.fail()
	waitFor(t, underLoad, func() bool { return strings.Contains(e.logs.String(), "auto-resume held by the hourly cap") })
	if e.continues() != 1 {
		t.Fatalf("sent through the cap: %d", e.continues())
	}
	clock.Skip(time.Hour)
	e.waitContinues(2)
}

func TestMoltenAutoResumeStopsAtTheLimit(t *testing.T) {
	e := newResumeEnv(t, Options{}, func(c *config.Node) { c.Policy.AutoResumeLimit = 2 })
	e.on(30 * time.Millisecond)
	e.run()
	e.fail()
	e.rec.wait(t, "mol1", 1, automatic)
	e.run()
	e.fail()
	limit := e.rec.wait(t, "mol1", 1, atLimit)[0]
	evs := e.rec.of("mol1", automatic)
	if e.continues() != 2 || len(evs) != 2 || evs[1].Attempt != 2 || limit.Attempt != 2 || limit.Auto {
		t.Fatalf("continues %d limit %+v evs %+v", e.continues(), limit, evs)
	}
	e.run()
	e.fail()
	time.Sleep(150 * time.Millisecond)
	if e.continues() != 2 {
		t.Fatalf("sent past the limit: %d", e.continues())
	}
}

func TestMoltenAutoResumeLeavesARunningSubagent(t *testing.T) {
	e := newResumeEnv(t, Options{})
	e.on(40 * time.Millisecond)
	b := e.spec
	kid := daemonRow("kid1", b.Enums.SessionRunning, b.List.Parent, map[string]any{"parentSessionId": "mol1"})
	e.showRows(e.row(b.Enums.SessionRunning, ""), kid)
	e.showRows(e.row(b.Enums.SessionIdle, b.Enums.OutcomeFailed), kid)
	time.Sleep(150 * time.Millisecond)
	if e.continues() != 0 {
		t.Fatalf("resumed while a subagent runs: %d", e.continues())
	}
}

func TestPlanReasonOnlyForRecovery(t *testing.T) {
	for signal, want := range map[string]string{"plan": reasonPlan, "catalog": reasonPlan, "plan+catalog": reasonPlan, "fallback": "", "": ""} {
		if got := planReason(signal); got != want {
			t.Errorf("planReason(%q) = %q, want %q", signal, got, want)
		}
	}
}
