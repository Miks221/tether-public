package rpc_test

import (
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/cursor/molten/rpc"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc/rpctest"
)

func TestProfileValuesMatchEnum(t *testing.T) {
	ms := rpc.Methods()
	if len(ms) != 13 {
		t.Fatalf("%d methods, want 13", len(ms))
	}
	seen := map[rpc.Method]bool{}
	for _, m := range ms {
		if seen[m] || m.String() == "invalid" {
			t.Fatalf("method %v listed twice or invalid", m)
		}
		seen[m] = true
	}
	if (rpc.Method{}).String() != "invalid" {
		t.Fatal("the zero Method is not invalid")
	}
	good := rpctest.Profile()
	if err := good.Validate(); err != nil {
		t.Fatalf("synthetic profile: %v", err)
	}
	cases := map[string]func(p *rpc.Profile){
		"missing method":  func(p *rpc.Profile) { delete(p.Methods, rpc.RespondToInteraction()) },
		"zero method key": func(p *rpc.Profile) { p.Methods[rpc.Method{}] = "Shutdown" },
		"forged method key": func(p *rpc.Profile) {
			delete(p.Methods, rpc.RespondToInteraction())
			p.Methods[rpc.ForgeMethod(14)] = "Answer"
		},
		"name used twice":        func(p *rpc.Profile) { p.Methods[rpc.SendMessage()] = "Sessions" },
		"name outside table":     func(p *rpc.Profile) { p.Methods[rpc.SendMessage()] = "Elsewhere" },
		"path in name":           func(p *rpc.Profile) { p.Methods[rpc.SendMessage()] = "Post/../Shutdown" },
		"lower-case name":        func(p *rpc.Profile) { p.Methods[rpc.SendMessage()] = "post" },
		"empty table":            func(p *rpc.Profile) { p.Table = nil },
		"table entry twice":      func(p *rpc.Profile) { p.Table = append(p.Table, "Hello") },
		"bad service":            func(p *rpc.Profile) { p.Service = "fake/daemon" },
		"service no package":     func(p *rpc.Profile) { p.Service = "FakeHostService" },
		"socket with slash":      func(p *rpc.Profile) { p.Socket = "../fake.sock" },
		"dot-dot pid file":       func(p *rpc.Profile) { p.PIDFile = ".." },
		"files collide":          func(p *rpc.Profile) { p.PIDFile = p.InfoFile },
		"pipe prefix slash":      func(p *rpc.Profile) { p.PipePrefix = `a\b` },
		"no info field":          func(p *rpc.Profile) { p.Info.Start = "" },
		"no revision":            func(p *rpc.Profile) { p.Handshake.Revision = "" },
		"bad answer field":       func(p *rpc.Profile) { p.Handshake.RespPID = "proc-id" },
		"interrupt collide":      func(p *rpc.Profile) { p.Interrupt.InitiatedBy = p.Interrupt.Turn },
		"no interrupt turn":      func(p *rpc.Profile) { p.Interrupt.Turn = "" },
		"no user stop":           func(p *rpc.Profile) { p.Interrupt.UserStop = "" },
		"user stop with space":   func(p *rpc.Profile) { p.Interrupt.UserStop = "USER STOP" },
		"user stop too long":     func(p *rpc.Profile) { p.Interrupt.UserStop = strings.Repeat("A", 65) },
		"no action session":      func(p *rpc.Profile) { p.Action.Session = "" },
		"action fields collide":  func(p *rpc.Profile) { p.Action.Text = p.Action.MessageID },
		"no now delivery":        func(p *rpc.Profile) { p.Action.Now = "" },
		"same delivery values":   func(p *rpc.Profile) { p.Action.Now = p.Action.Steered },
		"no steered delivery":    func(p *rpc.Profile) { p.Action.Steered = "" },
		"steered delivery space": func(p *rpc.Profile) { p.Action.Steered = "STEERED VALUE" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			p := rpctest.Profile()
			mutate(&p)
			if err := p.Validate(); !errors.Is(err, rpc.ErrBadProfile) {
				t.Fatalf("Validate = %v, want ErrBadProfile", err)
			}
			if _, err := rpc.New(rpc.Config{Profile: p, Root: t.TempDir(), Version: rpctest.Version}); !errors.Is(err, rpc.ErrBadProfile) {
				t.Fatalf("New = %v, want ErrBadProfile", err)
			}
		})
	}
}

