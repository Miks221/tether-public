package molten

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestEngineDir(t *testing.T) {
	cases := []struct{ goos, state, want string }{
		{"darwin", "/Users/bob/Library/Application Support/Cursor/User/globalStorage/state.vscdb", "/Users/bob/Library/Application Support/Cursor/molten"},
		{"linux", "/home/bob/.config/Cursor/User/globalStorage/state.vscdb", "/home/bob/.config/Cursor/molten"},
		{"windows", `C:\Users\bob\AppData\Roaming\Cursor\User\globalStorage\state.vscdb`, `C:\Users\bob\AppData\Roaming\Cursor\molten`},
		{"darwin", "", ""},
	}
	for _, c := range cases {
		if got := EngineDir(c.goos, c.state); got != c.want {
			t.Errorf("%s %q: %q, want %q", c.goos, c.state, got, c.want)
		}
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// bump moves path's modification time so a rewrite of the same size is
// seen as a change.
func bump(t *testing.T, path string, by time.Duration) {
	t.Helper()
	at := time.Now().Add(by)
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

func TestLinksRead(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, linksFile)
	writeFile(t, path, `{
		"sub1": {"parentId": "root1", "title": "Review"},
		"sub2": {"parentId": "sub1", "title": "Nested", "embedded": true},
		"sub3": {"parentId": "root1", "title": "Not embedded", "embedded": "true"},
		"bad1": {"parentId": "root1"},
		"bad2": {"parentId": "root1", "title": null},
		"bad3": {"parentId": "../x", "title": "t"},
		"bad4": {"ParentId": "root1", "title": "t"},
		"bad5": "root1",
		"bad6": null,
		"-bad7": {"parentId": "root1", "title": "t"}
	}`)
	var l Links
	got := l.Read(dir)
	if len(got) != 3 {
		t.Fatalf("links %+v", got)
	}
	if got["sub1"] != (Link{Parent: "root1", Title: "Review"}) || got["sub2"] != (Link{Parent: "sub1", Title: "Nested", Embedded: true}) || got["sub3"].Embedded {
		t.Fatalf("links %+v", got)
	}

	// the same size and time is not read again
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && os.Getuid() != 0 {
		if again := l.Read(dir); len(again) != 3 {
			t.Fatalf("cached read %+v", again)
		}
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, `{"sub9": {"parentId": "root9", "title": "Other"}}`)
	bump(t, path, time.Minute)
	if again := l.Read(dir); len(again) != 1 || again["sub9"].Parent != "root9" {
		t.Fatalf("changed file %+v", again)
	}

	writeFile(t, path, `["not", "an", "object"]`)
	bump(t, path, 2*time.Minute)
	if again := l.Read(dir); len(again) != 0 {
		t.Fatalf("array %+v", again)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if again := l.Read(dir); again != nil {
		t.Fatalf("missing %+v", again)
	}
	if again := l.Read(""); again != nil {
		t.Fatalf("no dir %+v", again)
	}
}

func TestLinksSymlinkIgnored(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	dir := t.TempDir()
	real := filepath.Join(t.TempDir(), "links.json")
	writeFile(t, real, `{"sub1": {"parentId": "root1", "title": "Review"}}`)
	if err := os.Symlink(real, filepath.Join(dir, linksFile)); err != nil {
		t.Fatal(err)
	}
	var l Links
	if got := l.Read(dir); got != nil {
		t.Fatalf("followed a symlink: %+v", got)
	}
}

func TestLinksOversizeIgnored(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, linksFile)
	pad := strings.Repeat(" ", linksMax)
	writeFile(t, path, `{"sub1": {"parentId": "root1", "title": "Review"}}`+pad)
	var l Links
	if got := l.Read(dir); got != nil {
		t.Fatalf("read an oversize file: %d links", len(got))
	}
	writeFile(t, path, `{"sub1": {"parentId": "root1", "title": "Review"}}`)
	if got := l.Read(dir); len(got) != 1 {
		t.Fatalf("after shrinking: %+v", got)
	}
}

const gateStamp = "2026-12-11T08:00:00.000Z [engine] [engine] "

func gateLine(on string) string {
	return gateStamp + `statsig: turn window 5, gates {"cloud_agent_side_chats":true,"glass_subagent_followups":` + on + `,"other":false}` + "\n"
}

func gateLog(dir string, i int) string { return filepath.Join(dir, "logs", gateLogs[i]) }

func TestGateLatestWins(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, gateLog(dir, 0), gateLine("false")+gateStamp+"something else\n"+gateLine("true")+gateStamp+"after\n")
	writeFile(t, gateLog(dir, 1), gateLine("false"))
	var g Gate
	if on, known := g.Read(dir); !on || !known {
		t.Fatalf("on %v known %v", on, known)
	}
}

func TestGateRotatedFallback(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, gateLog(dir, 0), gateStamp+"no gates here yet\n")
	writeFile(t, gateLog(dir, 1), gateLine("true")+gateLine("false"))
	var g Gate
	if on, known := g.Read(dir); on || !known {
		t.Fatalf("on %v known %v", on, known)
	}
	if err := os.Remove(gateLog(dir, 1)); err != nil {
		t.Fatal(err)
	}
	if on, known := g.Read(dir); on || known {
		t.Fatalf("without either: on %v known %v", on, known)
	}
	var none Gate
	if on, known := none.Read(t.TempDir()); on || known {
		t.Fatalf("no logs: on %v known %v", on, known)
	}
}

