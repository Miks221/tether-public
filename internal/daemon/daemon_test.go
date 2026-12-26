package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"encoding/xml"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/launch"
	"github.com/Miks221/tether-public/internal/update"
)

// The test binary doubles as a fake node: TETHER_FAKE_NODE=1 makes it append
// its argv to the log, beat the heartbeat file, and then behave as told by
// TETHER_FAKE_NODE_MODE (beat forever / exit at once / stop beating).

func TestMain(m *testing.M) {
	if os.Getenv("TETHER_FAKE_NODE") == "1" {
		fakeNode()
		return
	}
	os.Exit(m.Run())
}

func fakeNode() {
	dir := os.Getenv("TETHER_FAKE_NODE_DIR")
	if f, err := os.OpenFile(filepath.Join(dir, "starts.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		line, _ := json.Marshal(map[string]any{"pid": os.Getpid(), "args": os.Args[1:]})
		_, _ = f.Write(append(line, '\n'))
		_ = f.Close()
	}
	mode := os.Getenv("TETHER_FAKE_NODE_MODE")
	if raw, err := os.ReadFile(filepath.Join(dir, "mode")); err == nil {
		mode = strings.TrimSpace(string(raw))
	}
	hb := filepath.Join(dir, "heartbeat")
	beat := func() {
		_ = os.WriteFile(hb, []byte(time.Now().Format(time.RFC3339Nano)), 0o600)
	}
	switch mode {
	case "crash":
		os.Exit(3)
	case "update":
		os.Exit(update.ExitRestart)
	case "update-late":
		time.Sleep(250 * time.Millisecond)
		os.Exit(update.ExitRestart)
	case "hang":
		beat()
		time.Sleep(time.Minute)
		os.Exit(0)
	case "backdated":
		// the heartbeat keeps changing, but its mtime reads an hour old, as
		// the daemon sees it right after a wake: the wall clock moved on
		// while nothing ran
		beat = func() {
			_ = os.WriteFile(hb, []byte(time.Now().Format(time.RFC3339Nano)), 0o600)
			old := time.Now().Add(-time.Hour)
			_ = os.Chtimes(hb, old, old)
		}
	}
	for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(dir, "stop")); err == nil {
			os.Exit(0)
		}
		beat()
	}
	os.Exit(0)
}

type start struct {
	PID  int      `json:"pid"`
	Args []string `json:"args"`
}

func starts(t *testing.T, dir string) []start {
	t.Helper()
	f, err := os.Open(filepath.Join(dir, "starts.jsonl"))
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []start
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var s start
		if json.Unmarshal(sc.Bytes(), &s) == nil {
			out = append(out, s)
		}
	}
	return out
}

func setMode(t *testing.T, dir, mode string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "mode"), []byte(mode), 0o600); err != nil {
		t.Fatal(err)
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

type harness struct {
	dir    string
	cancel context.CancelFunc
	done   chan error
}

func runDaemon(t *testing.T, mode string, tweak func(*Options)) *harness {
	t.Helper()
	dir := t.TempDir()
	setMode(t, dir, mode)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TETHER_FAKE_NODE", "1")
	t.Setenv("TETHER_FAKE_NODE_DIR", dir)
	opt := Options{
		Command:    []string{self, "node", "--config", filepath.Join(dir, "node.toml")},
		Heartbeat:  filepath.Join(dir, "heartbeat"),
		Stale:      600 * time.Millisecond,
		Check:      20 * time.Millisecond,
		MinBackoff: 20 * time.Millisecond,
		MaxBackoff: 200 * time.Millisecond,
		Logger:     slog.New(slog.NewJSONHandler(io.Discard, nil)),
	}
	if tweak != nil {
		tweak(&opt)
	}
	ctx, cancel := context.WithCancel(context.Background())
	h := &harness{dir: dir, cancel: cancel, done: make(chan error, 1)}
	go func() { h.done <- New(opt).Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-h.done:
		case <-time.After(5 * time.Second):
			t.Error("daemon did not stop")
		}
		_ = os.WriteFile(filepath.Join(dir, "stop"), nil, 0o600)
		time.Sleep(150 * time.Millisecond)
	})
	return h
}

