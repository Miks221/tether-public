package molten

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
	core "github.com/Miks221/tether-public/internal/cursor/molten"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc"
	"github.com/Miks221/tether-public/internal/cursor/moltendb/moltentest"
)

func TestSpec3_32_25Valid(t *testing.T) {
	s := Spec()
	if err := s.Surface.Validate(); err != nil {
		t.Fatalf("surface: %v", err)
	}
	if err := s.Profile.Validate(); err != nil {
		t.Fatalf("profile: %v", err)
	}
	fail := s.Profile.Attach.Failure
	if fail.Turn != "turnId" || fail.Outcome != "outcome" || fail.Error != "error" ||
		fail.Kind != "kind" || fail.Action != "action" || fail.Connect != "connectCode" ||
		fail.Retryable != "isRetryable" || fail.Title != "title" || fail.Detail != "detail" {
		t.Fatalf("settled names %+v", fail)
	}
	if err := s.Layout.Validate(); err != nil {
		t.Fatalf("layout: %v", err)
	}
	if !reflect.DeepEqual(s.Layout, moltentest.Cursor33225().Layout) {
		t.Fatalf("layout differs from moltentest.Cursor33225")
	}
	held := s.Layout.HeldTurn
	if held.Prefix != "agentHost:heldTurn:" || held.Action != 2 || held.UserAction != 1 || held.UserMessage != 1 {
		t.Fatalf("held turn %+v", held)
	}

	wantMethods := map[rpc.Method]string{
		rpc.GetDaemonInfo():            "GetDaemonInfo",
		rpc.ListSessions():             "ListSessions",
		rpc.SendMessage():              "SendMessage",
		rpc.InterruptTurn():            "InterruptTurn",
		rpc.CancelQueuedTurn():         "CancelQueuedTurn",
		rpc.WatchSessionInteractions(): "WatchSessionInteractions",
		rpc.RespondToInteraction():     "RespondToInteraction",
		rpc.CreateSession():            "CreateSession",
		rpc.ListModels():               "ListModels",
		rpc.SendAction():               "SendAction",
		rpc.PushPermissions():          "PushAgentHostSessionPermissions",
		rpc.SetSessionTitle():          "SetSessionTitle",
		rpc.AttachSession():            "AttachSession",
	}
	if len(s.Profile.Methods) != len(wantMethods) {
		t.Fatalf("%d methods, want %d", len(s.Profile.Methods), len(wantMethods))
	}
	table := map[string]bool{}
	for _, name := range s.Profile.Table {
		table[name] = true
	}
	if len(table) != 64 || len(s.Profile.Table) != 64 {
		t.Fatalf("method table %d unique / %d entries, want 64", len(table), len(s.Profile.Table))
	}
	for m, name := range wantMethods {
		if got := s.Profile.Methods[m]; got != name {
			t.Errorf("%s: %q, want %q", m, got, name)
		}
		if !table[name] {
			t.Errorf("%s: %q is not in the method table", m, name)
		}
	}
	if s.Profile.Service != "agent.v1.AgentHostService" {
		t.Fatalf("service %q", s.Profile.Service)
	}
	raw, err := os.ReadFile("testdata/agenthost-methods-3.32.25.txt")
	if err != nil {
		t.Fatal(err)
	}
	fileMethods := methodLines(t, string(raw))
	if !reflect.DeepEqual(s.Profile.Table, fileMethods) {
		t.Fatal("profile table is not the testdata method list")
	}

	p := s.Profile
	if p.Socket != "daemon.sock" || p.InfoFile != "daemon.json" || p.PIDFile != "molten-daemon.pid" {
		t.Fatalf("files %q %q %q", p.Socket, p.InfoFile, p.PIDFile)
	}
	if p.PipePrefix != "grok-build-desktop" || s.Surface.Root.PipePrefix != p.PipePrefix || s.Surface.Root.PipeHashLen != 12 {
		t.Fatalf("pipe %q / %q len %d", p.PipePrefix, s.Surface.Root.PipePrefix, s.Surface.Root.PipeHashLen)
	}
	if p.Socket != s.Surface.Root.Socket {
		t.Fatalf("socket %q vs root %q", p.Socket, s.Surface.Root.Socket)
	}
	if s.Surface.Root.Sessions != "sessions" {
		t.Fatalf("sessions directory %q", s.Surface.Root.Sessions)
	}
	if p.Info != (rpc.InfoFields{PID: "pid", Start: "startTime", Version: "cursorVersion"}) {
		t.Fatalf("info fields %+v", p.Info)
	}
	if p.Interrupt != (rpc.InterruptFields{Session: "sessionId", Turn: "turnId", InitiatedBy: "initiatedBy", UserStop: "USER_STOP"}) {
		t.Fatalf("interrupt %+v", p.Interrupt)
	}
	h := p.Handshake
	if h.RevisionField != "expectedApiSchemaRevision" || h.LocalLoopField != "desiredLocalLoopEnabled" ||
		h.Revision != "1" || !h.LocalLoop || h.RespRevision != "apiSchemaRevision" ||
		h.RespPID != "processPid" || h.RespLocalLoop != "localLoopEnabled" {
		t.Fatalf("handshake %+v", h)
	}
	// startTolerance is rpc's, visible to rpc's own tests. TestDaemonRecordTime
	// checks it and parses a real 3.32.25 record; the layout string is this.
	sample := time.Date(2026, 12, 3, 4, 33, 56, 0, time.UTC)
	if got := sample.Format("Mon Jan 2 15:04:05 2006"); got != "Thu Dec 3 04:33:56 2026" {
		t.Fatalf("start layout produced %q", got)
	}

	root := core.DefaultRoot("darwin", "/Users/bob", s.Surface.Root, ".cursor")
	if root != "/Users/bob/.grok/agent-host-daemon" {
		t.Fatalf("default root %q", root)
	}
	if got := s.Surface.Root.Address("darwin", root, "Bob"); got != root+"/daemon.sock" {
		t.Fatalf("unix address %q", got)
	}
	winRoot := `C:\Users\Bob\.grok\agent-host-daemon`
	if got := s.Surface.Root.Address("windows", winRoot, "Bob"); got != `\\.\pipe\grok-build-desktop-Bob-17f0198124ff` {
		t.Fatalf("pipe %q", got)
	}
	if got := core.DefaultRoot("darwin", "/Users/bob", s.Surface.Root, ".cursor-tethertest"); got != "/Users/bob/.grok/agent-host-daemon-tethertest" {
		t.Fatalf("suffixed root %q", got)
	}

	if len(s.Surface.RendererArgs) != 1 || s.Surface.RendererArgs[0] != "--molten-crash-reports" {
		t.Fatalf("renderer args %q", s.Surface.RendererArgs)
	}
	if s.Surface.LogTag != "[MoltenAgentsWindow]" {
		t.Fatalf("log tag %q", s.Surface.LogTag)
	}

	override := "Agents Window opens Molten: the Agents Window Type setting overrides molten_agents_window for the signed-in account"
	accountOn := "Agents Window opens Molten: molten_agents_window is on for the signed-in account"
	builtinOff := "Agents Window opens the built-in Agents Window: molten_agents_window is off for the signed-in account"
	builtinUnread := "Agents Window opens the built-in Agents Window: no molten_agents_window read for the signed-in account yet"
	if got := verdictOf(t, s.Surface, logLine(override)); got != core.VerdictMolten {
		t.Fatalf("override line: %q", got)
	}
	if got := verdictOf(t, s.Surface, logLine(accountOn)); got != core.VerdictMolten {
		t.Fatalf("account on line: %q", got)
	}
	if got := verdictOf(t, s.Surface, logLine(builtinOff)); got != core.VerdictBuiltin {
		t.Fatalf("builtin off line: %q", got)
	}
	if got := verdictOf(t, s.Surface, logLine(builtinUnread)); got != core.VerdictBuiltin {
		t.Fatalf("builtin unread line: %q", got)
	}
	// A switch to the built-in window is the builtin line alone. Stopping Molten
	// is a separate rule, not something that line has to be preceded by.
	switched := logLine(override) + logLine(builtinOff)
	if strings.Contains(switched, "Stopping Molten") {
		t.Fatal("the switch sample must not contain Stopping Molten")
	}
	if got := verdictOf(t, s.Surface, switched); got != core.VerdictBuiltin {
		t.Fatalf("switch without Stopping Molten: %q", got)
	}
	if got := core.Detect(s.Surface, core.Signals{Log: core.LogHint{Verdict: core.VerdictBuiltin}}); got != core.SurfaceGlassHint {
		t.Fatalf("builtin without a Glass window: %q", got)
	}
	if got := verdictOf(t, s.Surface, logLine("Stopping Molten: the mode no longer picks it")); got != core.VerdictStopping {
		t.Fatalf("stopping line: %q", got)
	}
	if got := verdictOf(t, s.Surface, logLine("Molten failed to start; falling back")); got != core.VerdictFailed {
		t.Fatalf("failed line: %q", got)
	}
	if got := verdictOf(t, s.Surface, logLine("Restarting to apply the Agents Window Type")); got != core.VerdictNone {
		t.Fatalf("restart line: %q", got)
	}

	if len(s.Modes) != 1 || s.Modes[0].ID != "plan" || s.Modes[0].Name != "Plan" || s.Modes[0].Autonomy != adapters.AutonomyUnmeasured {
		t.Fatalf("modes %+v", s.Modes)
	}
	if s.Enums.SessionIdle != "AGENT_HOST_SESSION_STATUS_IDLE" ||
		s.Enums.SessionRunning != "AGENT_HOST_SESSION_STATUS_RUNNING" ||
		s.Enums.SessionAwaitingInput != "AGENT_HOST_SESSION_STATUS_AWAITING_INPUT" ||
		s.Enums.OutcomeFailed != "AGENT_HOST_TURN_OUTCOME_FAILED" ||
		s.Enums.OutcomeInterrupted != "AGENT_HOST_TURN_OUTCOME_INTERRUPTED" ||
		s.Enums.OutcomeCompleted != "AGENT_HOST_TURN_OUTCOME_COMPLETED" ||
		s.Enums.DeliveryQueue != "AGENT_HOST_SEND_DELIVERY_QUEUE" ||
		s.Enums.InteractionAccepted != "AGENT_HOST_INTERACTION_RESPONSE_STATUS_ACCEPTED" ||
		s.Enums.InteractionResolved != "AGENT_HOST_INTERACTION_RESPONSE_STATUS_ALREADY_RESOLVED" {
		t.Fatalf("enums %+v", s.Enums)
	}
	for _, name := range []string{
		"AGENT_HOST_SEND_DELIVERY_UNSPECIFIED",
		"AGENT_HOST_SEND_DELIVERY_QUEUE",
		"AGENT_HOST_SEND_DELIVERY_NOW",
		"AGENT_HOST_SEND_DELIVERY_STEERED",
		"AGENT_HOST_SEND_DELIVERY_INTERRUPTED",
	} {
		if !contains(s.Enums.Deliveries, name) {
			t.Errorf("delivery %q missing from %+v", name, s.Enums.Deliveries)
		}
	}
	if s.Send != (adapters.DaemonSend{
		Session: "sessionId", Text: "text", MessageID: "messageId",
		Options: "turnOptions", OmitFiles: "omitRequestContextFileContents", HostHooks: "hostFiresTurnHooks",
		Turn: "turnId", Delivered: "deliveredAs", Running: "runningTurnId",
	}) {
		t.Fatalf("send %+v", s.Send)
	}
	if s.Profile.Action != (rpc.ActionFields{
		Session: "sessionId", Action: "action", User: "userMessageAction", Message: "userMessage",
		Text: "text", MessageID: "messageId", Delivery: "delivery",
		Now: "AGENT_HOST_SEND_DELIVERY_NOW", Steered: "AGENT_HOST_SEND_DELIVERY_STEERED",
		Replace:   "replaceQueuedTurnId",
		Requested: "requestedModel",
		Options:   "turnOptions", OmitFiles: "omitRequestContextFileContents", HostHooks: "hostFiresTurnHooks",
	}) {
		t.Fatalf("send-action %+v", s.Profile.Action)
	}
	if s.Exec.Key != "execApproval" || s.Exec.OperationType != "AGENT_HOST_APPROVAL_OPERATION_TYPE_SHELL" || s.Exec.Approved != "approved" {
		t.Fatalf("exec approval %+v", s.Exec)
	}
	if len(s.RejectOnly) != 2 {
		t.Fatalf("reject-only %+v", s.RejectOnly)
	}
	wantReject := map[string]string{
		"mcpAuthRequestResponse":    `{"mcpAuthRequestResponse":{"rejected":{"reason":"在手机上拒绝"}}}`,
		"connectScmRequestResponse": `{"connectScmRequestResponse":{"rejected":{"reason":"在手机上拒绝"}}}`,
	}
	for _, r := range s.RejectOnly {
		if r.Rejected != "rejected" || r.ReasonField != "reason" || r.Reason != "在手机上拒绝" {
			t.Errorf("reject-only %+v", r)
		}
		want, ok := wantReject[r.Response]
		if !ok {
			t.Errorf("unexpected reject-only response %q", r.Response)
			continue
		}
		delete(wantReject, r.Response)
		body, err := json.Marshal(map[string]any{r.Response: map[string]any{r.Rejected: map[string]string{r.ReasonField: r.Reason}}})
		if err != nil {
			t.Fatal(err)
		}
		if string(body) != want {
			t.Errorf("reject-only answer %s, want %s", body, want)
		}
	}
	if len(wantReject) != 0 {
		t.Errorf("reject-only missing %v", wantReject)
	}
	in := s.Interact
	if in.Snapshot != "snapshot" || in.Items != "interactions" || in.ID != "interactionId" || in.Session != "sessionId" {
		t.Fatalf("interaction catalog %+v", in)
	}
	if in.AuthAnswer != s.RejectOnly[0].Response || in.SCMAnswer != s.RejectOnly[1].Response {
		t.Fatalf("reject-only answers %s %s", in.AuthAnswer, in.SCMAnswer)
	}
	if in.Form.Key != "mcpElicitation" || in.Ask.Query != "askQuestionInteractionQuery" || in.Mode.Query != "switchModeRequestQuery" {
		t.Fatalf("form/ask/mode %+v", in)
	}
	if a := in.Ask; a.Args != "args" || a.ToolCall != "toolCallId" || a.Result != "result" || a.Success != "success" ||
		a.QuestionID != "questionId" || a.Selected != "selectedOptionIds" || a.Other != "freeformText" || a.Skip != "rejected" || a.SkipReason != "reason" {
		t.Fatalf("ask %+v", a)
	}
	if in.OpNone != "AGENT_HOST_APPROVAL_OPERATION_TYPE_UNSPECIFIED" || in.OpBare != "UNSPECIFIED" {
		t.Fatalf("unspecified %s %s", in.OpNone, in.OpBare)
	}
}

