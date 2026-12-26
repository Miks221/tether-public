package launch

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/launch/launchtest"
)

func TestMain(m *testing.M) {
	launchtest.MaybeRun()
	os.Exit(m.Run())
}

func TestMainProcessSelection(t *testing.T) {
	exe := `C:\Users\me\AppData\Local\Programs\cursor\Cursor.exe`
	other := `C:\elsewhere\Cursor.exe`
	t0 := time.Unix(1_000, 0)
	procs := []ProcInfo{
		{PID: 4, PPID: 0, Exe: `C:\Windows\explorer.exe`},
		{PID: 100, PPID: 4, Exe: strings.ToLower(exe), CmdLine: `"` + exe + `"`, Started: t0},
		{PID: 101, PPID: 100, Exe: exe, CmdLine: exe + ` --type=renderer --user-data-dir=x`, Started: t0.Add(time.Second)},
		{PID: 102, PPID: 100, Exe: exe, CmdLine: exe + ` --type=gpu-process`, Started: t0.Add(time.Second)},
		{PID: 103, PPID: 100, Exe: exe, CmdLine: exe + ` c:\some\workspace`, Started: t0.Add(time.Second)},
		{PID: 200, PPID: 50, Exe: exe, CmdLine: exe + ` --open-url -- cursor://anysphere.cursor-deeplink/prompt?text=x`, Started: t0.Add(time.Minute)},
		{PID: 300, PPID: 4, Exe: other, CmdLine: other, Started: t0.Add(-time.Hour)},
	}
	p, ok := MainProcess(procs, exe)
	if !ok || p.PID != 100 {
		t.Fatalf("want pid 100, got %+v %v", p, ok)
	}
	if _, ok := MainProcess([]ProcInfo{procs[2], procs[3], procs[5]}, exe); ok {
		t.Fatal("renderer / gpu children and deeplink forwarders are never the main process")
	}
	// unix: no image path, only the command line
	unix := []ProcInfo{
		{PID: 10, PPID: 1, CmdLine: "/Applications/Cursor.app/Contents/MacOS/Cursor"},
		{PID: 11, PPID: 10, CmdLine: "/Applications/Cursor.app/Contents/Frameworks/Cursor Helper (Renderer).app/Contents/MacOS/Cursor Helper (Renderer) --type=renderer"},
		{PID: 12, PPID: 1, CmdLine: "/Applications/Cursor.app/Contents/MacOS/CursorX"},
	}
	if p, ok := MainProcess(unix, "/Applications/Cursor.app/Contents/MacOS/Cursor"); !ok || p.PID != 10 {
		t.Fatalf("unix main: %+v %v", p, ok)
	}
}

