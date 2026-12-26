package node

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/adapters/v3_23_12"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/cursor/launch"
	"github.com/Miks221/tether-public/internal/cursor/launch/launchtest"
	"github.com/Miks221/tether-public/internal/protocol"
)

type fakeCursor struct {
	mu       sync.Mutex
	running  bool
	pid      int
	launches int
	restarts int
	opened   []string
	urls     []string
	openErr  error
}

func (f *fakeCursor) Find() (launch.Process, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return launch.Process{PID: f.pid}, f.running, nil
}

func (f *fakeCursor) Launch(context.Context, ...string) (launch.Process, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.launches++
	f.running, f.pid = true, 1000+f.launches
	return launch.Process{PID: f.pid}, nil
}

func (f *fakeCursor) Restart(context.Context) (launch.Process, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.restarts++
	f.running, f.pid = true, 2000+f.restarts
	return launch.Process{PID: f.pid}, nil
}

func (f *fakeCursor) Open(_ context.Context, path string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := launch.CheckOpenPath(path); err != nil {
		return err
	}
	f.opened = append(f.opened, path)
	return f.openErr
}

func (f *fakeCursor) OpenURL(_ context.Context, u string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := launch.CheckDeeplink(u); err != nil {
		return err
	}
	f.urls = append(f.urls, u)
	return nil
}

func (f *fakeCursor) Version() string { return "3.23.12" }
func (f *fakeCursor) DebugPort() int  { return 9333 }

