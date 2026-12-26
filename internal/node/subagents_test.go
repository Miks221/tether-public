package node

import (
	"encoding/json"
	"log/slog"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/protocol"
)

// Spec: 子 agent 可选全部变体 — off until set, kept in policy.json next to
// the auto-resume switch (each change keeps the other) across a restart,
// and part of policy.get, policy.changed and cursor.status.
func TestSubagentSwitchSurvivesARestart(t *testing.T) {
	cfg := testConfig(t)
	first, err := New(cfg, Options{Logger: slog.New(slog.NewJSONHandler(&syncBuffer{}, nil))})
	if err != nil {
		t.Fatal(err)
	}
	if first.policyStatus().CursorSubagentVariants || first.subagentStatus() != (SubagentStatus{}) {
		t.Fatalf("a computer with no policy.json: %+v", first.policyStatus())
	}
	sub := first.Hub.Subscribe(16)
	defer sub.Close()
	if _, err := call(t, first, "policy.set", `{"auto_resume":true}`); err != nil {
		t.Fatal(err)
	}
	nextPolicy(t, sub)
	res, err := call(t, first, "cursor.subagents.set", `{"on":true}`)
	if err != nil || res != (SubagentStatus{On: true}) {
		t.Fatalf("cursor.subagents.set: %+v %v", res, err)
	}
	if st := nextPolicy(t, sub); st != (PolicyStatus{AutoResume: true, QuestionWait: "0", CursorSubagentVariants: true, OriginFallback: "10m"}) {
		t.Fatalf("policy.changed %+v", st)
	}
	if _, err := call(t, first, "policy.set", `{"question_wait":"30m"}`); err != nil {
		t.Fatal(err)
	}
	first.Close()
	if raw, err := os.ReadFile(cfg.PolicyPath()); err != nil || string(raw) != `{"auto_resume":true,"question_wait":"30m","cursor_subagent_variants":true}` {
		t.Fatalf("policy.json %s %v", raw, err)
	}

	second, err := New(cfg, Options{Logger: slog.New(slog.NewJSONHandler(&syncBuffer{}, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	second.SetCursor(&fakeCursor{})
	if res, err := call(t, second, "policy.get", `{}`); err != nil || res != (PolicyStatus{AutoResume: true, QuestionWait: "30m", CursorSubagentVariants: true, OriginFallback: "10m"}) {
		t.Fatalf("after a restart: %+v %v", res, err)
	}
	if st := status(t, second).SubagentVariants; st != (SubagentStatus{On: true}) {
		t.Fatalf("cursor.status subagent_variants %+v", st)
	}
	if _, err := call(t, second, "cursor.subagents.set", `{"on":false}`); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(cfg.PolicyPath()); err != nil || string(raw) != `{"auto_resume":true,"question_wait":"30m"}` {
		t.Fatalf("policy.json once off %s %v", raw, err)
	}
}

// policy.set cannot touch the switch, and cursor.subagents.set takes on
// alone; what is refused changes nothing.
func TestSubagentSwitchOnlyThroughItsAction(t *testing.T) {
	n, _ := newTestNode(t)
	for action, args := range map[string]string{
		"policy.set":           `{"auto_resume":true,"cursor_subagent_variants":true}`,
		"cursor.subagents.set": `{}`,
	} {
		if _, err := call(t, n, action, args); code(err) != protocol.CodeBadRequest {
			t.Fatalf("%s %s: %v", action, args, err)
		}
	}
	if _, err := call(t, n, "cursor.subagents.set", `{"on":"yes"}`); code(err) != protocol.CodeBadRequest {
		t.Fatalf("on yes: %v", err)
	}
	if n.subagentsOn() || n.autoResumeOn() {
		t.Fatal("a refused request changed a switch")
	}
	if _, err := os.Stat(n.cfg.PolicyPath()); err == nil {
		t.Fatal("a refused request wrote policy.json")
	}
}

// Spec: turning it on spends more, so a device paired now cannot (its
// refusal logged as not granted), nor through policy.set; it reads the
// switch with policy.get. Granted cursor.subagents.set, it can, and the
// switch line names it.
func TestSubagentSwitchNeedsItsGrant(t *testing.T) {
	n, logs, srv := startRemote(t)
	defaultAccount(t, n)
	id := pairDevice(t, n, srv)
	cl := dialRemote(t, srv)
	refused(t, cl.do(signed(n, id, "cursor.subagents.set", `{"on":true}`)))
	if res := cl.do(signed(n, id, "policy.set", `{"cursor_subagent_variants":true}`)); res.OK {
		t.Fatalf("policy.set took the switch: %+v", res)
	}
	if res := cl.do(signed(n, id, "policy.get", `{}`)); !res.OK || !strings.Contains(string(res.Result), `"cursor_subagent_variants":false`) {
		t.Fatalf("policy.get: %+v", res)
	}
	if n.subagentsOn() || !strings.Contains(logs.String(), `"reason":"not-granted"`) {
		t.Fatalf("refused: on %v\n%s", n.subagentsOn(), logs.String())
	}
	if _, err := n.rem.roster.SetGrants(id.ID(), []capability.Action{capability.CursorSubagentsSet}, nil); err != nil {
		t.Fatal(err)
	}
	if res := cl.do(signed(n, id, "cursor.subagents.set", `{"on":true}`)); !res.OK || !n.subagentsOn() || !strings.Contains(string(res.Result), `"on":true`) {
		t.Fatalf("granted: %+v", res)
	}
	if !strings.Contains(logs.String(), `"msg":"subagent variants switch","on":true,"by":"`+id.ID()+`"`) {
		t.Fatalf("the switch line names the device: %s", logs.String())
	}
}

// subagentOps answers the subagent_models ops a window got.
func subagentOps(fb *fakeBridge) []string {
	var out []string
	for _, op := range fb.opList() {
		if strings.HasPrefix(op, "subagent_models ") {
			out = append(out, strings.TrimPrefix(op, "subagent_models "))
		}
	}
	return out
}

func subagentWindow(t *testing.T, n *Node, id int, reply func(all bool) (any, string)) *fakeBridge {
	t.Helper()
	fb, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{WindowID: id, Version: "3.32.24"})
	if err != nil {
		t.Fatal(err)
	}
	fb.mu.Lock()
	fb.reply = func(op string, args json.RawMessage) (any, string) {
		if op != "subagent_models" {
			return map[string]bool{"done": true}, ""
		}
		var a struct {
			All bool `json:"all"`
		}
		_ = json.Unmarshal(args, &a)
		return reply(a.All)
	}
	fb.mu.Unlock()
	return fb
}

func applies(all bool) (any, string) { return map[string]bool{"all": all, "supported": true}, "" }

func glassWith(all *bool) BridgeState {
	return BridgeState{Glass: true, GlassReady: true, InputReady: true, SubagentModelsAll: all}
}

// Spec: every agent window is told the switch when it connects (once its
// services answer) and when it changes; a window already in step, one that
// was never touched while the switch is off, and a classic window are
// left alone. A window that does not take it is asked again only after
// subagentRetry. The log names the window and on or off, nothing more.
func TestSubagentSwitchReachesTheWindows(t *testing.T) {
	n, logs := startBridgeNodeLogs(t)
	on, off := true, false
	a := subagentWindow(t, n, 3, applies)
	a.send(BridgeState{Glass: true}) // starting: its services do not answer yet
	a.send(glassWith(nil))
	classic := subagentWindow(t, n, 4, applies)
	classic.send(BridgeState{InputReady: true})
	time.Sleep(150 * time.Millisecond)
	if ops := subagentOps(a); len(ops) != 0 {
		t.Fatalf("off told an untouched window: %v", ops)
	}

	if _, err := call(t, n, "cursor.subagents.set", `{"on":true}`); err != nil {
		t.Fatal(err)
	}
	kiroWait(t, "the window told on", func() bool { return slices.Equal(subagentOps(a), []string{`{"all":true}`}) })
	if st := status(t, n).SubagentVariants; st != (SubagentStatus{On: true, Windows: 1}) {
		t.Fatalf("before the window says so: %+v", st)
	}
	a.send(glassWith(&on))
	kiroWait(t, "the window applies it", func() bool { return n.subagentStatus() == SubagentStatus{On: true, Windows: 1, Applied: 1} })

	// a window that connects while on, and an old script that does not know the op
	b := subagentWindow(t, n, 5, applies)
	b.send(glassWith(nil))
	old := subagentWindow(t, n, 6, func(bool) (any, string) { return nil, "unsupported" })
	old.send(glassWith(nil))
	kiroWait(t, "the new windows told on", func() bool {
		return slices.Equal(subagentOps(b), []string{`{"all":true}`}) && slices.Equal(subagentOps(old), []string{`{"all":true}`})
	})
	old.send(glassWith(nil))
	a.send(glassWith(&on))
	time.Sleep(150 * time.Millisecond)
	if len(subagentOps(old)) != 1 || len(subagentOps(a)) != 1 || len(subagentOps(classic)) != 0 {
		t.Fatalf("asked again: old %v a %v classic %v", subagentOps(old), subagentOps(a), subagentOps(classic))
	}

	if _, err := call(t, n, "cursor.subagents.set", `{"on":false}`); err != nil {
		t.Fatal(err)
	}
	kiroWait(t, "the touched window told off", func() bool { return slices.Equal(subagentOps(a), []string{`{"all":true}`, `{"all":false}`}) })
	a.send(glassWith(&off))
	time.Sleep(150 * time.Millisecond)
	if len(subagentOps(old)) != 1 || len(subagentOps(a)) != 2 {
		t.Fatalf("off: old %v a %v", subagentOps(old), subagentOps(a))
	}
	for _, want := range []string{
		`"msg":"subagent variants to window","on":true,"window":3,"applied":true`,
		`"msg":"subagent variants to window","on":true,"window":6,"applied":false`,
		`"msg":"subagent variants to window","on":false,"window":3,"applied":true`,
	} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("log lacks %s:\n%s", want, logs.String())
		}
	}
}

// cursor.subagents.set rewrites policy.json and keeps origin_fallback.
func TestPolicyKeepsOriginFallback(t *testing.T) {
	n, _ := newTestNode(t)
	if _, err := call(t, n, "policy.set", `{"origin_fallback":"15m"}`); err != nil {
		t.Fatal(err)
	}
	want := `{"auto_resume":false,"question_wait":"0","origin_fallback":"15m"}`
	if raw, err := os.ReadFile(n.cfg.PolicyPath()); err != nil || string(raw) != want {
		t.Fatalf("before: %s %v", raw, err)
	}
	if _, err := call(t, n, "cursor.subagents.set", `{"on":true}`); err != nil {
		t.Fatal(err)
	}
	want = `{"auto_resume":false,"question_wait":"0","cursor_subagent_variants":true,"origin_fallback":"15m"}`
	if raw, err := os.ReadFile(n.cfg.PolicyPath()); err != nil || string(raw) != want {
		t.Fatalf("on: %s %v", raw, err)
	}
	if res, err := call(t, n, "policy.get", `{}`); err != nil || res.(PolicyStatus).OriginFallback != "15m" || !res.(PolicyStatus).CursorSubagentVariants {
		t.Fatalf("policy.get %+v %v", res, err)
	}
	if _, err := call(t, n, "cursor.subagents.set", `{"on":false}`); err != nil {
		t.Fatal(err)
	}
	want = `{"auto_resume":false,"question_wait":"0","origin_fallback":"15m"}`
	if raw, err := os.ReadFile(n.cfg.PolicyPath()); err != nil || string(raw) != want {
		t.Fatalf("off: %s %v", raw, err)
	}
	if n.policyStatus().OriginFallback != "15m" || n.subagentsOn() {
		t.Fatalf("status %+v on %v", n.policyStatus(), n.subagentsOn())
	}
}