// waitCalls waits until the fake has recorded n starts: the process can be
// visible a moment before it has written its record.
func waitCalls(t *testing.T, log string, n int) []launchtest.Call {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		calls := launchtest.Calls(t, log)
		if len(calls) >= n || time.Now().After(deadline) {
			return calls
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func newFake(t *testing.T) (*Launcher, string, string) {
	t.Helper()
	exe, log := launchtest.Install(t)
	ws := filepath.Join(t.TempDir(), "work space")
	if err := os.MkdirAll(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ELECTRON_RUN_AS_NODE", "1") // must not leak into Cursor
	l := New(Options{Executable: exe, Workspaces: []string{ws}, DebugPort: 9555, Grace: 300 * time.Millisecond})
	return l, log, ws
}

func TestLaunchFindAndArguments(t *testing.T) {
	l, log, ws := newFake(t)
	if _, ok, err := l.Find(); err != nil || ok {
		t.Fatalf("nothing should run yet: %v %v", ok, err)
	}
	p, err := l.Launch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	found, ok, err := l.Find()
	if err != nil || !ok || found.PID != p.PID {
		t.Fatalf("launched pid %d, found %+v %v %v", p.PID, found, ok, err)
	}
	calls := waitCalls(t, log, 1)
	if len(calls) != 1 {
		t.Fatalf("calls: %+v", calls)
	}
	args := calls[0].Args
	if len(args) != 2 || args[0] != "--remote-debugging-port=9555" || args[1] != ws {
		t.Fatalf("args: %q", args)
	}
	if calls[0].ElectronRunAsNode != "" {
		t.Fatal("ELECTRON_RUN_AS_NODE leaked into the launched Cursor")
	}
}

// Without a debug port Cursor is launched with its workspaces only: no
// --remote-debugging-port, through which any local process could drive it.
func TestLaunchWithoutADebugPort(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "Cursor")
	if err := os.WriteFile(exe, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	ws := t.TempDir()
	l := New(Options{Executable: exe, Workspaces: []string{ws}})
	var got []string
	l.start = func(_ string, args, _ []string) (int, error) { got = args; return 4242, nil }
	l.list = func(string) ([]ProcInfo, error) { return []ProcInfo{{PID: 4242, Exe: exe, CmdLine: exe}}, nil }
	if _, err := l.Launch(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != ws {
		t.Fatalf("args: %q", got)
	}
}

func TestGracefulRestartRefusal(t *testing.T) {
	executable := filepath.Join(t.TempDir(), "Synthetic")
	app := New(Options{Executable: executable, GracefulOnly: true})
	app.list = func(string) ([]ProcInfo, error) {
		return []ProcInfo{{PID: 42, Exe: executable}}, nil
	}
	app.stop = func(context.Context, int, time.Duration) error { return os.ErrPermission }
	app.start = func(string, []string, []string) (int, error) {
		t.Fatal("launched after a refused quit")
		return 0, nil
	}
	if _, err := app.Restart(context.Background()); err == nil {
		t.Fatal("refusal should stop restart")
	}
}

func TestRestartReplacesTheProcess(t *testing.T) {
	l, _, _ := newFake(t)
	first, err := l.Launch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	second, err := l.Restart(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if second.PID == first.PID || alive(first.PID) {
		t.Fatalf("restart kept the old process: %d -> %d", first.PID, second.PID)
	}
	if p, ok, _ := l.Find(); !ok || p.PID != second.PID {
		t.Fatalf("after restart: %+v %v", p, ok)
	}
}

func TestRestartWithRunsBetweenWhileStopped(t *testing.T) {
	l, _, _ := newFake(t)
	first, err := l.Launch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var sawStopped bool
	if err := l.RestartWith(context.Background(), func() error {
		sawStopped = !alive(first.PID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !sawStopped {
		t.Fatal("between ran while the old process was still up")
	}
	if p, ok, _ := l.Find(); !ok || p.PID == first.PID {
		t.Fatalf("did not relaunch: %+v %v", p, ok)
	}
}

func TestOpenPath(t *testing.T) {
	l, log, _ := newFake(t)
	target := filepath.Join(t.TempDir(), "notes.md")
	if err := os.WriteFile(target, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// not running: launches with the debug port and the path
	if err := l.Open(context.Background(), target); err != nil {
		t.Fatal(err)
	}
	calls := waitCalls(t, log, 1)
	if len(calls) != 1 || calls[0].Args[0] != "--remote-debugging-port=9555" || calls[0].Args[len(calls[0].Args)-1] != target {
		t.Fatalf("cold open: %+v", calls)
	}
	// running: a second instance carries just the path and exits
	if err := l.Open(context.Background(), filepath.Dir(target)); err != nil {
		t.Fatal(err)
	}
	calls = waitCalls(t, log, 2)
	if len(calls) != 2 || len(calls[1].Args) != 1 || calls[1].Args[0] != filepath.Dir(target) {
		t.Fatalf("warm open: %+v", calls)
	}
}

func TestOpenRejectsUnsafePaths(t *testing.T) {
	l, log, _ := newFake(t)
	missing := filepath.Join(t.TempDir(), "absent")
	unsafe := []string{"", "relative/dir", "--install-extension=x", "-n", missing, filepath.Join(t.TempDir(), "a\nb"), "C:\\x\x00y",
		`\\attacker.example\share\x`, `//attacker.example/share/x`, `\\?\C:\Windows`}
	for _, p := range unsafe {
		if err := l.Open(context.Background(), p); err == nil {
			t.Fatalf("path %q accepted", p)
		}
	}
	if len(launchtest.Calls(t, log)) != 0 {
		t.Fatal("a rejected path must not start anything")
	}
}

func TestOpenURL(t *testing.T) {
	var got []string
	l := New(Options{Executable: filepath.Join(t.TempDir(), "Cursor")})
	l.openURL = func(u string) error { got = append(got, u); return nil }
	good := "cursor://anysphere.cursor-deeplink/prompt?text=hello%20world"
	if err := l.OpenURL(context.Background(), good); err != nil || len(got) != 1 || got[0] != good {
		t.Fatalf("dispatch: %v %v", err, got)
	}
	for _, bad := range []string{"https://example.com", "file:///etc/passwd", "cursor:/x", "javascript:alert(1)", "cursor://x\ny", ""} {
		if err := l.OpenURL(context.Background(), bad); err == nil {
			t.Fatalf("url %q accepted", bad)
		}
	}
	if len(got) != 1 {
		t.Fatalf("rejected urls dispatched: %v", got)
	}
}

func TestVersionFromProductJSON(t *testing.T) {
	dir := t.TempDir()
	var exe, product string
	if runtime.GOOS == "darwin" {
		exe = filepath.Join(dir, "Cursor.app", "Contents", "MacOS", "Cursor")
		product = filepath.Join(dir, "Cursor.app", "Contents", "Resources", "app", "product.json")
	} else {
		exe = filepath.Join(dir, "Cursor.exe")
		product = filepath.Join(dir, "resources", "app", "product.json")
	}
	if AppDir(exe) != filepath.Dir(product) {
		t.Fatalf("app dir %q, want %q", AppDir(exe), filepath.Dir(product))
	}
	if err := os.MkdirAll(filepath.Dir(product), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(product, []byte(`{"nameShort":"Cursor","version":"3.23.12","checksums":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if v := New(Options{Executable: exe}).Version(); v != "3.23.12" {
		t.Fatalf("version %q", v)
	}
	if v := New(Options{Executable: filepath.Join(dir, "missing", "Cursor.exe")}).Version(); v != "" {
		t.Fatalf("missing install must report no version, got %q", v)
	}
}

// On macOS the default is the first bundle that holds Cursor's executable:
// Cursor.app, else Grok Build.app (Cursor 3.32's download), in
// /Applications then ~/Applications, else Cursor.app. A configured standard
// location that is gone resolves to the one installed; the main process is
// found under either name.
func TestBundleNames(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS bundles")
	}
	sys, user := t.TempDir(), t.TempDir()
	old := darwinAppDirs
	darwinAppDirs = func(string) []string { return []string{sys, user} }
	t.Cleanup(func() { darwinAppDirs = old })
	exe := func(dir, name string) string { return filepath.Join(dir, name, "Contents", "MacOS", "Cursor") }
	put := func(p string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cursor, grok, userGrok := exe(sys, "Cursor.app"), exe(sys, "Grok Build.app"), exe(user, "Grok Build.app")
	if got := DefaultExecutable(); got != cursor {
		t.Fatalf("with nothing installed: %q, want %q", got, cursor)
	}
	put(userGrok)
	if got := DefaultExecutable(); got != userGrok {
		t.Fatalf("with only ~/Applications/Grok Build.app: %q", got)
	}
	put(grok)
	if got := Resolve(cursor); got != grok {
		t.Fatalf("configured Cursor.app that is gone: %q, want %q", got, grok)
	}
	if got := Resolve("/opt/custom/Cursor"); got != "/opt/custom/Cursor" {
		t.Fatalf("a custom path is used as given: %q", got)
	}
	put(cursor)
	if got := Resolve(grok); got != grok {
		t.Fatalf("a configured install that exists stays: %q", got)
	}
	if got := Resolve(""); got != cursor {
		t.Fatalf("with both: %q, want Cursor.app", got)
	}
	procs := []ProcInfo{{PID: 7, PPID: 1, Exe: grok, CmdLine: grok}, {PID: 8, PPID: 7, Exe: grok, CmdLine: grok + " --type=renderer"}}
	if p, ok := mainProcessOf(procs, candidates(cursor)); !ok || p.PID != 7 {
		t.Fatalf("Grok Build.app running while Cursor.app is configured: %+v %v", p, ok)
	}
	if _, ok := mainProcessOf(procs, candidates("/opt/custom/Cursor")); ok {
		t.Fatal("a custom path matches only itself")
	}
}

func TestDefaults(t *testing.T) {
	l := New(Options{})
	if l.Executable() == "" || !strings.Contains(strings.ToLower(l.Executable()), "cursor") {
		t.Fatalf("default executable %q", l.Executable())
	}
	if runtime.GOOS == "windows" && !strings.HasSuffix(l.Executable(), `cursor\Cursor.exe`) {
		t.Fatalf("windows default %q", l.Executable())
	}
}

func TestListerSeesThisProcess(t *testing.T) {
	self, _ := os.Executable()
	procs, err := listProcesses(filepath.Base(self))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range procs {
		if p.PID == os.Getpid() {
			if !strings.Contains(p.CmdLine, filepath.Base(self)) {
				t.Fatalf("command line of this process: %q", p.CmdLine)
			}
			return
		}
	}
	t.Fatalf("this process (%d) not listed among %d", os.Getpid(), len(procs))
}