func TestGateIgnoresOtherLines(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, gateLog(dir, 0), gateLine("true")+
		gateStamp+`echo "glass_subagent_followups":false gates {}`+"\n"+ // no statsig:
		gateStamp+`statsig: "glass_subagent_followups":false and no gate object`+"\n"+
		gateStamp+`statsig: turn window 5, gates {"glass_subagent_followups":false`) // not complete yet
	var g Gate
	if on, known := g.Read(dir); !on || !known {
		t.Fatalf("on %v known %v", on, known)
	}
}

func TestGateIncremental(t *testing.T) {
	dir := t.TempDir()
	path := gateLog(dir, 0)
	tail := gateStamp + "a line long enough to hold the whole mark before the read offset\n"
	first := gateLine("true ") + tail
	writeFile(t, path, first)
	var g Gate
	if on, known := g.Read(dir); !on || !known {
		t.Fatalf("first: on %v known %v", on, known)
	}
	// The gate line already read is rewritten in place, the bytes just
	// before the offset stay, and a line with no gate is appended: only
	// the appended part is read, so the old value stays.
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte(gateLine("false")), 0); err != nil { // same length as "true "
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte(gateStamp+"later\n"), int64(len(first))); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if on, known := g.Read(dir); !on || !known {
		t.Fatalf("append without a gate: on %v known %v", on, known)
	}
	appendTo(t, path, gateLine("false"))
	if on, known := g.Read(dir); on || !known {
		t.Fatalf("appended gate: on %v known %v", on, known)
	}
	// a line written in two parts counts once complete
	half := gateLine("true")
	appendTo(t, path, half[:len(half)-20])
	if on, _ := g.Read(dir); on {
		t.Fatal("a partial line counted")
	}
	appendTo(t, path, half[len(half)-20:])
	if on, known := g.Read(dir); !on || !known {
		t.Fatalf("completed line: on %v known %v", on, known)
	}
}

func appendTo(t *testing.T, path, text string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(text); err != nil {
		t.Fatal(err)
	}
}

func TestGateRescanOnShrinkAndRotation(t *testing.T) {
	dir := t.TempDir()
	path := gateLog(dir, 0)
	writeFile(t, path, gateStamp+"padding padding padding\n"+gateLine("true"))
	var g Gate
	if on, _ := g.Read(dir); !on {
		t.Fatal("first read")
	}
	// truncated in place and rewritten shorter
	writeFile(t, path, gateLine("false"))
	if on, known := g.Read(dir); on || !known {
		t.Fatalf("after shrink: on %v known %v", on, known)
	}
	// rewritten in place at the same size
	writeFile(t, path, gateLine("true "))
	bump(t, path, time.Minute)
	if on, known := g.Read(dir); !on || !known {
		t.Fatalf("same size rewrite: on %v known %v", on, known)
	}
	// rewritten in place, longer: not an append
	writeFile(t, path, gateLine("false")+gateStamp+"x\n")
	if on, known := g.Read(dir); on || !known {
		t.Fatalf("longer rewrite: on %v known %v", on, known)
	}
	writeFile(t, path, gateLine("true "))
	bump(t, path, 2*time.Minute)
	if on, _ := g.Read(dir); !on {
		t.Fatal("rewrite back")
	}
	// rotated: the old log becomes .1 and a new log starts larger
	if err := os.Rename(path, gateLog(dir, 1)); err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, gateStamp+"a longer first line of the new log file\n"+gateLine("false"))
	if on, known := g.Read(dir); on || !known {
		t.Fatalf("after rotation: on %v known %v", on, known)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if on, known := g.Read(dir); !on || !known {
		t.Fatalf("rotated only: on %v known %v", on, known)
	}
}

func TestGateTailOnly(t *testing.T) {
	dir := t.TempDir()
	var b strings.Builder
	b.WriteString(gateLine("true"))
	filler := gateStamp + strings.Repeat("x", 200) + "\n"
	for b.Len() < gateTailBytes+64<<10 {
		b.WriteString(filler)
	}
	writeFile(t, gateLog(dir, 0), b.String())
	writeFile(t, gateLog(dir, 1), gateLine("false"))
	var g Gate
	if on, known := g.Read(dir); on || !known {
		t.Fatalf("a gate line before the last 8 MiB counted: on %v known %v", on, known)
	}
}

func TestGateSymlinkIgnored(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	dir := t.TempDir()
	real := filepath.Join(t.TempDir(), "real.log")
	writeFile(t, real, gateLine("true"))
	if err := os.MkdirAll(filepath.Join(dir, "logs"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, gateLog(dir, 0)); err != nil {
		t.Fatal(err)
	}
	var g Gate
	if on, known := g.Read(dir); on || known {
		t.Fatalf("followed a symlink: on %v known %v", on, known)
	}
	writeFile(t, gateLog(dir, 1), gateLine("false"))
	if on, known := g.Read(dir); on || !known {
		t.Fatalf("symlink then rotated log: on %v known %v", on, known)
	}
}