func TestClientRejectsPathOutsideAllowlist(t *testing.T) {
	d := rpctest.New(t, nil)
	prof := rpctest.Profile()
	cfg := d.Config()
	cfg.Profile = prof
	c, err := rpc.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx := context.Background()
	for _, path := range []string{
		"/" + prof.Service + "/Shutdown",
		"/" + prof.Service + "/Forbidden",
		"/other.v1.Service/Post",
		"/" + prof.Service + "/Post/",
		"/" + prof.Service + "//Post",
	} {
		if err := c.PostPath(ctx, path); !errors.Is(err, rpc.ErrNotAllowed) {
			t.Fatalf("PostPath(%s) = %v, want ErrNotAllowed", path, err)
		}
	}
	// Changing the caller's profile after New reaches nothing.
	prof.Methods[rpc.SendMessage()] = "Shutdown"
	prof.Service = "other.v1.Service"
	if err := c.Call(ctx, rpc.SendMessage(), map[string]string{"x": "y"}, nil); err != nil {
		t.Fatalf("send after the caller changed its profile: %v", err)
	}
	if got := d.CallsTo(rpc.SendMessage()); len(got) != 1 {
		t.Fatalf("send reached the daemon %d times, want 1", len(got))
	}
	// The handshake method is internal, the zero Method is none, and an
	// interrupt only takes its own request type.
	for name, call := range map[string]func() error{
		"daemon info": func() error { return c.Call(ctx, rpc.GetDaemonInfo(), struct{}{}, nil) },
		"zero method": func() error { return c.Call(ctx, rpc.Method{}, struct{}{}, nil) },
		"raw interrupt": func() error {
			return c.Call(ctx, rpc.InterruptTurn(), map[string]any{"sid": "s", "tid": "t", "tree": true}, nil)
		},
	} {
		if err := call(); !errors.Is(err, rpc.ErrNotAllowed) {
			t.Fatalf("%s: %v, want ErrNotAllowed", name, err)
		}
	}
	for _, call := range d.Calls() {
		if call.Method == rpc.InterruptTurn() {
			t.Fatalf("a refused call reached the daemon: %+v", call)
		}
	}
}

// Another package must not be able to change what the client compares a
// Method with: the ten are functions, and the package keeps no Method
// variable.
func TestMethodsCannotBeRewritten(t *testing.T) {
	for name, m := range map[string]any{
		"GetDaemonInfo": rpc.GetDaemonInfo, "ListSessions": rpc.ListSessions, "SendMessage": rpc.SendMessage,
		"InterruptTurn": rpc.InterruptTurn, "CancelQueuedTurn": rpc.CancelQueuedTurn,
		"WatchSessionInteractions": rpc.WatchSessionInteractions, "RespondToInteraction": rpc.RespondToInteraction,
		"CreateSession": rpc.CreateSession, "ListModels": rpc.ListModels, "SendAction": rpc.SendAction,
		"PushPermissions": rpc.PushPermissions, "SetSessionTitle": rpc.SetSessionTitle,
	} {
		if k := reflect.TypeOf(m).Kind(); k != reflect.Func {
			t.Errorf("rpc.%s is a %v another package can assign to, want a function", name, k)
		}
	}
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, e.Name(), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.VAR {
				continue
			}
			for _, spec := range gd.Specs {
				vs := spec.(*ast.ValueSpec)
				isMethod := isIdent(vs.Type, "Method")
				for _, v := range vs.Values {
					if cl, ok := v.(*ast.CompositeLit); ok && isIdent(cl.Type, "Method") {
						isMethod = true
					}
				}
				if isMethod {
					t.Errorf("%s: package-level Method variable %s", fset.Position(vs.Pos()), vs.Names[0].Name)
				}
			}
		}
	}
}

