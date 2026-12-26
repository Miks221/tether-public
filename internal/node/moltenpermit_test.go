package node

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	moltenspec "github.com/Miks221/tether-public/internal/cursor/adapters/v3_32_24/molten"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc/rpctest"
	"github.com/Miks221/tether-public/internal/cursor/moltendb/moltentest"
	"github.com/Miks221/tether-public/internal/protocol"
)

// Proto JSON names the daemon's enum reader accepts. The short local names
// are dropped, and an unset policy type is then stored as workspace read-only.
const (
	moltenAskEveryTime       = "AGENT_EXEC_APPROVAL_MODE_ASK_EVERY_TIME"
	moltenUnrestricted       = "AGENT_EXEC_APPROVAL_MODE_UNRESTRICTED"
	moltenInsecureNone       = "TYPE_INSECURE_NONE"
	moltenWorkspaceReadWrite = "TYPE_WORKSPACE_READWRITE"
	moltenReadWorkspace      = "AGENT_READ_BOUNDARY_WORKSPACE"
	moltenTeamWorkspace      = "READ_BOUNDARY_MODE_WORKSPACE"
	moltenNetDeny            = "DEFAULT_ACTION_DENY"
)

func TestMoltenRunModesPathFollowsThePin(t *testing.T) {
	n := &Node{moltenModesPinned: true, moltenModesFile: ""}
	if n.moltenRunModesPath() != "" {
		t.Fatal("a pinned empty path still looked elsewhere")
	}
	dir := t.TempDir()
	t.Setenv("MOLTEN_GLASS_USER_DATA", dir)
	n.moltenModesPinned = false
	got := n.moltenRunModesPath()
	want := filepath.Join(dir, "run-modes.json")
	if got != want {
		t.Fatalf("path %s", got)
	}
}

