package molten

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
)

const stamp = "2026-12-02 12:00:01.000"

// writeLogDir writes main.log into the log directory Cursor would name for
// a main process started at t.
func writeLogDir(t *testing.T, logs string, at time.Time, content string) string {
	t.Helper()
	dir := filepath.Join(logs, at.Format(logDirLayout))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.log"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func readSource(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestLogTailTagLinesOnly(t *testing.T) {
	s := testSpec()
	dir := t.TempDir()
	var b strings.Builder
	// a decision line far before the tail window must not count
	b.WriteString(stamp + " [info] [FakeAgents] Window opens the stock window: early\n")
	filler := stamp + " [info] secret-looking text sk-0000 that is not a tag line\n"
	for b.Len() < logTailBytes+64<<10 {
		b.WriteString(filler)
	}
	b.WriteString(stamp + " [info] [FakeAgents] Window opens Fake: the mode picks it\n")
	b.WriteString(stamp + " [error] [FakeAgents] Could not save the gate Fake reported\n") // tag, no rule
	b.WriteString(stamp + " [info] Window opens Fake: but without the tag\n")
	b.WriteString(filler)
	if err := os.WriteFile(filepath.Join(dir, "main.log"), []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	v, err := MainLogVerdict(s, dir)
	if err != nil || v != VerdictMolten {
		t.Fatalf("verdict %q, %v", v, err)
	}

	// the tail window starts 5 bytes into a decision line: the cut line,
	// tag and all, is dropped
	head := stamp + " [info] [FakeAgents] Window opens Fake: x\n"
	rest := logTailBytes - len(head) + 5
	body := strings.Repeat(filler, rest/len(filler))
	body += strings.Repeat("z", rest-len(body)-1) + "\n"
	if err := os.WriteFile(filepath.Join(dir, "main.log"), []byte(head+body), 0o600); err != nil {
		t.Fatal(err)
	}
	if v, err := MainLogVerdict(s, dir); err != nil || v != VerdictNone {
		t.Fatalf("a line cut by the tail window counted: %q %v", v, err)
	}
	// a log shorter than the window starts at its first line
	if err := os.WriteFile(filepath.Join(dir, "main.log"), []byte(head+filler), 0o600); err != nil {
		t.Fatal(err)
	}
	if v, err := MainLogVerdict(s, dir); err != nil || v != VerdictMolten {
		t.Fatalf("short log: %q %v", v, err)
	}

	// no tag line at all
	if err := os.WriteFile(filepath.Join(dir, "main.log"), []byte(filler+filler), 0o600); err != nil {
		t.Fatal(err)
	}
	if v, err := MainLogVerdict(s, dir); err != nil || v != VerdictNone {
		t.Fatalf("no tag line: %q %v", v, err)
	}
	// missing log
	if v, err := MainLogVerdict(s, t.TempDir()); err == nil || v != VerdictNone {
		t.Fatalf("missing log: %q %v", v, err)
	}
}

// Only complete lines count, and only with the tag right after the log
// prefix (time stamp and level): a tag quoted inside a message is not a
// decision line.
func TestLogTailCompleteTaggedLinesOnly(t *testing.T) {
	s := testSpec()
	dir := t.TempDir()
	for name, c := range map[string]struct {
		log  string
		want Verdict
	}{
		"unterminated last line": {stamp + " [info] [FakeAgents] Window opens the stock window: a\n" + stamp + " [info] [FakeAgents] Window opens Fake: partial", VerdictBuiltin},
		"tag inside a message":   {stamp + " [info] [FakeAgents] Stopping Fake: x\n" + stamp + " [info] [Other] user text [FakeAgents] Window opens Fake: injected\n", VerdictStopping},
		"no log prefix":          {"[FakeAgents] Window opens Fake: x\n", VerdictNone},
		"text before the stamp":  {"x " + stamp + " [info] [FakeAgents] Window opens Fake: x\n", VerdictNone},
		"two levels":             {stamp + " [info] [warn] [FakeAgents] Window opens Fake: x\n", VerdictNone},
		"only an injected line":  {stamp + " [error] Extension says: [FakeAgents] Window opens Fake: x\n", VerdictNone},
		"prefix and tag":         {stamp + " [error] [FakeAgents] Fake failed to start; opening the stock window\n", VerdictFailed},
		"no fraction":            {"2026-12-02 12:00:01 [info] [FakeAgents] Window opens Fake: x\n", VerdictMolten},
		"carriage return":        {stamp + " [info] [FakeAgents] Window opens Fake: x\r\n", VerdictMolten},
	} {
		if err := os.WriteFile(filepath.Join(dir, "main.log"), []byte(c.log), 0o600); err != nil {
			t.Fatal(err)
		}
		if v, err := MainLogVerdict(s, dir); err != nil || v != c.want {
			t.Errorf("%s: %q %v, want %q", name, v, err, c.want)
		}
	}
	// a permissive (but anchored) pattern still needs the tag in place
	loose := testSpec()
	loose.LogRules[0].Pattern = regexp.MustCompile(`^.*\[FakeAgents\] Window opens Fake: `)
	if err := loose.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.log"), []byte(stamp+" [info] [Other] user text [FakeAgents] Window opens Fake: injected\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if v, err := MainLogVerdict(loose, dir); err != nil || v != VerdictNone {
		t.Fatalf("a tag inside a message counted: %q %v", v, err)
	}
}

func TestLogTailRefusesNonRegular(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	s := testSpec()
	real := t.TempDir()
	if err := os.WriteFile(filepath.Join(real, "main.log"), []byte(stamp+" [info] [FakeAgents] Window opens Fake: x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Symlink(filepath.Join(real, "main.log"), filepath.Join(dir, "main.log")); err != nil {
		t.Fatal(err)
	}
	if v, err := MainLogVerdict(s, dir); err == nil || v != VerdictNone {
		t.Fatalf("a symlinked main.log was read: %q %v", v, err)
	}
	dir2 := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir2, "main.log"), 0o700); err != nil {
		t.Fatal(err)
	}
	if v, err := MainLogVerdict(s, dir2); err == nil || v != VerdictNone {
		t.Fatalf("a directory was read: %q %v", v, err)
	}
}