func TestSurfaceAgentsWindowTypeOverride(t *testing.T) {
	s := Spec().Surface
	line := "Agents Window opens Molten: the Agents Window Type setting overrides molten_agents_window for the signed-in account"
	if got := verdictOf(t, s, logLine(line)); got != core.VerdictMolten {
		t.Fatalf("verdict %q", got)
	}
	children := []string{plainRenderer(), gpuProcess}
	if core.HasRenderer(s, children) {
		t.Fatal("a renderer without the flag counted")
	}
	got := core.Detect(s, core.Signals{Renderer: false, Log: core.LogHint{Verdict: core.VerdictMolten, Current: true}})
	if got != core.SurfaceMoltenHint {
		t.Fatalf("surface %q, want molten?", got)
	}
}

func TestSurfaceBuiltinAgentsWindow(t *testing.T) {
	s := Spec().Surface
	line := "Agents Window opens the built-in Agents Window: molten_agents_window is off for the signed-in account"
	body := logLine(line)
	if strings.Contains(body, "Stopping Molten") {
		t.Fatal("builtin sample contains Stopping Molten")
	}
	if got := verdictOf(t, s, body); got != core.VerdictBuiltin {
		t.Fatalf("verdict %q", got)
	}
	if core.HasRenderer(s, []string{plainRenderer()}) {
		t.Fatal("flag found on a plain renderer")
	}
	got := core.Detect(s, core.Signals{Log: core.LogHint{Verdict: core.VerdictBuiltin, Current: true}})
	if got != core.SurfaceGlassHint {
		t.Fatalf("surface %q, want glass?", got)
	}
}

