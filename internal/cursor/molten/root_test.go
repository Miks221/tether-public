package molten

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
)

func mkdir(t *testing.T, path string, mode os.FileMode) string {
	t.Helper()
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDataFolderSuffix(t *testing.T) {
	l := testLayout()
	for in, want := range map[string]string{
		".fakeapp":      "",
		".fakeapp-x":    "-x",
		".fakeapp-a b":  "-a_b",
		".fakeapp-":     "",
		"":              "",
		".other":        "-other",
		"plain":         "-plain",
		".fakeapp-測":    "-_",
		".fakeapp-😀":    "-__",
		"..fakeapp-dev": "-.fakeapp-dev",
	} {
		if got := DataFolderSuffix(l, in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

func TestDaemonRootSelection(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory modes are Unix")
	}
	home := t.TempDir()
	l := testLayout()
	base := mkdir(t, filepath.Join(home, ".fk", "daemon"), 0o700)
	test := mkdir(t, filepath.Join(home, ".fk", "daemon-tethertest"), 0o700)
	mkdir(t, filepath.Join(home, ".fk", "daemon", "backends", "0123456789abcdef"), 0o700)
	glass := mkdir(t, filepath.Join(home, ".fake-glass"), 0o700)
	mkdir(t, filepath.Join(home, ".fake-agents-nightly"), 0o700)

	got, err := SelectRoot(RootInput{GOOS: runtime.GOOS, Home: home, Layout: l, DataFolderName: ".fakeapp"})
	if err != nil || got != base {
		t.Fatalf("default install: %q %v, want %q", got, err, base)
	}
	got, err = SelectRoot(RootInput{GOOS: runtime.GOOS, Home: home, Layout: l, DataFolderName: ".fakeapp-tethertest"})
	if err != nil || got != test {
		t.Fatalf("test copy: %q %v, want %q", got, err, test)
	}
	// the override wins over the install's own root
	got, err = SelectRoot(RootInput{GOOS: runtime.GOOS, Home: home, Layout: l, DataFolderName: ".fakeapp", Override: glass})
	if err != nil || got != glass {
		t.Fatalf("override: %q %v, want %q", got, err, glass)
	}
	// a root the install would use but that is missing: no daemon there,
	// even though other roots exist
	_, err = SelectRoot(RootInput{GOOS: runtime.GOOS, Home: home, Layout: l, DataFolderName: ".fakeapp-beta"})
	if !errors.Is(err, ErrNoRoot) || ReasonOf(err) != ReasonDaemonMissing {
		t.Fatalf("missing root: %v (%q)", err, ReasonOf(err))
	}
	// the selected root's mode must be 0700
	mkdir(t, filepath.Join(home, ".fk", "daemon-open"), 0o755)
	_, err = SelectRoot(RootInput{GOOS: runtime.GOOS, Home: home, Layout: l, DataFolderName: ".fakeapp-open"})
	if !errors.Is(err, ErrBadRoot) || ReasonOf(err) != ReasonPeer {
		t.Fatalf("open root: %v", err)
	}
	if ReasonOf(nil) != "" {
		t.Fatal("no error, no reason")
	}

	// the exit guard looks wider: every candidate root and its backends
	cands, truncated := CandidateRoots(home, l)
	if truncated {
		t.Fatal("six roots reported as truncated")
	}
	sort.Strings(cands)
	want := []string{
		filepath.Join(home, ".fake-agents-nightly"),
		glass,
		base,
		filepath.Join(base, "backends", "0123456789abcdef"),
		filepath.Join(home, ".fk", "daemon-open"),
		test,
	}
	sort.Strings(want)
	if fmt.Sprint(cands) != fmt.Sprint(want) {
		t.Fatalf("candidates\n got %v\nwant %v", cands, want)
	}
	extra, _ := CandidateRoots(home, l, glass, "/elsewhere/override", "")
	if len(extra) != len(want)+1 || !contains(extra, "/elsewhere/override") {
		t.Fatalf("extras: %v", extra)
	}
	// an override outside the families still has its backends scanned
	over := mkdir(t, filepath.Join(t.TempDir(), "over"), 0o700)
	ob := mkdir(t, filepath.Join(over, "backends", "fedcba9876543210"), 0o700)
	ov, _ := CandidateRoots(home, l, over)
	if ov[0] != over || !contains(ov, ob) || len(ov) != len(want)+2 {
		t.Fatalf("override backends: %v", ov)
	}
}

func TestCandidateRootsBounded(t *testing.T) {
	home := t.TempDir()
	l := testLayout()
	for i := 0; i < 100; i++ {
		mkdir(t, filepath.Join(home, ".fk", fmt.Sprintf("daemon-%03d", i)), 0o700)
	}
	mkdir(t, filepath.Join(home, ".fk", "unrelated"), 0o700)
	if err := os.WriteFile(filepath.Join(home, ".fake-glass-file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	got, truncated := CandidateRoots(home, l)
	if len(got) != maxCandidateRoots || !truncated {
		t.Fatalf("%d candidates (truncated %v), want %d and truncated", len(got), truncated, maxCandidateRoots)
	}
	for _, c := range got {
		if strings.Contains(c, "unrelated") || strings.Contains(c, "glass-file") {
			t.Fatalf("not a daemon root: %s", c)
		}
	}
	if got, truncated := CandidateRoots("", l); got != nil || truncated {
		t.Fatal("no home, no candidates")
	}
	// exactly at the bound is complete
	home2 := t.TempDir()
	for i := 0; i < maxCandidateRoots; i++ {
		mkdir(t, filepath.Join(home2, ".fk", fmt.Sprintf("daemon-%03d", i)), 0o700)
	}
	if got, truncated := CandidateRoots(home2, l); len(got) != maxCandidateRoots || truncated {
		t.Fatalf("at the bound: %d, truncated %v", len(got), truncated)
	}
	// a backend past the bound truncates too
	mkdir(t, filepath.Join(home2, ".fk", "daemon-000", "backends", "x"), 0o700)
	if _, truncated := CandidateRoots(home2, l); !truncated {
		t.Fatal("a backend past the bound must truncate")
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func TestOverrideDirRejects(t *testing.T) {
	l := testLayout()
	home := "/home/bob"
	for _, dir := range []string{
		"",
		"relative/.fk/daemon",
		"/home/bob/.fk/../.fk/daemon",
		"/home/bob/.fk/daemon/..",
		"/home/bob",
		"/home/bob/",
		"/home/bobby/.fk/daemon",
		"/tmp/.fk/daemon",
		"/home/bob/.fk",
		"/home/bob/.fk/other",
		"/home/bob/.config/daemon",
		"/home/bob/.fake-glas",
		"/home/bob/x/.fake-glass",
		"/home/bob/.fk/daemon\x00x",
		"/home/bob/.fk/daemon\nx",
	} {
		if _, err := CheckOverride("linux", home, l, dir); err == nil {
			t.Errorf("accepted %q", dir)
		} else if ReasonOf(err) != ReasonPeer {
			t.Errorf("%q: reason %q", dir, ReasonOf(err))
		}
	}
	for dir, want := range map[string]string{
		"/home/bob/.fk/daemon":              "/home/bob/.fk/daemon",
		"/home/bob/.fk/daemon-x/":           "/home/bob/.fk/daemon-x",
		"/home/bob//.fk/./daemon-x":         "/home/bob/.fk/daemon-x",
		"/home/bob/.fk/daemon/backends/abc": "/home/bob/.fk/daemon/backends/abc",
		"/home/bob/.fake-glass":             "/home/bob/.fake-glass",
		"/home/bob/.fake-agents-test":       "/home/bob/.fake-agents-test",
	} {
		got, err := CheckOverride("linux", home, l, dir)
		if err != nil || got != want {
			t.Errorf("%q: %q %v, want %q", dir, got, err, want)
		}
	}
	// names compare case-sensitively except on Windows
	if _, err := CheckOverride("linux", home, l, "/home/bob/.FK/daemon"); err == nil {
		t.Error("case-folded name accepted on Linux")
	}

	if runtime.GOOS == "windows" {
		return
	}
	// on disk: the override must be a real 0700 directory of ours
	realHome := t.TempDir()
	good := mkdir(t, filepath.Join(realHome, ".fk", "daemon-ok"), 0o700)
	if got, err := SelectRoot(RootInput{GOOS: runtime.GOOS, Home: realHome, Layout: l, Override: good}); err != nil || got != good {
		t.Fatalf("good override: %q %v", got, err)
	}
	loose := mkdir(t, filepath.Join(realHome, ".fk", "daemon-loose"), 0o750)
	elsewhere := mkdir(t, filepath.Join(t.TempDir(), "target"), 0o700)
	link := filepath.Join(realHome, ".fk", "daemon-link")
	if err := os.Symlink(elsewhere, link); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(realHome, ".fk", "daemon-file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for dir, wantErr := range map[string]error{
		loose:                                 ErrBadRoot,
		link:                                  ErrBadRoot,
		file:                                  ErrBadRoot,
		filepath.Join(realHome, ".fk", "dmn"): ErrBadRoot,
		filepath.Join(realHome, ".fk", "daemon-missing"): ErrNoRoot,
	} {
		_, err := SelectRoot(RootInput{GOOS: runtime.GOOS, Home: realHome, Layout: l, Override: dir})
		if !errors.Is(err, wantErr) {
			t.Errorf("%s: %v, want %v", dir, err, wantErr)
		}
	}
}

func TestPathsWindows(t *testing.T) {
	l := testLayout()
	env := map[string]string{
		"USERPROFILE": `C:\Users\Bob`,
		"HOME":        `C:\msys64\home\bob`,
		"APPDATA":     `C:\Users\Bob\AppData\Roaming`,
	}
	getenv := func(k string) string { return env[k] }
	home, err := HomeDir("windows", getenv)
	if err != nil || home != `C:\Users\Bob` {
		t.Fatalf("Windows home: %q %v (the daemon root is under %%USERPROFILE%%)", home, err)
	}
	root := DefaultRoot("windows", home, l, ".fakeapp-tethertest")
	if root != `C:\Users\Bob\.fk\daemon-tethertest` {
		t.Fatalf("root %q", root)
	}
	if got := l.Address("windows", root, "Bob"); !strings.HasPrefix(got, `\\.\pipe\fake-pipe-Bob-`) {
		t.Fatalf("address %q", got)
	}
	if got := LogsRoot("windows", env["APPDATA"]+`\App\User\globalStorage\state.vscdb`); got != `C:\Users\Bob\AppData\Roaming\App\logs` {
		t.Fatalf("logs root %q", got)
	}
	cands := map[string]string{
		`C:\Users\Bob\.fk\daemon-x`:            `C:\Users\Bob\.fk\daemon-x`,
		`c:\users\bob\.FK\Daemon-X\`:           `c:\users\bob\.FK\Daemon-X`,
		`C:/Users/Bob/.fake-glass`:             `C:\Users\Bob\.fake-glass`,
		`C:\Users\Bob\.fk\daemon\backends\abc`: `C:\Users\Bob\.fk\daemon\backends\abc`,
	}
	for dir, want := range cands {
		got, err := CheckOverride("windows", home, l, dir)
		if err != nil || got != want {
			t.Errorf("windows override %q: %q %v, want %q", dir, got, err, want)
		}
	}
	for _, dir := range []string{
		`C:\Users\Bob\.fk\..\.fk\daemon`, `D:\.fk\daemon`, `\\server\share\.fk\daemon`, `.fk\daemon`, `C:\Users\Bobby\.fk\daemon`, `C:\Users\Bob`,
		// names Windows rewrites or reads as streams: trailing dots and
		// spaces, ".." variants, colons past the drive
		`C:\Users\Bob\.fk\daemon-x\.. `, `C:\Users\Bob\.fk\daemon-x\. `, `C:\Users\Bob\.fk\daemon-x\...`,
		`C:\Users\Bob\.fk.\daemon`, `C:\Users\Bob\.fk \daemon`, `C:\Users\Bob\.fake-glass.`, `C:\Users\Bob\.fake-glass `,
		`C:\Users\Bob\.fake-glass:ads`, `C:\Users\Bob\.fk\daemon:x\y`, `C:\Users\Bob\.\.fk\daemon`, `C:\Users\Bob\.fk\daemon\.`,
	} {
		if _, err := CheckOverride("windows", home, l, dir); err == nil {
			t.Errorf("windows override %q accepted", dir)
		}
	}

	// Unix: $HOME
	uhome, err := HomeDir("darwin", func(k string) string {
		return map[string]string{"HOME": "/Users/bob", "USERPROFILE": "/nope"}[k]
	})
	if err != nil || uhome != "/Users/bob" {
		t.Fatalf("unix home %q %v", uhome, err)
	}
	if got := l.Address("darwin", "/Users/bob/.fk/daemon", "bob"); got != "/Users/bob/.fk/daemon/d.sock" {
		t.Fatalf("unix address %q", got)
	}
	// another platform's home cannot be guessed
	if runtime.GOOS != "windows" {
		if _, err := HomeDir("windows", func(string) string { return "" }); err == nil {
			t.Fatal("no USERPROFILE on another platform must fail")
		}
	}
}

func TestProductDataFolder(t *testing.T) {
	dir := t.TempDir()
	if _, err := ProductDataFolder(dir); err == nil {
		t.Fatal("missing product.json")
	}
	if err := os.WriteFile(filepath.Join(dir, "product.json"), []byte(`{"version":"9.9.9","dataFolderName":".fakeapp-x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ProductDataFolder(dir)
	if err != nil || got != ".fakeapp-x" {
		t.Fatalf("%q %v", got, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "product.json"), []byte(`{"dataFolderName":7}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ProductDataFolder(dir); err == nil {
		t.Fatal("a non-string dataFolderName")
	}
}
