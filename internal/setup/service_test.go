package setup

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/daemon"
)

func TestInstallLaunchdFirstTime(t *testing.T) {
	dir := t.TempDir()
	plist := filepath.Join(dir, "LaunchAgents", "tether.daemon.plist")
	state := filepath.Join(dir, "state")
	cfg := filepath.Join(dir, "node.toml")
	const exe = "/usr/local/bin/tether"
	r := &RecordingRunner{}
	s := Service{GOOS: "darwin", UID: "501", Exe: exe, ConfigPath: cfg, StateDir: state, PlistPath: plist, Runner: r}

	plan, err := s.Plan()
	if err != nil || plan.Ready || plan.Unsupported {
		t.Fatalf("plan %+v err %v", plan, err)
	}
	if err := s.Apply(); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(plist)
	if err != nil {
		t.Fatal(err)
	}
	want, err := daemon.LaunchdPlist(exe, cfg, state)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, []byte(want.Plist)) {
		t.Fatalf("plist bytes differ\n got %q\nwant %q", got, want.Plist)
	}
	joined := strings.Join(r.Cmds, "\n")
	if !strings.Contains(joined, "launchctl bootout gui/501/tether.daemon") {
		t.Fatalf("missing bootout in\n%s", joined)
	}
	if !strings.Contains(joined, "launchctl bootstrap gui/501 "+plist) {
		t.Fatalf("missing bootstrap in\n%s", joined)
	}
}

func TestInstallLaunchdUnchanged(t *testing.T) {
	dir := t.TempDir()
	plist := filepath.Join(dir, "LaunchAgents", "tether.daemon.plist")
	state := filepath.Join(dir, "state")
	cfg := filepath.Join(dir, "node.toml")
	const exe = "/usr/local/bin/tether"
	want, err := daemon.LaunchdPlist(exe, cfg, state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(plist), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plist, []byte(want.Plist), 0o644); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(plist)
	if err != nil {
		t.Fatal(err)
	}
	r := &RecordingRunner{PrintOut: "state = running\n"}
	s := Service{GOOS: "darwin", UID: "501", Exe: exe, ConfigPath: cfg, StateDir: state, PlistPath: plist, Runner: r}

	plan, err := s.Plan()
	if err != nil || !plan.Ready {
		t.Fatalf("plan %+v err %v\ncmds %v", plan, err, r.Cmds)
	}
	if err := s.Apply(); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(plist)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("unchanged plist was rewritten")
	}
	for _, c := range r.Cmds {
		if strings.Contains(c, "bootout") || strings.Contains(c, "bootstrap") || strings.Contains(c, "kickstart") {
			t.Fatalf("service command on an unchanged plist: %s", c)
		}
	}
}

func TestBootstrapRetriesIOError(t *testing.T) {
	dir := t.TempDir()
	plist := filepath.Join(dir, "tether.daemon.plist")
	state := filepath.Join(dir, "state")
	cfg := filepath.Join(dir, "node.toml")
	const exe = "/usr/local/bin/tether"
	r := &RecordingRunner{BootstrapFails: 2}
	var gaps []time.Duration
	s := Service{
		GOOS: "darwin", UID: "501", Exe: exe, ConfigPath: cfg, StateDir: state,
		PlistPath: plist, Runner: r,
		Pause: func(d time.Duration) { gaps = append(gaps, d) },
	}
	if err := s.Apply(); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, c := range r.Cmds {
		if strings.Contains(c, "launchctl bootstrap ") {
			n++
		}
	}
	if n != 3 {
		t.Fatalf("bootstrap calls %d\n%s", n, strings.Join(r.Cmds, "\n"))
	}
	if len(gaps) != 2 || gaps[0] != bootstrapGap {
		t.Fatalf("gaps %v", gaps)
	}
}

func TestTaskXMLEncodingRoundTrip(t *testing.T) {
	const text = "<?xml version=\"1.0\" encoding=\"UTF-16\"?>\n<Task>café</Task>\n"
	enc := encodeUTF16LE(text)
	if len(enc) < 2 || enc[0] != 0xFF || enc[1] != 0xFE {
		t.Fatalf("BOM %x", enc)
	}
	if got := decodeTaskXML(enc); got != text {
		t.Fatalf("bom round trip %q", got)
	}
	if got := decodeTaskXML(enc[2:]); got != text {
		t.Fatalf("no bom %q", got)
	}
	if !sameTaskXML([]byte(text), text) {
		t.Fatal("utf-8 bytes did not match")
	}
	crlf := strings.ReplaceAll(strings.ReplaceAll(text, `encoding="UTF-16"`, `encoding="utf-8"`), "\n", "\r\n")
	if !sameTaskXML(encodeUTF16LE(crlf)[2:], text) {
		t.Fatal("normalised xml did not match")
	}
}

func TestWindowsTaskUnchanged(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "node.toml")
	state := filepath.Join(dir, "state")
	const exe = `C:\Program Files\tether\tether.exe`
	want, err := daemon.WindowsTask(exe, cfg)
	if err != nil {
		t.Fatal(err)
	}
	xmlPath := filepath.Join(state, "tether-daemon.xml")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	stored := strings.ReplaceAll(want.XML, "\n", "\r\n")
	stored = strings.ReplaceAll(stored, `encoding="UTF-16"`, `encoding="UTF-8"`)
	raw := encodeUTF16LE(stored)
	if err := os.WriteFile(xmlPath, raw[2:], 0o600); err != nil {
		t.Fatal(err)
	}
	r := &RecordingRunner{}
	s := Service{GOOS: "windows", Exe: exe, ConfigPath: cfg, StateDir: state, XMLPath: xmlPath, Runner: r}
	plan, err := s.Plan()
	if err != nil || !plan.Ready {
		t.Fatalf("plan %+v err %v cmds %v", plan, err, r.Cmds)
	}
	before := len(r.Cmds)
	if err := s.Apply(); err != nil {
		t.Fatal(err)
	}
	for _, c := range r.Cmds[before:] {
		if strings.Contains(c, "/Create") || strings.Contains(c, "/Run") {
			t.Fatalf("unchanged task was rewritten: %s", c)
		}
	}

	os.Remove(xmlPath)
	r2 := &RecordingRunner{}
	s.Runner = r2
	if err := s.Apply(); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(xmlPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) < 2 || got[0] != 0xFF || got[1] != 0xFE {
		t.Fatalf("written task is not UTF-16LE with BOM: %x", got[:min(8, len(got))])
	}
	if decodeTaskXML(got) != want.XML {
		t.Fatalf("decoded task\n%s", decodeTaskXML(got))
	}
	plan, err = s.Plan()
	if err != nil || !plan.Ready {
		t.Fatalf("after write plan %+v err %v", plan, err)
	}
}