func status(t *testing.T, n *Node) CursorStatus {
	t.Helper()
	res, err := call(t, n, "cursor.status", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	return res.(CursorStatus)
}

// loadingHistory is a history whose list waits until its caller gives up,
// as a cold load of a large state.vscdb right after a start does.
type loadingHistory struct{ fakeHistory }

func (*loadingHistory) List(ctx context.Context, _ db.ListOptions) ([]db.Conversation, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// TestCursorStatusDoesNotWaitOnALoadingHistory: with no window reporting the
// conversation in front, cursor.status falls back to the latest one in the
// history, but answers without it while the history is still loading.
func TestCursorStatusDoesNotWaitOnALoadingHistory(t *testing.T) {
	n, _ := newTestNode(t)
	n.SetCursor(&fakeCursor{running: true, pid: 42})
	n.SetHistory(&loadingHistory{})
	old := statusLatestWait
	statusLatestWait = 50 * time.Millisecond
	t.Cleanup(func() { statusLatestWait = old })
	type answer struct {
		res any
		err error
	}
	got := make(chan answer, 1)
	go func() {
		res, err := call(t, n, "cursor.status", `{}`)
		got <- answer{res, err}
	}()
	select {
	case a := <-got:
		st, ok := a.res.(CursorStatus)
		if a.err != nil || !ok || !st.Running || st.PID != 42 || st.ActiveConversation != "" || st.ActiveConversationSource != "" {
			t.Fatalf("status while the history loads: %+v %v", a.res, a.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cursor.status waited on the loading history")
	}
}

func TestCursorStatusRestartOpen(t *testing.T) {
	n, _ := newTestNode(t)
	fc := &fakeCursor{running: true, pid: 42}
	n.SetCursor(fc)
	n.SetHistory(&fakeHistory{list: []db.Conversation{{ID: "c-latest", UpdatedAt: 9}}})
	hook(t, n, "afterAgentResponse", `{"conversation_id":"c-other","text":"x"}`)
	st := status(t, n)
	if !st.Running || st.PID != 42 || st.Version != "3.23.12" || st.DebugPort != 9333 || st.Adapter.Version != "3.23.12" {
		t.Fatalf("status %+v", st)
	}
	if !st.Generating || st.ActiveConversation != "c-latest" || st.ActiveConversationSource != "db-latest" {
		t.Fatalf("generating / active fallback: %+v", st)
	}
	sub := n.Hub.Subscribe(8)
	defer sub.Close()
	res, err := call(t, n, "cursor.restart", `{}`)
	if err != nil || fc.restarts != 1 {
		t.Fatalf("restart: %v %v", res, err)
	}
	if ev := next(t, sub); ev.Type != protocol.EventCursorStarted {
		t.Fatalf("restart must announce cursor.started, got %s", ev.Type)
	}
	// without an agent window a folder is not opened at all: never a
	// classic window of its own
	dir := t.TempDir()
	if _, err := call(t, n, "cursor.open", `{"path":`+jsonString(dir)+`}`); code(err) != protocol.CodeUnavailable || len(fc.opened) != 0 {
		t.Fatalf("open without an agent window: %v %v", err, fc.opened)
	}
	for _, bad := range []string{`{}`, `{"path":"relative"}`, `{"path":"\\\\host\\share"}`} {
		if _, err := call(t, n, "cursor.open", bad); code(err) != protocol.CodeBadRequest {
			t.Fatalf("open %s: %v", bad, err)
		}
	}
}

// cursor.open starts a new agent in the folder in the agent window, even
// when a classic window has the folder open.
func TestCursorOpenStartsANewAgent(t *testing.T) {
	n := startBridgeNode(t)
	fc := &fakeCursor{running: true}
	n.SetCursor(fc)
	dir := t.TempDir()
	classic, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{Workspace: workspaceURIPath(dir), WindowID: 1})
	if err != nil {
		t.Fatal(err)
	}
	classic.send(BridgeState{Focused: true})
	agents, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{WindowID: 2})
	if err != nil {
		t.Fatal(err)
	}
	// an agent window still starting up is waited for
	agents.send(BridgeState{Glass: true})
	waitFor(t, time.Second, func() bool { return n.br.glass() != nil && n.br.count() == 2 })
	time.AfterFunc(300*time.Millisecond, func() { agents.send(BridgeState{Glass: true, GlassReady: true}) })
	if _, err := call(t, n, "cursor.open", `{"path":`+jsonString(dir)+`}`); err != nil {
		t.Fatal(err)
	}
	if !n.br.glass().snapshot().GlassReady {
		t.Fatal("cursor.open did not wait for the agent window to be ready")
	}
	want := `new_agent {"folder":` + jsonString(fileURI(dir)) + `}`
	if ops := agents.opList(); len(ops) != 1 || ops[0] != want || len(classic.opList()) != 0 || len(fc.opened) != 0 {
		t.Fatalf("agent window ops %v (want %s), classic %v, opened %v", ops, want, classic.opList(), fc.opened)
	}
	// no folder given: [workspace] default
	n.cfg.Workspace.Default = dir
	res, err := call(t, n, "cursor.open", `{}`)
	if raw, _ := json.Marshal(res); err != nil || !strings.Contains(string(raw), `"path":`+jsonString(dir)) {
		t.Fatalf("open the default: %s %v", raw, err)
	}
	if ops := agents.opList(); len(ops) != 2 || ops[1] != want {
		t.Fatalf("agent window ops %v (want %s)", ops, want)
	}
	// a new agent takes a folder, never a file
	file := filepath.Join(dir, "notes.code-workspace")
	if err := os.WriteFile(file, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := call(t, n, "cursor.open", `{"path":`+jsonString(file)+`}`); code(err) != protocol.CodeBadRequest {
		t.Fatalf("open a file: %v", err)
	}
	// a draft in front holding text is refused, and said so
	agents.mu.Lock()
	agents.reply = func(string, json.RawMessage) (any, string) { return nil, "draft" }
	agents.mu.Unlock()
	if _, err := call(t, n, "cursor.open", `{"path":`+jsonString(dir)+`}`); code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "unsent draft") {
		t.Fatalf("open over a draft: %v", err)
	}
	if len(agents.opList()) != 3 || len(classic.opList()) != 0 || len(fc.opened) != 0 {
		t.Fatalf("agent window ops %v, classic %v, opened %v", agents.opList(), classic.opList(), fc.opened)
	}
}

func TestFileURI(t *testing.T) {
	for in, want := range map[string]string{`/Users/me/My Proj`: "file:///Users/me/My%20Proj", `C:\Users\me\proj`: "file:///C:/Users/me/proj"} {
		if filepath.Separator == '/' && strings.Contains(in, `\`) {
			continue
		}
		if got := fileURI(in); got != want {
			t.Errorf("fileURI(%q) = %q, want %q", in, got, want)
		}
	}
}

func jsonString(s string) string {
	raw, _ := json.Marshal(s)
	return string(raw)
}

func TestWatchLaunchesAndAnnouncesTransitions(t *testing.T) {
	cfg := testConfig(t)
	cfg.Cursor.Watch = true
	n, err := New(cfg, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	fc := &fakeCursor{}
	n.SetCursor(fc)
	n.cursorPoll = 20 * time.Millisecond
	n.launchBackoff = 10 * time.Millisecond
	sub := n.Hub.Subscribe(16)
	defer sub.Close()
	if err := n.Start(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, time.Second, func() bool { return status(t, n).Running })
	fc.mu.Lock()
	fc.running = false // Cursor quit
	fc.mu.Unlock()
	var seq []string
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !strings.HasSuffix(strings.Join(seq, ","), protocol.EventCursorExited+","+protocol.EventCursorStarted) {
		select {
		case ev := <-sub.Events():
			seq = append(seq, ev.Type)
		case <-time.After(50 * time.Millisecond):
		}
	}
	if !strings.HasSuffix(strings.Join(seq, ","), protocol.EventCursorExited+","+protocol.EventCursorStarted) {
		t.Fatalf("want an exit followed by a relaunch, got %v", seq)
	}
	fc.mu.Lock()
	launches := fc.launches
	fc.mu.Unlock()
	if launches != 2 {
		t.Fatalf("launches: %d", launches)
	}
}

func TestWatchOffNeverLaunches(t *testing.T) {
	n, _ := newTestNode(t)
	fc := &fakeCursor{}
	n.SetCursor(fc)
	n.cursorPoll = 10 * time.Millisecond
	if err := n.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if fc.launches != 0 {
		t.Fatal("cursor.watch=false must not launch Cursor")
	}
}

func waitFor(t *testing.T, limit time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("condition not met within %v", limit)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestCursorRelaunchedWithin15s is the spec scenario with a real launcher on
// a fake Cursor executable: nothing runs, cursor.watch is on, the node starts
// it (without a debug port, the default), and starts it again after it is
// killed.
func TestCursorRelaunchedWithin15s(t *testing.T) {
	exe, log := launchtest.Install(t)
	launchtest.StayUp(t) // without the debug port every start is a main instance
	ws := t.TempDir()
	cfg := testConfig(t)
	cfg.Cursor.Watch = true
	cfg.Cursor.Executable = exe
	cfg.Cursor.Workspaces = []string{ws}
	if cfg.Cursor.DebugPort != 0 {
		t.Fatalf("the default debug port is %d", cfg.Cursor.DebugPort)
	}
	logs := &syncBuffer{}
	n, err := New(cfg, Options{Logger: slog.New(slog.NewJSONHandler(logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("node log:\n%s\ncalls: %+v", logs.String(), launchtest.Calls(t, log))
		}
	})
	if err := n.Start(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 15*time.Second, func() bool { return status(t, n).Running })
	first := status(t, n).PID
	var calls []launchtest.Call
	waitFor(t, 5*time.Second, func() bool { calls = launchtest.Calls(t, log); return len(calls) > 0 })
	if calls[0].PID != first || len(calls[0].Args) != 1 || calls[0].Args[0] != ws {
		t.Fatalf("launch args: %+v (status pid %d)", calls, first)
	}
	p, err := os.FindProcess(first)
	if err != nil {
		t.Fatal(err)
	}
	_ = p.Kill()
	waitFor(t, 15*time.Second, func() bool { s := status(t, n); return s.Running && s.PID != first })
	waitFor(t, 5*time.Second, func() bool { return len(launchtest.Calls(t, log)) >= 2 })
	if !strings.EqualFold(filepath.Base(exe), filepath.Base(cfg.Cursor.Executable)) {
		t.Fatal("unexpected executable")
	}
}

// sampleInstall copies the adapter's synthetic Cursor install (never a real
// one) to the resources/app of a made-up executable and points cfg at it.
// The executable has no .exe, so no real Cursor process carries its name.
func sampleInstall(t *testing.T, cfg *config.Node) string {
	t.Helper()
	cfg.Cursor.Executable = filepath.Join(t.TempDir(), "cursor", "bin", "Cursor")
	app := launch.AppDir(cfg.Cursor.Executable)
	src := filepath.Join("..", "cursor", "adapters", "v3_23_12", "testdata", "install", "resources", "app")
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		out := filepath.Join(app, rel)
		if d.IsDir() {
			return os.MkdirAll(out, 0o700)
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(out, raw, 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
	return app
}

// patchSample applies the 3.23.12 patch as `tether cursor patch apply` does:
// the script carries keyHex and the backup sits where the node looks for it.
func patchSample(t *testing.T, cfg config.Node, app, keyHex string) {
	t.Helper()
	key, err := hex.DecodeString(keyHex)
	if err != nil {
		t.Fatal(err)
	}
	in := v3_23_12.New(app, filepath.Join(cfg.PatchBackupDir(), v3_23_12.Version))
	if _, err := in.Apply(adapters.ApplyOptions{BridgeURL: "ws://127.0.0.1:7421/bridge", Key: key}); err != nil {
		t.Fatal(err)
	}
}

func writeBridgeKey(t *testing.T, cfg config.Node, keyHex string) {
	t.Helper()
	if err := os.MkdirAll(cfg.Paths.Config, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.BridgeKeyPath(), []byte(keyHex+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// startAdapterNode runs a node on cfg with a fake Cursor process, logging
// from level up.
func startAdapterNode(t *testing.T, cfg config.Node, level slog.Level) (*Node, *syncBuffer) {
	t.Helper()
	logs := &syncBuffer{}
	n, err := New(cfg, Options{Logger: slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: level}))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Close)
	n.SetCursor(&fakeCursor{running: true, pid: 42})
	if err := n.Start(); err != nil {
		t.Fatal(err)
	}
	return n, logs
}

// adapterChecks counts the completed checks of an install in the log; each
// line is written after the cache it reports.
func adapterChecks(logs *syncBuffer) int {
	return strings.Count(logs.String(), `"msg":"cursor adapter checked"`)
}

// cursor.status reports the adapter's own Verify of the install the node
// manages: checked at start and again when a bridge connects, answered from
// that cache in between.
func TestAdapterStatusIsCheckedAtStartAndOnBridgeConnect(t *testing.T) {
	cfg := testConfig(t)
	app := sampleInstall(t, &cfg)
	writeBridgeKey(t, cfg, bridgeKeyHex)
	n, logs := startAdapterNode(t, cfg, slog.LevelInfo)
	waitFor(t, 5*time.Second, func() bool { return adapterChecks(logs) == 1 })
	if a := status(t, n).Adapter; a.Patched || a.Verified || a.Version != "3.23.12" {
		t.Fatalf("an unpatched install: %+v", a)
	}
	patchSample(t, cfg, app, bridgeKeyHex)
	for i := 0; i < 3; i++ {
		if a := status(t, n).Adapter; a.Patched || a.Verified {
			t.Fatalf("cursor.status must answer from the last check: %+v", a)
		}
	}
	if got := adapterChecks(logs); got != 1 {
		t.Fatalf("cursor.status ran a check: %d checks", got)
	}
	if _, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{WindowID: 1, Version: "3.23.12"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, func() bool { return adapterChecks(logs) == 2 })
	if a := status(t, n).Adapter; !a.Patched || !a.Verified {
		t.Fatalf("after the bridge connected: %+v", a)
	}
}

// Without bridge.key the tag still counts as patched but nothing is verified;
// a key other than the script's fails verification. No key reaches the log.
func TestAdapterVerifiedNeedsTheScriptsBridgeKey(t *testing.T) {
	cfg := testConfig(t)
	app := sampleInstall(t, &cfg)
	patchSample(t, cfg, app, bridgeKeyHex)
	n, logs := startAdapterNode(t, cfg, slog.LevelDebug)
	waitFor(t, 5*time.Second, func() bool { return adapterChecks(logs) == 1 })
	if a := status(t, n).Adapter; !a.Patched || a.Verified {
		t.Fatalf("no bridge.key: want patched and not verified, got %+v", a)
	}
	other := strings.Repeat("cd", 32)
	for i, k := range []struct {
		hex      string
		verified bool
	}{{other, false}, {bridgeKeyHex, true}} {
		writeBridgeKey(t, cfg, k.hex)
		if _, err := dialBridge(t, n, k.hex, BridgeHello{WindowID: i + 1, Version: "3.23.12"}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, 5*time.Second, func() bool { return adapterChecks(logs) == i+2 })
		if a := status(t, n).Adapter; !a.Patched || a.Verified != k.verified {
			t.Fatalf("bridge.key %d: want patched, verified %v; got %+v", i, k.verified, a)
		}
	}
	if out := logs.String(); strings.Contains(out, bridgeKeyHex) || strings.Contains(out, other) {
		t.Fatal("a bridge key reached the log")
	}
}

// Without an install at cursor.executable, or for a Cursor version no
// adapter supports (even one carrying the tag), both stay false and nothing
// about it is logged above debug.
func TestAdapterStatusWithoutAnInstallOrAdapter(t *testing.T) {
	for name, setup := range map[string]func(*testing.T, *config.Node){
		"no install": func(*testing.T, *config.Node) {}, // testConfig names a missing executable
		"no adapter": func(t *testing.T, cfg *config.Node) {
			app := sampleInstall(t, cfg)
			patchSample(t, *cfg, app, bridgeKeyHex)
			pj := filepath.Join(app, "product.json")
			raw, err := os.ReadFile(pj)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(pj, []byte(strings.Replace(string(raw), `"version": "3.23.12"`, `"version": "3.99.0"`, 1)), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := testConfig(t)
			setup(t, &cfg)
			writeBridgeKey(t, cfg, bridgeKeyHex)
			n, logs := startAdapterNode(t, cfg, slog.LevelDebug)
			waitFor(t, 5*time.Second, func() bool { return strings.Contains(logs.String(), `"msg":"cursor adapter not checked"`) })
			if a := status(t, n).Adapter; a.Patched || a.Verified {
				t.Fatalf("want neither patched nor verified, got %+v", a)
			}
			for _, line := range strings.Split(logs.String(), "\n") {
				if strings.Contains(line, "cursor adapter") && !strings.Contains(line, `"level":"DEBUG"`) {
					t.Fatalf("logged above debug: %s", line)
				}
			}
		})
	}
}

// A node.toml that still sets cursor.debug_port (written before it was off
// by default) gets one warning at start; without the port there is none.
func TestStartWarnsWhileTheDebugPortIsOn(t *testing.T) {
	for _, port := range []int{0, 9333} {
		t.Run(fmt.Sprintf("debug_port=%d", port), func(t *testing.T) {
			cfg := testConfig(t)
			cfg.Cursor.DebugPort = port
			_, logs := startAdapterNode(t, cfg, slog.LevelInfo)
			got := 0
			for _, line := range strings.Split(logs.String(), "\n") {
				if strings.Contains(line, `"level":"WARN"`) && strings.Contains(line, config.DebugPortWarning) {
					got++
				}
			}
			if want := map[bool]int{false: 0, true: 1}[port > 0]; got != want {
				t.Fatalf("%d warnings, want %d:\n%s", got, want, logs.String())
			}
		})
	}
}

// cursor.status carries adapter.verified and adapter.patched, and elevated
// only when the node runs elevated, which Start warns about once.
func TestCursorStatusJSONCarriesAdapterAndElevation(t *testing.T) {
	const warning = `"level":"WARN","msg":"node runs elevated: the Cursor it starts will run as administrator; start tether from a normal shell or the scheduled task"`
	for _, elevated := range []bool{false, true} {
		t.Run(fmt.Sprintf("elevated=%v", elevated), func(t *testing.T) {
			was := runsElevated
			runsElevated = func() bool { return elevated }
			t.Cleanup(func() { runsElevated = was })
			cfg := testConfig(t)
			app := sampleInstall(t, &cfg)
			patchSample(t, cfg, app, bridgeKeyHex)
			writeBridgeKey(t, cfg, bridgeKeyHex)
			n, logs := startAdapterNode(t, cfg, slog.LevelInfo)
			waitFor(t, 5*time.Second, func() bool { return adapterChecks(logs) == 1 })
			res, err := call(t, n, "cursor.status", `{}`)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(res)
			if err != nil {
				t.Fatal(err)
			}
			var got map[string]json.RawMessage
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatal(err)
			}
			for _, k := range []string{"running", "pid", "version", "debug_port", "adapter", "bridge_connected", "generating"} {
				if _, ok := got[k]; !ok {
					t.Fatalf("cursor.status lacks %q: %s", k, raw)
				}
			}
			if a := string(got["adapter"]); a != `{"version":"3.23.12","verified":true,"patched":true}` {
				t.Fatalf("adapter: %s", a)
			}
			if e, ok := got["elevated"]; elevated && string(e) != "true" || !elevated && ok {
				t.Fatalf("elevated: %s", raw)
			}
			if c := strings.Count(logs.String(), warning); elevated && c != 1 || !elevated && c != 0 {
				t.Fatalf("%d elevation warnings:\n%s", c, logs.String())
			}
		})
	}
}