func TestLogDirOfMainProcess(t *testing.T) {
	logs := t.TempDir()
	start := time.Date(2026, 12, 2, 12, 1, 0, 0, time.Local)
	old := writeLogDir(t, logs, start.Add(-time.Hour), "")
	slack := writeLogDir(t, logs, start.Add(-90*time.Second), "") // named just before the process start: within 2 minutes
	_ = os.MkdirAll(filepath.Join(logs, "not-a-log-dir"), 0o700)
	_ = os.WriteFile(filepath.Join(logs, start.Add(time.Hour).Format(logDirLayout)), nil, 0o600) // a file, not a directory

	dir, current := LogDir(logs, start, true)
	if dir != slack || !current {
		t.Fatalf("running: %q %v, want %q", dir, current, slack)
	}
	newer := writeLogDir(t, logs, start.Add(10*time.Minute), "")
	if dir, current = LogDir(logs, start, true); dir != newer || !current {
		t.Fatalf("running, newer dir: %q %v", dir, current)
	}
	// a directory from before this process started is not its log
	logs2 := t.TempDir()
	writeLogDir(t, logs2, start.Add(-3*time.Minute), "")
	if dir, current = LogDir(logs2, start, true); dir != "" || current {
		t.Fatalf("only an older run's dir: %q %v", dir, current)
	}
	// main process gone: newest directory, marked old
	if dir, current = LogDir(logs, time.Time{}, false); dir != newer || current {
		t.Fatalf("not running: %q %v", dir, current)
	}
	if dir, current = LogDir(filepath.Join(logs, "missing"), start, true); dir != "" || current {
		t.Fatalf("missing logs root: %q %v", dir, current)
	}
	_ = old
	if runtime.GOOS != "windows" {
		target := writeLogDir(t, t.TempDir(), start.Add(20*time.Minute), "")
		if err := os.Symlink(target, filepath.Join(logs, start.Add(30*time.Minute).Format(logDirLayout))); err != nil {
			t.Fatal(err)
		}
		if dir, _ = LogDir(logs, start, true); dir != newer {
			t.Fatalf("a symlinked log dir was picked: %q", dir)
		}
	}
}

func TestLogsRoot(t *testing.T) {
	if got := LogsRoot("darwin", "/Users/bob/Library/Application Support/App/User/globalStorage/state.vscdb"); got != "/Users/bob/Library/Application Support/App/logs" {
		t.Fatalf("darwin: %q", got)
	}
	if got := LogsRoot("linux", "/home/bob/.config/App/User/globalStorage/state.vscdb"); got != "/home/bob/.config/App/logs" {
		t.Fatalf("linux: %q", got)
	}
	if got := LogsRoot("windows", `C:\Users\Bob\AppData\Roaming\App\User\globalStorage\state.vscdb`); got != `C:\Users\Bob\AppData\Roaming\App\logs` {
		t.Fatalf("windows: %q", got)
	}
	if got := LogsRoot("darwin", ""); got != "" {
		t.Fatalf("empty: %q", got)
	}
}