func TestSurfaceFlagStaysWithoutRestart(t *testing.T) {
	s := Spec().Surface
	if len(s.RendererArgs) != 1 || s.RendererArgs[0] != "--molten-crash-reports" {
		t.Fatalf("renderer args %q", s.RendererArgs)
	}
	flagged := plainRenderer() + " " + s.RendererArgs[0]
	valued := plainRenderer() + " " + s.RendererArgs[0] + "=1"
	if !core.HasRenderer(s, []string{gpuProcess, flagged}) {
		t.Fatal("flag still on the command line was not a Molten renderer")
	}
	if !core.HasRenderer(s, []string{valued}) {
		t.Fatal("flag with a value was not a Molten renderer")
	}
	lookalike := plainRenderer() + " " + s.RendererArgs[0] + "-old"
	if core.HasRenderer(s, []string{gpuProcess, plainRenderer(), lookalike}) {
		t.Fatal("a renderer without the flag counted")
	}
	// The flag outranks a log line that says the built-in window opened.
	got := core.Detect(s, core.Signals{
		Renderer: core.HasRenderer(s, []string{flagged}),
		Log:      core.LogHint{Verdict: core.VerdictBuiltin, Current: true},
	})
	if got != core.SurfaceMolten {
		t.Fatalf("flag still present: %q", got)
	}
}

const gpuProcess = `/Apps/App Helper (GPU).app/Contents/MacOS/App Helper (GPU) --type=gpu-process`

func plainRenderer() string {
	return `/Apps/App Helper (Renderer).app/Contents/MacOS/App Helper (Renderer) --type=renderer --lang=en`
}

func logLine(msg string) string {
	return "2026-12-03 13:09:02.123 [info] [MoltenAgentsWindow] " + msg + "\n"
}

func verdictOf(t *testing.T, s *core.Spec, body string) core.Verdict {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.log"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	v, err := core.MainLogVerdict(s, dir)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func methodLines(t *testing.T, src string) []string {
	t.Helper()
	var out []string
	for i, line := range strings.Split(src, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			if i == 0 && !strings.Contains(line, "agent.v1.AgentHostService") {
				t.Fatalf("header %q", line)
			}
			continue
		}
		out = append(out, line)
	}
	if len(out) != 64 {
		t.Fatalf("testdata has %d methods", len(out))
	}
	return out
}

func contains(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}