func isIdent(e ast.Expr, name string) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == name
}

// Fresh or forged Method values get the same answer as the thirteen: the
// checks follow the method's identity, not some variable's current value.
func TestForgedMethodsRefused(t *testing.T) {
	d := rpctest.New(t, nil)
	c := newClient(t, d)
	ctx := context.Background()
	if err := c.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	for name, m := range map[string]rpc.Method{
		"zero":                {},
		"past the thirteen":   rpc.ForgeMethod(14),
		"largest id":          rpc.ForgeMethod(255),
		"daemon info":         rpc.GetDaemonInfo(),
		"daemon info, forged": rpc.ForgeMethod(1),
	} {
		if err := c.Call(ctx, m, map[string]any{"x": 1}, nil); !errors.Is(err, rpc.ErrNotAllowed) {
			t.Errorf("%s: %v, want ErrNotAllowed", name, err)
		}
	}
	tree := map[string]any{"sid": "s-1", "tid": "t-1", "who": "USER", "sessionTree": true}
	good := rpc.InterruptRequest{SessionID: "s-1", TurnID: "t-1"}
	for name, m := range map[string]rpc.Method{"interrupt": rpc.InterruptTurn(), "interrupt, forged": rpc.ForgeMethod(4)} {
		if err := c.Call(ctx, m, tree, nil); !errors.Is(err, rpc.ErrNotAllowed) {
			t.Errorf("%s with a raw body: %v, want ErrNotAllowed", name, err)
		}
		if err := c.Call(ctx, m, good, nil); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	got := d.CallsTo(rpc.InterruptTurn())
	if len(got) != 2 {
		t.Fatalf("interrupts sent = %d, want 2", len(got))
	}
	for _, call := range got {
		var body map[string]any
		if err := json.Unmarshal(call.Body, &body); err != nil {
			t.Fatal(err)
		}
		if len(body) != 3 || strings.Contains(string(call.Body), "sessionTree") {
			t.Fatalf("interrupt body %s", call.Body)
		}
	}
	if n := len(d.CallsTo(rpc.GetDaemonInfo())); n != 1 {
		t.Fatalf("daemon-info calls = %d, want only the handshake", n)
	}
	if n := len(d.Calls()); n != 3 {
		t.Fatalf("calls reaching the daemon = %d, want the handshake and two interrupts", n)
	}
}

func TestPermitRefusesAnythingButAnOwnedSession(t *testing.T) {
	d := rpctest.New(t, nil)
	c := newClient(t, d)
	ctx := context.Background()
	before := len(d.Calls())
	raw := map[string]any{"sessionId": "sess-1", "permissions": map[string]any{"allow": []any{"Shell(ls)"}}}
	if err := c.Call(ctx, rpc.PushPermissions(), raw, nil); !errors.Is(err, rpc.ErrNotAllowed) {
		t.Fatalf("raw permissions: %v", err)
	}
	if err := c.Call(ctx, rpc.SetSessionTitle(), map[string]any{"sessionId": "sess-1", "title": "x"}, nil); !errors.Is(err, rpc.ErrNotAllowed) {
		t.Fatalf("raw title: %v", err)
	}
	foreign := rpc.PermitRequest{SessionID: "sess-other", ClientID: "client-1", Mode: rpc.ExecAsk}
	if err := c.Call(ctx, rpc.PushPermissions(), foreign, nil); !errors.Is(err, rpc.ErrNotAllowed) {
		t.Fatalf("unowned session: %v", err)
	}
	if err := c.Call(ctx, rpc.SetSessionTitle(), rpc.TitleRequest{SessionID: "sess-other", Title: "Hello"}, nil); !errors.Is(err, rpc.ErrNotAllowed) {
		t.Fatalf("unowned title: %v", err)
	}
	if len(d.Calls()) != before {
		t.Fatalf("a refused permissions call reached the daemon: %d to %d", before, len(d.Calls()))
	}
	field := rpctest.Profile().Created
	// An answer that names the id field without a session id records
	// nothing, even when the request carries the id the caller wants owned.
	d.On(rpc.CreateSession(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Body: map[string]any{field: ""}}
	})
	ans := map[string]json.RawMessage{}
	if err := c.Call(ctx, rpc.CreateSession(), map[string]any{field: "sess-1"}, &ans); err != nil {
		t.Fatal(err)
	}
	ask := rpc.PermitRequest{SessionID: "sess-1", ClientID: "client-1", Mode: rpc.ExecAsk}
	if err := c.Call(ctx, rpc.PushPermissions(), ask, nil); !errors.Is(err, rpc.ErrNotAllowed) {
		t.Fatalf("answer without an id: %v", err)
	}
	if err := c.Call(ctx, rpc.SetSessionTitle(), rpc.TitleRequest{SessionID: "sess-1", Title: "Hello"}, nil); !errors.Is(err, rpc.ErrNotAllowed) {
		t.Fatalf("title after an empty id: %v", err)
	}
	if len(d.CallsTo(rpc.PushPermissions())) != 0 || len(d.CallsTo(rpc.SetSessionTitle())) != 0 {
		t.Fatal("a create answer without an id let a push or title through")
	}
	// The daemon's CreateSession answer is an empty message. The id this
	// client sent is then the one a successful create established.
	d.On(rpc.CreateSession(), func(rpctest.Call) rpctest.Reply { return rpctest.Reply{} })
	ans = map[string]json.RawMessage{}
	if err := c.Call(ctx, rpc.CreateSession(), map[string]any{field: "sess-1"}, &ans); err != nil {
		t.Fatal(err)
	}
	if err := c.Call(ctx, rpc.PushPermissions(), rpc.PermitRequest{SessionID: "sess-1", ClientID: "client-1", Mode: 0}, nil); !errors.Is(err, rpc.ErrNotAllowed) {
		t.Fatalf("unset mode: %v", err)
	}
	if err := c.Call(ctx, rpc.PushPermissions(), rpc.PermitRequest{SessionID: "sess-1", ClientID: "client-1", Mode: rpc.ExecMode(9)}, nil); !errors.Is(err, rpc.ErrNotAllowed) {
		t.Fatalf("unknown mode: %v", err)
	}
	if len(d.CallsTo(rpc.PushPermissions())) != 0 {
		t.Fatal("a refused permissions call reached the daemon")
	}
	if err := c.Call(ctx, rpc.PushPermissions(), ask, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Call(ctx, rpc.SetSessionTitle(), rpc.TitleRequest{SessionID: "sess-1", Title: "Hello"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Call(ctx, rpc.PushPermissions(), rpc.PermitRequest{SessionID: "sess-other", ClientID: "client-1", Mode: rpc.ExecAsk}, nil); !errors.Is(err, rpc.ErrNotAllowed) {
		t.Fatalf("a second id: %v", err)
	}
	// When the answer names an id, that id is recorded and the request's is not.
	d.On(rpc.CreateSession(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Body: map[string]any{field: "sess-answer"}}
	})
	ans = map[string]json.RawMessage{}
	if err := c.Call(ctx, rpc.CreateSession(), map[string]any{field: "sess-request"}, &ans); err != nil {
		t.Fatal(err)
	}
	if err := c.Call(ctx, rpc.PushPermissions(), rpc.PermitRequest{SessionID: "sess-request", ClientID: "client-1", Mode: rpc.ExecAsk}, nil); !errors.Is(err, rpc.ErrNotAllowed) {
		t.Fatalf("request id over the answer: %v", err)
	}
	if err := c.Call(ctx, rpc.PushPermissions(), rpc.PermitRequest{SessionID: "sess-answer", ClientID: "client-1", Mode: rpc.ExecAsk}, nil); err != nil {
		t.Fatal(err)
	}
	pushes := d.CallsTo(rpc.PushPermissions())
	if len(pushes) != 2 {
		t.Fatalf("pushes %d", len(pushes))
	}
	for _, push := range pushes {
		body := string(push.Body)
		if strings.Contains(body, "Shell(") || strings.Contains(body, "shell(") || !strings.Contains(body, `"ASK"`) {
			t.Fatalf("ask body %s", body)
		}
	}
	shell := rpctest.Profile()
	shell.Permit.NoneTool = "Mcp(Shell(ls))"
	if err := shell.Validate(); !errors.Is(err, rpc.ErrBadProfile) {
		t.Fatalf("a shell allow list: %v", err)
	}
	wide := rpctest.Profile()
	wide.Permit.ComputerDeny = []string{"Mcp(Shell(*))"}
	if err := wide.Validate(); !errors.Is(err, rpc.ErrBadProfile) {
		t.Fatalf("a shell deny list: %v", err)
	}
}

// AttachSession is not Call. Follow sends the session id alone and keeps
// only text deltas and turn ends.
func TestAttachFollowIsReadOnly(t *testing.T) {
	d := rpctest.New(t, nil)
	c := newClient(t, d)
	ctx := context.Background()
	if err := c.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	before := len(d.CallsTo(rpc.AttachSession()))
	if err := c.Call(ctx, rpc.AttachSession(), map[string]any{"sid": "sess-1", "lastEventId": "41", "clientInstanceId": "stolen"}, nil); !errors.Is(err, rpc.ErrNotAllowed) {
		t.Fatalf("Call %v", err)
	}
	if err := c.Follow(ctx, "../nope", func(rpc.TextEvent) bool { return true }); !errors.Is(err, rpc.ErrNotAllowed) {
		t.Fatalf("bad id %v", err)
	}
	if len(d.CallsTo(rpc.AttachSession())) != before {
		t.Fatal("a refused attach reached the daemon")
	}
	d.On(rpc.AttachSession(), func(call rpctest.Call) rpctest.Reply {
		var body map[string]any
		if json.Unmarshal(call.Body, &body) != nil || len(body) != 1 || body["sid"] != "sess-1" {
			t.Errorf("body %s", call.Body)
		}
		if _, ok := body["clientInstanceId"]; ok {
			t.Error("client instance id was sent")
		}
		return rpctest.Reply{Frames: []any{
			map[string]any{"update": map[string]any{"delta": map[string]any{"text": "hello"}}},
			map[string]any{"secret": "do-not-keep"},
			map[string]any{"settled": map[string]any{}},
		}}
	})
	var text string
	var ended bool
	if err := c.Follow(ctx, "sess-1", func(ev rpc.TextEvent) bool {
		text += ev.Text
		if ev.Ended {
			ended = true
			return false
		}
		return true
	}); err != nil || text != "hello" || !ended {
		t.Fatalf("follow %q ended %v err %v", text, ended, err)
	}
}

// A later follow sends the highest event id it saw, and nothing else.
func TestFollowSendsLastEventIDOnly(t *testing.T) {
	p := rpctest.Profile()
	p.Attach.Event = "eventId"
	if err := p.Validate(); !errors.Is(err, rpc.ErrBadProfile) {
		t.Fatalf("event id alone: %v", err)
	}
	p.Attach.Cursor = "lastEventId"
	p.Attach.Started = "turnStarted"
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	d := rpctest.New(t, &p)
	c := newClient(t, d)
	ctx := context.Background()
	if err := c.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	before := len(d.CallsTo(rpc.AttachSession()))
	if err := c.Call(ctx, rpc.AttachSession(), map[string]any{
		"sid": "sess-1", "lastEventId": "12", "clientInstanceId": "stolen",
	}, nil); !errors.Is(err, rpc.ErrNotAllowed) {
		t.Fatalf("Call %v", err)
	}
	if len(d.CallsTo(rpc.AttachSession())) != before {
		t.Fatal("Call reached the daemon")
	}
	var n int
	d.On(rpc.AttachSession(), func(call rpctest.Call) rpctest.Reply {
		var body map[string]any
		if json.Unmarshal(call.Body, &body) != nil {
			t.Errorf("body %s", call.Body)
		}
		n++
		if n == 1 {
			if len(body) != 1 || body["sid"] != "sess-1" {
				t.Errorf("first %s", call.Body)
			}
			return rpctest.Reply{Frames: []any{
				map[string]any{"eventId": "10", "note": "state"},
				map[string]any{"eventId": "9", "update": map[string]any{"delta": map[string]any{"text": "old"}}},
				map[string]any{"eventId": "12", "settled": map[string]any{}},
			}}
		}
		if len(body) != 2 || body["sid"] != "sess-1" || body["lastEventId"] != "12" {
			t.Errorf("second %s", call.Body)
		}
		for _, k := range []string{"clientInstanceId", "turnId", "backgroundTaskCompletionsOnly", "eventId"} {
			if _, ok := body[k]; ok {
				t.Errorf("second has %s", k)
			}
		}
		return rpctest.Reply{Frames: []any{
			map[string]any{"turnStarted": map[string]any{}},
			map[string]any{"update": map[string]any{"delta": map[string]any{"text": "live"}}},
			map[string]any{"eventId": "20", "settled": map[string]any{}},
		}}
	})
	var text string
	if err := c.Follow(ctx, "sess-1", func(ev rpc.TextEvent) bool {
		text += ev.Text
		if ev.Ended {
			return false
		}
		return true
	}); err != nil || text != "old" {
		t.Fatalf("first %q %v", text, err)
	}
	text = ""
	var started bool
	if err := c.Follow(ctx, "sess-1", func(ev rpc.TextEvent) bool {
		if ev.Started {
			started = true
		}
		text += ev.Text
		if ev.Ended {
			return false
		}
		return true
	}); err != nil || text != "live" || !started {
		t.Fatalf("second %q started %v err %v", text, started, err)
	}
	if n != 2 {
		t.Fatalf("follows %d", n)
	}
}

// The daemon closes a finished stream by dropping the body. The text that
// arrived is kept, and the close is not a failed call.
func TestFollowTreatsBareEOFAsEnd(t *testing.T) {
	d := rpctest.New(t, nil)
	c := newClient(t, d)
	if err := c.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}
	d.On(rpc.AttachSession(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Bare: true, Frames: []any{
			map[string]any{"update": map[string]any{"delta": map[string]any{"text": "hello"}}},
			map[string]any{"other": map[string]any{"kind": "kept-out"}},
		}}
	})
	var text string
	if err := c.Follow(context.Background(), "sess-1", func(ev rpc.TextEvent) bool {
		text += ev.Text
		return true
	}); err != nil || text != "hello" {
		t.Fatalf("follow %q err %v", text, err)
	}
}