// A service launched outside Cursor does not inherit the window environment.
func TestMoltenNewChatInheritsEngineRunMode(t *testing.T) {
	t.Setenv("MOLTEN_GLASS_USER_DATA", "")
	f, d := moltenReady(t)
	onNewChat(d)
	dir := filepath.Join(f.user, "molten")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "run-modes.json")
	if err := os.WriteFile(path, []byte(`{"mode":"full_yolo","workspaceTrustEnabled":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	f.n.moltenModesPinned = false
	if f.n.moltenRunModesPath() != path {
		t.Fatal("run modes did not follow Cursor user data")
	}
	ws := t.TempDir()
	cl, phone := moltenRemote(t, f.n)
	args := moltenNewArgs(t, map[string]any{"workspace": ws, "prompt": "hi"})
	if res := cl.do(signed(f.n, phone, "conversation.new", args)); res.OK || len(d.CallsTo(rpc.CreateSession())) != 0 {
		t.Fatal("created a chat without workspace trust")
	}
	writeTrust(t, dir, ws)
	for i, want := range []string{moltenUnrestricted, moltenAskEveryTime} {
		if i == 1 {
			writeApproval(t, ws, "manual")
		}
		if res := cl.do(signed(f.n, phone, "conversation.new", args)); !res.OK {
			t.Fatalf("create %d: %+v", i, res)
		}
		calls := d.CallsTo(rpc.PushPermissions())
		if len(calls) != i+1 {
			t.Fatalf("got %d permission pushes, want %d", len(calls), i+1)
		}
		_, perms := pushOf(t, calls[i].Body)
		if perms["approvalMode"] != want {
			t.Fatalf("approvalMode = %v, want %s", perms["approvalMode"], want)
		}
	}
}

func TestMoltenRunModesStayInSelectedProfile(t *testing.T) {
	t.Setenv("MOLTEN_GLASS_USER_DATA", "")
	user, setUser := moltenUserData(t)
	n := &Node{}
	setUser(&n.cfg)
	dir := filepath.Join(user, "molten")
	path := filepath.Join(dir, "run-modes.json")
	if n.moltenRunModesPath() != path {
		t.Fatal("missing custom profile fell through to another profile")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"mode":"full_yolo"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MOLTEN_GLASS_USER_DATA", t.TempDir())
	if mode, err := n.moltenExecMode(Caller{Remote: true}, t.TempDir()); err != nil || mode != rpc.ExecAsk {
		t.Fatalf("empty override inherited engine permissions: %v, %v", mode, err)
	}
}

func TestMoltenRunModesLegacyOnlyWithoutEngine(t *testing.T) {
	user := t.TempDir()
	state := filepath.Join(user, "User", "globalStorage", "state.vscdb")
	legacy := t.TempDir()
	if got := moltenProfileModesPath(state, legacy); got != filepath.Join(legacy, "run-modes.json") {
		t.Fatalf("standalone path: %s", got)
	}
	dir := filepath.Join(user, "molten")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := moltenProfileModesPath(state, legacy); got != filepath.Join(dir, "run-modes.json") {
		t.Fatalf("empty engine fell through to standalone: %s", got)
	}
	mixed := filepath.Join(user, "user", "GlobalStorage", "state.vscdb")
	want := ""
	if runtime.GOOS == "windows" {
		want = filepath.Join(dir, "run-modes.json")
	}
	if got := moltenProfileModesPath(mixed, legacy); got != want {
		t.Fatalf("mixed-case profile path: got %q, want %q", got, want)
	}
	for _, db := range []string{"", filepath.Join("User", "globalStorage", "state.vscdb"), filepath.Join(user, "state.vscdb")} {
		if got := moltenProfileModesPath(db, legacy); got != "" {
			t.Fatalf("inferred permissions from unrelated path %q: %s", db, got)
		}
	}
}

func pinModes(t *testing.T, n *Node, doc string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "run-modes.json")
	if doc != "" {
		if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	n.moltenModesPinned = true
	n.moltenModesFile = path
}

func pushOf(t *testing.T, raw []byte) (session string, perms map[string]any) {
	t.Helper()
	body := decodeBody(t, raw)
	session, _ = body["sessionId"].(string)
	perms, _ = body["permissions"].(map[string]any)
	if session == "" || perms == nil {
		t.Fatalf("push %#v", body)
	}
	if strings.Contains(string(raw), "Shell(") || strings.Contains(string(raw), "shell(") {
		t.Fatalf("push names a shell rule: %s", raw)
	}
	return session, perms
}

func TestMoltenNewChatPushesWindowPermissionsAndTitle(t *testing.T) {
	f, d := moltenReady(t)
	onNewChat(d)
	ws := t.TempDir()
	prompt := "reply with the word ok\nsecond line"
	res, err := call(t, f.n, "conversation.new", moltenNewArgs(t, map[string]any{
		"workspace": ws, "prompt": prompt,
	}))
	if err != nil {
		t.Fatal(err)
	}
	id := res.(map[string]any)["conversation"].(string)
	var order []string
	for _, c := range d.Calls() {
		switch c.Method {
		case rpc.CreateSession(), rpc.PushPermissions(), rpc.SetSessionTitle(), rpc.SendMessage():
			order = append(order, c.Name)
		}
	}
	if strings.Join(order, ",") != "CreateSession,PushAgentHostSessionPermissions,SetSessionTitle,SendMessage" {
		t.Fatalf("order %v", order)
	}
	sid, perms := pushOf(t, d.CallsTo(rpc.PushPermissions())[0].Body)
	if sid != id || perms["approvalMode"] != moltenAskEveryTime {
		t.Fatalf("session %s mode %#v", sid, perms["approvalMode"])
	}
	user, _ := perms["userConfiguredPolicy"].(map[string]any)
	if user["type"] != moltenInsecureNone {
		t.Fatalf("policy %#v", user)
	}
	if perms["readBoundary"] != moltenReadWorkspace {
		t.Fatalf("read boundary %#v", perms["readBoundary"])
	}
	team, _ := perms["teamAdminPolicy"].(map[string]any)
	net, _ := team["networkPolicy"].(map[string]any)
	if net["defaultAction"] != moltenNetDeny || team["readBoundary"] != moltenTeamWorkspace {
		t.Fatalf("team policy %#v", team)
	}
	deny, _ := perms["deny"].([]any)
	if len(deny) == 0 {
		t.Fatal("an empty deny would drop the daemon's shell block without asking")
	}
	title := decodeBody(t, d.CallsTo(rpc.SetSessionTitle())[0].Body)
	if title["sessionId"] != id || title["title"] != "reply with the word ok" {
		t.Fatalf("title %#v", title)
	}
	page := readPage(t, f.n, id)
	if len(page.Bubbles) == 0 || page.Bubbles[0].Role != "user" || page.Bubbles[0].Text != prompt {
		t.Fatalf("first prompt %+v", page.Bubbles)
	}
}

func TestMoltenNewChatRefusesWhenPermissionsAreNotAccepted(t *testing.T) {
	f, d := moltenReady(t)
	d.On(rpc.CreateSession(), func(rpctest.Call) rpctest.Reply { return rpctest.Reply{} })
	d.On(rpc.PushPermissions(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Body: map[string]any{"accepted": false}}
	})
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return moltenLanded("turn-new", "turn-new") })
	ws := t.TempDir()
	_, err := call(t, f.n, "conversation.new", moltenNewArgs(t, map[string]any{
		"workspace": ws, "prompt": "hi",
	}))
	if err == nil || !strings.Contains(err.Error(), "set permissions") {
		t.Fatalf("%v", err)
	}
	if len(d.CallsTo(rpc.SendMessage())) != 0 || len(d.CallsTo(rpc.SetSessionTitle())) != 0 {
		t.Fatal("a refused permission push was followed by a title or a send")
	}
}

func TestMoltenNewChatSandboxAndYoloStayInsideTheWindow(t *testing.T) {
	cases := []struct {
		doc, mode, policy string
	}{
		{`{"mode":"yolo_with_sandbox"}`, moltenAskEveryTime, moltenWorkspaceReadWrite},
		{`{"mode":"smart_auto_with_sandbox"}`, moltenAskEveryTime, moltenWorkspaceReadWrite},
		{`{"mode":"full_yolo"}`, moltenUnrestricted, moltenInsecureNone},
		{`{"mode":"yolo"}`, moltenAskEveryTime, moltenInsecureNone},
		{`{"mode":"smart_auto"}`, moltenAskEveryTime, moltenInsecureNone},
	}
	for _, c := range cases {
		t.Run(c.doc, func(t *testing.T) {
			f, d := moltenReady(t)
			onNewChat(d)
			pinModes(t, f.n, c.doc)
			ws := t.TempDir()
			if _, err := call(t, f.n, "conversation.new", moltenNewArgs(t, map[string]any{
				"workspace": ws, "prompt": "hi",
			})); err != nil {
				t.Fatal(err)
			}
			_, perms := pushOf(t, d.CallsTo(rpc.PushPermissions())[0].Body)
			user, _ := perms["userConfiguredPolicy"].(map[string]any)
			if perms["approvalMode"] != c.mode || user["type"] != c.policy {
				t.Fatalf("mode %v policy %#v", perms["approvalMode"], user)
			}
		})
	}
}

func TestMoltenNewChatManualPermissionsOverrideYolo(t *testing.T) {
	f, d := moltenReady(t)
	onNewChat(d)
	pinModes(t, f.n, `{"mode":"full_yolo"}`)
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, ".cursor"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".cursor", "permissions.json"), []byte(`{"approvalMode":"manual"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := call(t, f.n, "conversation.new", moltenNewArgs(t, map[string]any{
		"workspace": ws, "prompt": "hi",
	})); err != nil {
		t.Fatal(err)
	}
	_, perms := pushOf(t, d.CallsTo(rpc.PushPermissions())[0].Body)
	if perms["approvalMode"] != moltenAskEveryTime {
		t.Fatalf("manual file left %v", perms["approvalMode"])
	}
}

func TestMoltenNewChatUntrustedWorkspaceSendsNothing(t *testing.T) {
	f, d := moltenReady(t)
	onNewChat(d)
	pinModes(t, f.n, `{"mode":"ask_every_time","workspaceTrustEnabled":true}`)
	ws := t.TempDir()
	_, err := call(t, f.n, "conversation.new", moltenNewArgs(t, map[string]any{
		"workspace": ws, "prompt": "hi",
	}))
	if code(err) != protocol.CodeBadRequest || !strings.Contains(err.Error(), "not trusted") || !strings.Contains(err.Error(), "nothing was sent") {
		t.Fatalf("%v", err)
	}
	if len(d.CallsTo(rpc.CreateSession())) != 0 || len(d.CallsTo(rpc.PushPermissions())) != 0 {
		t.Fatal("an untrusted workspace reached the daemon")
	}
}

func TestMoltenNewChatTrustedWorkspaceMayOpen(t *testing.T) {
	f, d := moltenReady(t)
	onNewChat(d)
	pinModes(t, f.n, `{"mode":"ask_every_time","workspaceTrustEnabled":true}`)
	ws := t.TempDir()
	trust := map[string]any{"trusted": []any{map[string]any{"hostId": "local", "path": ws}}}
	raw, _ := json.Marshal(trust)
	if err := os.WriteFile(filepath.Join(filepath.Dir(f.n.moltenModesFile), "workspace-trust.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := call(t, f.n, "conversation.new", moltenNewArgs(t, map[string]any{
		"workspace": ws, "prompt": "hi",
	})); err != nil {
		t.Fatal(err)
	}
	if len(d.CallsTo(rpc.CreateSession())) != 1 {
		t.Fatal("a trusted workspace was not opened")
	}
}

func TestMoltenNewChatTitleIsTheFirstLine(t *testing.T) {
	f, d := moltenReady(t)
	onNewChat(d)
	ws := t.TempDir()
	long := strings.Repeat("名", 60)
	if _, err := call(t, f.n, "conversation.new", moltenNewArgs(t, map[string]any{
		"workspace": ws, "prompt": "\n  " + long,
	})); err != nil {
		t.Fatal(err)
	}
	title := decodeBody(t, d.CallsTo(rpc.SetSessionTitle())[0].Body)["title"].(string)
	if title != strings.Repeat("名", 45)+"..." || strings.Contains(title, "\n") {
		t.Fatalf("title %q", title)
	}
}

func TestMoltenFollowDraftsOnlyWhileWatched(t *testing.T) {
	f, d := moltenReady(t)
	s := moltenspec.Spec()
	watched := moltentest.Session{ID: "draft1", Title: "d", CreatedAt: 100, Turns: []moltentest.Turn{{
		User: moltentest.User("q"), Steps: []moltentest.Step{moltentest.Say("partial answer")},
	}}}
	other := moltentest.Session{ID: "draft2", Title: "d2", CreatedAt: 100, Turns: []moltentest.Turn{{
		User: moltentest.User("q"), Steps: []moltentest.Step{moltentest.Say("other answer")},
	}}}
	f.write(watched)
	f.write(other)
	onSessions(d,
		daemonRow("draft1", s.Enums.SessionRunning, s.List.RunningTurn, "t1"),
		daemonRow("draft2", s.Enums.SessionRunning, s.List.RunningTurn, "t2"),
	)
	f.step()
	sub := f.n.Hub.Subscribe(8)
	defer sub.Close()
	sub.Watch("draft1", true)
	f.n.moltenFollowDrafts(context.Background())
	ev := <-sub.Events()
	if !strings.Contains(string(ev.Data), "partial answer") || strings.Contains(string(ev.Data), "other answer") || !strings.Contains(string(ev.Data), `"generating":true`) {
		t.Fatalf("draft %s", ev.Data)
	}
	f.n.moltenFollowDrafts(context.Background())
	select {
	case ev := <-sub.Events():
		t.Fatalf("repeated draft %s", ev.Data)
	default:
	}
	sub.Watch("draft1", false)
	f.n.clearMoltenDraft("draft1")
	f.n.moltenFollowDrafts(context.Background())
	select {
	case ev := <-sub.Events():
		t.Fatalf("unwatched draft %s", ev.Data)
	default:
	}
}

func TestMoltenCurrentFromStickyAndStore(t *testing.T) {
	f, d := moltenReady(t)
	onGrokModels(d)
	onSessions(d, daemonRow("mol1", moltenspec.Spec().Enums.SessionIdle))
	f.step()
	fast := true
	f.n.moltenStickySet("mol1", "grok-4.7", "high", &fast)
	f.n.moltenStickySet("mol2", "grok-4.7", "low", nil)
	res, err := call(t, f.n, "cursor.models", `{"id":"mol1"}`)
	if err != nil {
		t.Fatal(err)
	}
	cur := currentOf(t, res)
	if cur.ModelID != "grok-4.7" || cur.Display != "Grok 4.7" || cur.Effort != "high" || cur.Fast == nil || !*cur.Fast {
		t.Fatalf("named %+v", cur)
	}
	res, err = call(t, f.n, "cursor.models", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	if cur := currentOf(t, res); cur.ModelID != "" {
		t.Fatalf("two choices were guessed: %+v", cur)
	}
	f.n.moltenStickyClear("mol2")
	res, err = call(t, f.n, "cursor.models", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	if cur := currentOf(t, res); cur.ModelID != "grok-4.7" || cur.Effort != "high" || cur.Fast == nil || !*cur.Fast {
		t.Fatalf("the only choice %+v", cur)
	}
	f.n.moltenStickyClear("mol1")
	stored := moltentest.Native("mol1")
	stored.Model = "grok-4.7"
	f.write(stored)
	res, err = call(t, f.n, "cursor.models", `{"id":"mol1"}`)
	if err != nil {
		t.Fatal(err)
	}
	if cur := currentOf(t, res); cur.ModelID != "grok-4.7" || cur.Display != "Grok 4.7" || cur.Effort != "" || cur.Fast != nil {
		t.Fatalf("store %+v", cur)
	}
}

// The daemon's session list is the model a conversation is on. It wins over
// a model id left in the session store. A row that names none uses the
// catalog default. A second read uses the cached list.
func TestMoltenCurrentFromSessionList(t *testing.T) {
	f, d := moltenReady(t)
	b := moltenspec.Spec()
	m := b.Models
	body := grokCatalog()
	rows, _ := body[m.Models].([]any)
	body[m.Models] = append([]any{map[string]any{m.ID: "auto-smart", m.Name: "Auto"}}, rows...)
	body[m.Default] = "auto-smart"
	d.On(rpc.ListModels(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Body: body}
	})
	onSessions(d,
		daemonRow("mol1", b.Enums.SessionIdle, m.Requested, map[string]any{
			m.ID: "grok-4.7",
			m.Params: []any{
				map[string]any{m.ParamID: "context", m.Value: "256k"},
				map[string]any{m.ParamID: "reasoning_effort", m.Value: "high"},
				map[string]any{m.ParamID: "fast", m.Value: "true"},
			},
		}),
		daemonRow("mol3", b.Enums.SessionIdle),
	)
	stored := moltentest.Native("mol1")
	stored.Model = "max-only"
	f.write(stored)
	f.step()
	res, err := call(t, f.n, "cursor.models", `{"id":"mol1"}`)
	if err != nil {
		t.Fatal(err)
	}
	cur := currentOf(t, res)
	if cur.ModelID != "grok-4.7" || cur.Display != "Grok 4.7" || cur.Effort != "high" || cur.Fast == nil || !*cur.Fast || cur.MaxMode {
		t.Fatalf("daemon %+v", cur)
	}
	before := len(d.CallsTo(rpc.ListSessions()))
	if _, err := call(t, f.n, "cursor.models", `{"id":"mol1"}`); err != nil {
		t.Fatal(err)
	}
	if got := len(d.CallsTo(rpc.ListSessions())); got != before {
		t.Fatalf("cached model listed sessions again: %d to %d", before, got)
	}
	res, err = call(t, f.n, "cursor.models", `{"id":"mol3"}`)
	if err != nil {
		t.Fatal(err)
	}
	cur = currentOf(t, res)
	if cur.ModelID != "auto-smart" || cur.Display != "Auto" || cur.Effort != "" || cur.Fast != nil {
		t.Fatalf("default %+v", cur)
	}
}

func currentOf(t *testing.T, res any) CurrentModel {
	t.Helper()
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		Current CurrentModel `json:"current"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	return body.Current
}

func TestMoltenAssistantDraftIgnoresToolLines(t *testing.T) {
	bubbles := []db.Bubble{
		{Role: "user", Text: "q"},
		{Role: "assistant", Text: "so far"},
		{Role: "tool", Text: "SECRET"},
	}
	text, _ := moltenAssistant(bubbles)
	if text != "so far" || strings.Contains(text, "SECRET") {
		t.Fatalf("%q", text)
	}
	previous := []db.Bubble{
		{Role: "user", Text: "first"},
		{Role: "assistant", Text: "previous reply"},
		{Role: "user", Text: "next"},
		{Role: "tool", Text: "SECRET"},
	}
	text, _ = moltenAssistant(previous)
	if text != "" || strings.Contains(text, "previous") {
		t.Fatalf("previous turn %q", text)
	}
	previous = append(previous, db.Bubble{Role: "assistant", Text: "now"})
	text, _ = moltenAssistant(previous)
	if text != "now" {
		t.Fatalf("this turn %q", text)
	}
}

func writeApproval(t *testing.T, ws, mode string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(ws, ".cursor"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".cursor", "permissions.json"), []byte(`{"approvalMode":"`+mode+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeTrust(t *testing.T, dir string, paths ...string) {
	t.Helper()
	var trusted []any
	for _, p := range paths {
		trusted = append(trusted, map[string]any{"hostId": "local", "path": p})
	}
	raw, err := json.Marshal(map[string]any{"trusted": trusted})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "workspace-trust.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestMoltenExecutionPreference(t *testing.T) {
	dir, workspace := t.TempDir(), t.TempDir()
	modes := filepath.Join(dir, "run-modes.json")
	check := func(pref string, want rpc.ExecMode) {
		t.Helper()
		got, err := moltenExecFrom(true, workspace, modes, pref)
		if err != nil || got != want {
			t.Fatalf("%s: %v %v", pref, got, err)
		}
	}
	check("full", rpc.ExecAsk)
	writeTrust(t, dir, workspace)
	check("full", rpc.ExecUnrestricted)
	writeApproval(t, workspace, "unrestricted")
	check("ask", rpc.ExecAsk)
	check("sandbox", rpc.ExecSandbox)
	writeApproval(t, workspace, "manual")
	check("full", rpc.ExecAsk)
	check("sandbox", rpc.ExecAsk)
	if err := os.WriteFile(modes, []byte(`{"workspaceTrustEnabled":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := moltenExecFrom(false, t.TempDir(), modes, "full"); err == nil {
		t.Fatal("untrusted workspace")
	}
}

func TestMoltenRemoteWorkspaceFileCannotRaise(t *testing.T) {
	f, d := moltenReady(t)
	onNewChat(d)
	pinModes(t, f.n, `{"mode":"ask_every_time"}`)
	ws := t.TempDir()
	writeApproval(t, ws, "unrestricted")
	cl, phone := moltenRemote(t, f.n)
	res := cl.do(signed(f.n, phone, "conversation.new", moltenNewArgs(t, map[string]any{
		"workspace": ws, "prompt": "hi",
	})))
	if !res.OK {
		t.Fatalf("%+v", res)
	}
	_, perms := pushOf(t, d.CallsTo(rpc.PushPermissions())[0].Body)
	if perms["approvalMode"] != moltenAskEveryTime {
		t.Fatalf("remote file raised the mode to %v", perms["approvalMode"])
	}
}

func TestMoltenRemoteTrustedWorkspaceMayRaise(t *testing.T) {
	f, d := moltenReady(t)
	onNewChat(d)
	pinModes(t, f.n, `{"mode":"ask_every_time"}`)
	ws := t.TempDir()
	writeApproval(t, ws, "unrestricted")
	writeTrust(t, filepath.Dir(f.n.moltenModesFile), ws)
	cl, phone := moltenRemote(t, f.n)
	res := cl.do(signed(f.n, phone, "conversation.new", moltenNewArgs(t, map[string]any{
		"workspace": ws, "prompt": "hi",
	})))
	if !res.OK {
		t.Fatalf("%+v", res)
	}
	_, perms := pushOf(t, d.CallsTo(rpc.PushPermissions())[0].Body)
	if perms["approvalMode"] != moltenUnrestricted {
		t.Fatalf("trusted workspace stayed %v", perms["approvalMode"])
	}
}

func TestMoltenRemoteFullYoloMayStayUnrestricted(t *testing.T) {
	f, d := moltenReady(t)
	onNewChat(d)
	pinModes(t, f.n, `{"mode":"full_yolo"}`)
	ws := t.TempDir()
	writeApproval(t, ws, "unrestricted")
	cl, phone := moltenRemote(t, f.n)
	res := cl.do(signed(f.n, phone, "conversation.new", moltenNewArgs(t, map[string]any{
		"workspace": ws, "prompt": "hi",
	})))
	if !res.OK {
		t.Fatalf("%+v", res)
	}
	_, perms := pushOf(t, d.CallsTo(rpc.PushPermissions())[0].Body)
	if perms["approvalMode"] != moltenUnrestricted {
		t.Fatalf("global full_yolo became %v", perms["approvalMode"])
	}
}

func TestMoltenLocalWorkspaceFileMayRaise(t *testing.T) {
	f, d := moltenReady(t)
	onNewChat(d)
	pinModes(t, f.n, `{"mode":"ask_every_time"}`)
	ws := t.TempDir()
	writeApproval(t, ws, "unrestricted")
	if _, err := call(t, f.n, "conversation.new", moltenNewArgs(t, map[string]any{
		"workspace": ws, "prompt": "hi",
	})); err != nil {
		t.Fatal(err)
	}
	_, perms := pushOf(t, d.CallsTo(rpc.PushPermissions())[0].Body)
	if perms["approvalMode"] != moltenUnrestricted {
		t.Fatalf("local file left %v", perms["approvalMode"])
	}
}

func TestMoltenRemoteManualStillLowers(t *testing.T) {
	f, d := moltenReady(t)
	onNewChat(d)
	pinModes(t, f.n, `{"mode":"full_yolo"}`)
	ws := t.TempDir()
	writeApproval(t, ws, "manual")
	cl, phone := moltenRemote(t, f.n)
	res := cl.do(signed(f.n, phone, "conversation.new", moltenNewArgs(t, map[string]any{
		"workspace": ws, "prompt": "hi",
	})))
	if !res.OK {
		t.Fatalf("%+v", res)
	}
	_, perms := pushOf(t, d.CallsTo(rpc.PushPermissions())[0].Body)
	if perms["approvalMode"] != moltenAskEveryTime {
		t.Fatalf("manual file left %v", perms["approvalMode"])
	}
}

func TestWorkspaceTrustResolvesBothSides(t *testing.T) {
	dir := t.TempDir()
	trusted := filepath.Join(dir, "trusted")
	if err := os.Mkdir(trusted, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	escape := filepath.Join(trusted, "escape")
	if err := os.Symlink(outside, escape); err != nil {
		t.Fatal(err)
	}
	writeTrust(t, dir, trusted)
	if !workspaceTrusted(dir, trusted) {
		t.Fatal("the listed directory was not trusted")
	}
	if workspaceTrusted(dir, escape) {
		t.Fatal("a symlink out of the listed directory was trusted")
	}
	broken := filepath.Join(dir, "broken")
	if err := os.Symlink(filepath.Join(dir, "missing"), broken); err != nil {
		t.Fatal(err)
	}
	if workspaceTrusted(dir, broken) {
		t.Fatal("a path that does not resolve was trusted")
	}
}

func TestReadCappedFileRejectsLinksAndSpecials(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real.json")
	if err := os.WriteFile(real, []byte(`{"approvalMode":"unrestricted"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if _, err := readCappedFile(link); err == nil {
		t.Fatal("a symlink was read")
	}
	if readApproval(link) != "" {
		t.Fatal("a symlinked permissions file was accepted")
	}
	big := filepath.Join(dir, "big.json")
	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxReadFile + 2); err != nil {
		t.Fatal(err)
	}
	f.Close()
	raw, err := readCappedFile(big)
	if err != nil || len(raw) <= maxReadFile {
		t.Fatalf("oversize read %d %v", len(raw), err)
	}
}