func TestNodeThatExitsIsRestartedWithReason(t *testing.T) {
	h := runDaemon(t, "beat", nil)
	waitFor(t, 5*time.Second, func() bool { return len(starts(t, h.dir)) == 1 })
	first := starts(t, h.dir)[0]
	if strings.Join(first.Args, " ") != "node --config "+filepath.Join(h.dir, "node.toml") {
		t.Fatalf("first start args: %q", first.Args)
	}
	p, err := os.FindProcess(first.PID)
	if err != nil {
		t.Fatal(err)
	}
	_ = p.Kill() // node is force-killed
	waitFor(t, 5*time.Second, func() bool { return len(starts(t, h.dir)) >= 2 })
	second := starts(t, h.dir)[1]
	if second.PID == first.PID || !strings.HasSuffix(strings.Join(second.Args, " "), "--restarted exit") {
		t.Fatalf("restart: %+v", second)
	}
}

func TestStaleHeartbeatIsRestarted(t *testing.T) {
	h := runDaemon(t, "hang", nil)
	waitFor(t, 5*time.Second, func() bool { return len(starts(t, h.dir)) >= 1 })
	setMode(t, h.dir, "beat") // the replacement behaves
	waitFor(t, 5*time.Second, func() bool { return len(starts(t, h.dir)) >= 2 })
	s := starts(t, h.dir)
	if !strings.HasSuffix(strings.Join(s[1].Args, " "), "--restarted stale") {
		t.Fatalf("stale restart args: %q", s[1].Args)
	}
	waitFor(t, 3*time.Second, func() bool { return !launch.Alive(s[0].PID) })
}

// A node whose heartbeat keeps changing is alive however old its mtime
// reads by the wall clock: the daemon judges it by when it saw the mtime
// change, so the jump of the wall clock over a sleep does not kill it.
func TestHeartbeatWithAnOldMtimeIsNotStale(t *testing.T) {
	h := runDaemon(t, "backdated", nil)
	waitFor(t, 5*time.Second, func() bool { return len(starts(t, h.dir)) >= 1 })
	time.Sleep(2 * time.Second) // more than three stale windows
	if s := starts(t, h.dir); len(s) != 1 {
		t.Fatalf("a node that keeps beating was restarted: %+v", s)
	}
}

// The heartbeat is judged on the daemon's own clock. Right after a wake its
// mtime is far behind (nothing ran while the machine slept): a daemon that
// has only just started timing it leaves the node alone for the whole stale
// window. Go's monotonic clock runs on through sleep on Windows, so a check
// that comes long after the previous one starts the window over as well. A
// heartbeat that then stays unchanged for the window is a dead node.
func TestHeartbeatIsJudgedOnTheDaemonsClock(t *testing.T) {
	const window = 30 * time.Second
	start := time.Now()
	slept := time.Now().Add(-time.Hour) // mtime of the last beat before the machine slept
	staleAfter := func(h *heartbeat, from time.Time) int {
		for s := 1; s <= 60; s++ {
			if h.stale(from.Add(time.Duration(s)*time.Second), slept) {
				return s
			}
		}
		return 0
	}
	// the daemon has just started timing an hour-old heartbeat
	if s := staleAfter(newHeartbeat(start, window), start); s <= 30 || s > 32 {
		t.Fatalf("an unchanged heartbeat went stale after %d s; want just over the %v window", s, window)
	}
	// it saw the node beat, then the machine slept for an hour
	h := newHeartbeat(start, window)
	if h.stale(start.Add(time.Second), slept) {
		t.Fatal("stale at the first check")
	}
	wake := start.Add(time.Hour)
	if h.stale(wake, slept) {
		t.Fatal("the first check after a sleep killed a healthy node")
	}
	if s := staleAfter(h, wake); s <= 30 || s > 31 {
		t.Fatalf("after the wake an unchanged heartbeat went stale after %d s; want just over the %v window", s, window)
	}
}