// A tool call starts a new assistant segment. Follow reports the boundary
// and keeps none of the tool call.
func TestAttachSegmentBoundary(t *testing.T) {
	d := rpctest.New(t, nil)
	c := newClient(t, d)
	if err := c.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}
	const secret = "SECRET-TOOL-BODY" // alloc
	d.On(rpc.AttachSession(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Frames: []any{
			map[string]any{"update": map[string]any{"delta": map[string]any{"text": "alpha"}}},
			map[string]any{"update": map[string]any{"tool": map[string]any{"cmd": secret}}},
			map[string]any{"update": map[string]any{"delta": map[string]any{"text": "beta"}}},
			map[string]any{"update": map[string]any{"partial": map[string]any{"cmd": secret}}},
			map[string]any{"update": map[string]any{"delta": map[string]any{"text": "gamma"}}},
			map[string]any{"settled": map[string]any{}},
		}}
	})
	var got []rpc.TextEvent
	if err := c.Follow(context.Background(), "sess-1", func(ev rpc.TextEvent) bool {
		if strings.Contains(ev.Text, secret) {
			t.Errorf("tool body kept %q", ev.Text)
		}
		got = append(got, ev)
		return !ev.Ended
	}); err != nil {
		t.Fatal(err)
	}
	want := []rpc.TextEvent{{Text: "alpha"}, {Boundary: true}, {Text: "beta"}, {Boundary: true}, {Text: "gamma"}, {Ended: true}}
	if len(got) != len(want) {
		t.Fatalf("events %+v", got)
	}
	for i, ev := range want {
		if got[i] != ev {
			t.Fatalf("event %d got %+v", i, got[i])
		}
	}
}