func TestCrashLoopKeepsRestartingWithBackoff(t *testing.T) {
	h := runDaemon(t, "crash", func(o *Options) {
		o.MinBackoff = 50 * time.Millisecond
		o.MaxBackoff = 400 * time.Millisecond
	})
	waitFor(t, 10*time.Second, func() bool { return len(starts(t, h.dir)) >= 4 })
	d := New(Options{MinBackoff: time.Second, MaxBackoff: time.Minute})
	var got []string
	for b, i := d.opt.MinBackoff, 0; i < 8; b, i = d.next(b), i+1 {
		got = append(got, b.String())
	}
	if strings.Join(got, ",") != "1s,2s,4s,8s,16s,32s,1m0s,1m0s" {
		t.Fatalf("backoff schedule %v", got)
	}
}

func TestDaemonUpdateExec(t *testing.T) {
	var n atomic.Int32
	h := runDaemon(t, "update", func(o *Options) {
		o.Replace = func() error {
			n.Add(1)
			return nil
		}
		o.Binary = filepath.Join(t.TempDir(), "tether")
	})
	waitFor(t, 5*time.Second, func() bool { return n.Load() == 1 })
	if n.Load() != 1 {
		t.Fatalf("replace %d", n.Load())
	}
	_ = h
}

func TestDaemonRollback(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "tether")
	if err := os.WriteFile(bin, []byte("new"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin+".prev", []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(dir, "update.json")
	if err := update.SetPending(state, update.Pending{Serial: 5, FromVersion: "old", At: "t"}); err != nil {
		t.Fatal(err)
	}
	var n atomic.Int32
	h := runDaemon(t, "crash", func(o *Options) {
		o.Binary = bin
		o.UpdateState = state
		o.CrashWindow = time.Minute
		o.Replace = func() error {
			n.Add(1)
			return nil
		}
	})
	waitFor(t, 5*time.Second, func() bool { return n.Load() == 1 })
	got, err := os.ReadFile(bin)
	if err != nil || string(got) != "old" {
		t.Fatalf("binary %q %v", got, err)
	}
	st, err := update.Load(state)
	if err != nil || st.Pending != nil || st.FailedSerial != 5 {
		t.Fatalf("state %+v %v", st, err)
	}
	_ = h
}

func TestEarlyExit78RollsBack(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "tether")
	if err := os.WriteFile(bin, []byte("new"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin+".prev", []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(dir, "update.json")
	if err := update.SetPending(state, update.Pending{Serial: 5, FromVersion: "old", At: "t"}); err != nil {
		t.Fatal(err)
	}
	var n atomic.Int32
	h := runDaemon(t, "update", func(o *Options) {
		o.Binary = bin
		o.UpdateState = state
		o.CrashWindow = time.Minute
		o.Replace = func() error {
			n.Add(1)
			return nil
		}
	})
	waitFor(t, 8*time.Second, func() bool { return n.Load() == 1 })
	got, err := os.ReadFile(bin)
	if err != nil || string(got) != "old" {
		t.Fatalf("binary %q %v", got, err)
	}
	st, err := update.Load(state)
	if err != nil || st.Pending != nil || st.FailedSerial != 5 {
		t.Fatalf("state %+v %v", st, err)
	}
	if s := starts(t, h.dir); len(s) < 3 {
		t.Fatalf("exits before rollback: %d", len(s))
	}
}

func TestStableUpdateExitIsNotACrash(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "tether")
	if err := os.WriteFile(bin, []byte("new"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin+".prev", []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(dir, "update.json")
	if err := update.SetPending(state, update.Pending{Serial: 5, FromVersion: "old", At: "t"}); err != nil {
		t.Fatal(err)
	}
	var n atomic.Int32
	h := runDaemon(t, "update-late", func(o *Options) {
		o.Binary = bin
		o.UpdateState = state
		o.StableRun = 80 * time.Millisecond
		o.Stale = 2 * time.Second
		o.Replace = func() error {
			n.Add(1)
			return nil
		}
	})
	waitFor(t, 5*time.Second, func() bool { return n.Load() == 1 })
	got, err := os.ReadFile(bin)
	if err != nil || string(got) != "new" {
		t.Fatalf("binary %q %v", got, err)
	}
	st, err := update.Load(state)
	if err != nil || st.Pending == nil || st.Pending.Serial != 5 || st.FailedSerial != 0 {
		t.Fatalf("state %+v %v", st, err)
	}
	if s := starts(t, h.dir); len(s) != 1 {
		t.Fatalf("starts %+v", s)
	}
}

func TestStartFailureRollsBack(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "tether")
	if err := os.WriteFile(bin, []byte("new"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin+".prev", []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(dir, "update.json")
	if err := update.SetPending(state, update.Pending{Serial: 5, FromVersion: "old", At: "t"}); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "missing")
	var n atomic.Int32
	h := runDaemon(t, "crash", func(o *Options) {
		o.Command = []string{missing, "node"}
		o.Binary = bin
		o.UpdateState = state
		o.Replace = func() error {
			n.Add(1)
			return nil
		}
	})
	waitFor(t, 5*time.Second, func() bool { return n.Load() == 1 })
	got, err := os.ReadFile(bin)
	if err != nil || string(got) != "old" {
		t.Fatalf("binary %q %v", got, err)
	}
	st, err := update.Load(state)
	if err != nil || st.Pending != nil || st.FailedSerial != 5 {
		t.Fatalf("state %+v %v", st, err)
	}
	_ = h
}

func copyExe(t *testing.T, src, dst string) {
	t.Helper()
	in, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestNoteCrashResetsWhenPendingSerialChanges(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "update.json")
	if err := update.SetPending(state, update.Pending{Serial: 9, FromVersion: "a", At: "t"}); err != nil {
		t.Fatal(err)
	}
	d := New(Options{UpdateState: state, CrashWindow: time.Minute})
	now := time.Now()
	if d.noteCrash(now) || d.noteCrash(now.Add(time.Second)) {
		t.Fatal("two crashes of serial 9 must not roll back")
	}
	if err := update.SetPending(state, update.Pending{Serial: 10, FromVersion: "b", At: "t"}); err != nil {
		t.Fatal(err)
	}
	if d.noteCrash(now.Add(2 * time.Second)) {
		t.Fatal("the first crash of serial 10 must not inherit serial 9")
	}
	if d.noteCrash(now.Add(3 * time.Second)) {
		t.Fatal("two crashes of serial 10 must not roll back")
	}
	if !d.noteCrash(now.Add(4 * time.Second)) {
		t.Fatal("three crashes of serial 10 should roll back")
	}
}

func TestDaemonRollbackAfterNewerStaged(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "tether")
	if err := os.WriteFile(bin, []byte("second-staged"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin+".prev", []byte("running"), 0o755); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(dir, "update.json")
	if err := update.SetPending(state, update.Pending{Serial: 10, FromVersion: "running", At: "t"}); err != nil {
		t.Fatal(err)
	}
	var n atomic.Int32
	h := runDaemon(t, "crash", func(o *Options) {
		o.Binary = bin
		o.UpdateState = state
		o.CrashWindow = time.Minute
		o.Replace = func() error {
			n.Add(1)
			return nil
		}
	})
	waitFor(t, 5*time.Second, func() bool { return n.Load() == 1 })
	got, err := os.ReadFile(bin)
	if err != nil || string(got) != "running" {
		t.Fatalf("binary %q %v", got, err)
	}
	st, err := update.Load(state)
	if err != nil || st.Pending != nil || st.FailedSerial != 10 {
		t.Fatalf("state %+v %v", st, err)
	}
	_ = h
}

func TestDaemonStartRestoresMissingExe(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	exe := filepath.Join(binDir, "tether")
	copyExe(t, self, exe+".prev")
	h := runDaemon(t, "beat", func(o *Options) {
		o.Command = []string{exe, "node"}
		o.Binary = exe
	})
	waitFor(t, 8*time.Second, func() bool { return len(starts(t, h.dir)) >= 1 })
	if _, err := os.Stat(exe); err != nil {
		t.Fatal(err)
	}
}

func TestCancelStopsTheNode(t *testing.T) {
	h := runDaemon(t, "beat", nil)
	waitFor(t, 5*time.Second, func() bool { return len(starts(t, h.dir)) == 1 })
	pid := starts(t, h.dir)[0].PID
	h.cancel()
	waitFor(t, 5*time.Second, func() bool { return !launch.Alive(pid) })
}

func TestInstallSnippets(t *testing.T) {
	exe := `C:\Program Files\tether\tether.exe`
	cfg := `C:\Users\me\.config\tether\node.toml`
	win, err := WindowsTask(exe, cfg)
	if err != nil {
		t.Fatal(err)
	}
	var task struct {
		XMLName  xml.Name `xml:"Task"`
		Triggers struct {
			Logon *struct{} `xml:"LogonTrigger"`
		} `xml:"Triggers"`
		Settings struct {
			Restart struct {
				Interval string `xml:"Interval"`
				Count    int    `xml:"Count"`
			} `xml:"RestartOnFailure"`
			Limit    string `xml:"ExecutionTimeLimit"`
			Multiple string `xml:"MultipleInstancesPolicy"`
		} `xml:"Settings"`
		Actions struct {
			Exec struct {
				Command   string `xml:"Command"`
				Arguments string `xml:"Arguments"`
			} `xml:"Exec"`
		} `xml:"Actions"`
	}
	dec := xml.NewDecoder(strings.NewReader(win.XML))
	// the declaration says UTF-16 (what Out-File -Encoding Unicode writes);
	// the Go string itself is UTF-8
	dec.CharsetReader = func(_ string, r io.Reader) (io.Reader, error) { return r, nil }
	if err := dec.Decode(&task); err != nil {
		t.Fatalf("task xml: %v\n%s", err, win.XML)
	}
	if task.Triggers.Logon == nil || task.Settings.Restart.Count < 1 || task.Settings.Limit != "PT0S" || task.Settings.Multiple != "IgnoreNew" {
		t.Fatalf("task settings: %+v", task)
	}
	if task.Actions.Exec.Command != exe || task.Actions.Exec.Arguments != `daemon --background --config "`+cfg+`"` {
		t.Fatalf("task action: %+v", task.Actions.Exec)
	}
	if !strings.Contains(win.Register, "schtasks /Create /TN") || !strings.Contains(win.Register, "/XML") {
		t.Fatalf("register command: %s", win.Register)
	}
	mac, err := LaunchdPlist("/usr/local/bin/tether", "/Users/me/.config/tether/node.toml", "/Users/me/.local/state/tether")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"<key>KeepAlive</key>", "<true/>", "<string>daemon</string>", "<string>/usr/local/bin/tether</string>", "<key>RunAtLoad</key>"} {
		if !strings.Contains(mac.Plist, want) {
			t.Fatalf("plist lacks %s:\n%s", want, mac.Plist)
		}
	}
	if err := xml.Unmarshal([]byte(mac.Plist), new(struct {
		XMLName xml.Name `xml:"plist"`
	})); err != nil {
		t.Fatalf("plist is not XML: %v", err)
	}
	if !strings.Contains(mac.Load, "launchctl bootstrap gui/") {
		t.Fatalf("load command: %s", mac.Load)
	}
	weird, _ := LaunchdPlist("/opt/a&b/tether", "/x/<cfg>.toml", "/s")
	if strings.Contains(weird.Plist, "a&b") || !strings.Contains(weird.Plist, "a&amp;b") {
		t.Fatal("plist values must be XML-escaped")
	}
}
