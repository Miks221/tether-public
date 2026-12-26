package relay

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/Miks221/tether-public/internal/identity"
)

func writeRosterFile(t *testing.T, body string) (string, os.FileInfo) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "roster")
	if err := os.WriteFile(path, []byte(body), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return path, fi
}

func assertRosterKept(t *testing.T, path string, before os.FileInfo, body string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != body {
		t.Fatalf("roster changed:\n got %q\nwant %q", got, body)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if after.Mode().Perm() != before.Mode().Perm() {
		t.Fatalf("mode %o, want %o", after.Mode().Perm(), before.Mode().Perm())
	}
	uid, gid, ok := fileOwner(before)
	if !ok {
		return
	}
	uid2, gid2, ok2 := fileOwner(after)
	if !ok2 || uid != uid2 || gid != gid2 {
		t.Fatalf("owner %d:%d, want %d:%d", uid2, gid2, uid, gid)
	}
}

func TestRosterAllow(t *testing.T) {
	a, b := newIdentity(t), newIdentity(t)
	original := "# keep me\n\n" + RosterLine(a.ID(), a.Public(), "old desk") + "\n"
	path, before := writeRosterFile(t, original)

	replaced := RosterLine(a.ID(), a.Public(), "desk by the window")
	if err := Allow(path, replaced); err != nil {
		t.Fatal(err)
	}
	want := "# keep me\n\n" + replaced + "\n"
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("replace:\n got %q\nwant %q", got, want)
	}

	added := RosterLine(b.ID(), b.Public(), "phone upstairs")
	if err := Allow(path, "  "+added+"  "); err != nil {
		t.Fatal(err)
	}
	want = "# keep me\n\n" + replaced + "\n" + added + "\n"
	got, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("append:\n got %q\nwant %q", got, want)
	}
	if bytes.Count(got, []byte(a.ID())) != 1 {
		t.Fatalf("the same node must be one line: %q", got)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if after.Mode().Perm() != 0o640 {
		t.Fatalf("mode %o, want 0640", after.Mode().Perm())
	}
	uid, gid, ok := fileOwner(before)
	if ok {
		uid2, gid2, ok2 := fileOwner(after)
		if !ok2 || uid != uid2 || gid != gid2 {
			t.Fatalf("owner %d:%d, want %d:%d", uid2, gid2, uid, gid)
		}
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	left := 0
	for _, e := range entries {
		if e.Name() == ".roster.lock" {
			continue
		}
		left++
	}
	if left != 1 {
		t.Fatalf("roster replace left %d files", left)
	}
}

func TestRosterDeny(t *testing.T) {
	a, b := newIdentity(t), newIdentity(t)
	lineA := RosterLine(a.ID(), a.Public(), "desk by the window")
	lineB := RosterLine(b.ID(), b.Public(), "phone upstairs")
	original := "# keep me\n\n" + lineA + "\n" + lineB + "\n"
	path, before := writeRosterFile(t, original)

	if err := Deny(path, b.ID()); err != nil {
		t.Fatal(err)
	}
	want := "# keep me\n\n" + lineA + "\n"
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("deny:\n got %q\nwant %q", got, want)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if after.Mode().Perm() != before.Mode().Perm() {
		t.Fatalf("mode %o, want %o", after.Mode().Perm(), before.Mode().Perm())
	}
	uid, gid, ok := fileOwner(before)
	if ok {
		uid2, gid2, ok2 := fileOwner(after)
		if !ok2 || uid != uid2 || gid != gid2 {
			t.Fatalf("owner %d:%d, want %d:%d", uid2, gid2, uid, gid)
		}
	}

	kept, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := Deny(path, b.ID()); err == nil {
		t.Fatal("an unknown node id was accepted")
	}
	assertRosterKept(t, path, before, string(kept))
}

func TestRosterAllowRejectsForgedLine(t *testing.T) {
	a, b := newIdentity(t), newIdentity(t)
	original := "# keep me\n" + RosterLine(a.ID(), a.Public(), "desk") + "\n"
	path, before := writeRosterFile(t, original)

	forged := a.ID() + " " + identity.EncodePublic(b.Public()) + " forged note"
	err := Allow(path, forged)
	if err == nil {
		t.Fatal("a line whose node id is not its key's was accepted")
	}
	if bytes.Contains([]byte(err.Error()), []byte(identity.EncodePublic(b.Public()))) {
		t.Fatalf("the error repeats the key: %v", err)
	}
	assertRosterKept(t, path, before, original)

	if err := Allow(path, a.ID()+" not-a-key note"); err == nil {
		t.Fatal("a line with a bad key was accepted")
	}
	assertRosterKept(t, path, before, original)
}

func TestRosterTabAndDuplicates(t *testing.T) {
	a, b := newIdentity(t), newIdentity(t)
	tab := a.ID() + "\t" + identity.EncodePublic(a.Public()) + "\tdesk"
	space := RosterLine(a.ID(), a.Public(), "desk")
	other := RosterLine(b.ID(), b.Public(), "phone")
	path, _ := writeRosterFile(t, "# keep\n"+tab+"\n"+space+"\n"+other+"\n")

	replaced := RosterLine(a.ID(), a.Public(), "window")
	if err := Allow(path, replaced); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "# keep\n"+replaced+"\n"+other+"\n" {
		t.Fatalf("allow collapsed tabs:\n%q", got)
	}
	nodes, err := ParseRoster(got)
	if err != nil || len(nodes) != 2 || nodes[a.ID()] == nil {
		t.Fatalf("allow roster: %v %v", nodes, err)
	}
	if bytes.Count(got, []byte(a.ID())) != 1 {
		t.Fatalf("duplicate node line remains: %q", got)
	}

	dup := "# keep\n" + tab + "\n" + space + "\n" + other + "\n"
	if err := os.WriteFile(path, []byte(dup), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := Deny(path, a.ID()); err != nil {
		t.Fatal(err)
	}
	got, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "# keep\n"+other+"\n" {
		t.Fatalf("deny left a tab line:\n%q", got)
	}
	nodes, err = ParseRoster(got)
	if err != nil || nodes[a.ID()] != nil || nodes[b.ID()] == nil {
		t.Fatalf("deny roster: %v %v", nodes, err)
	}
}

func TestRosterResultRefusesABadEdit(t *testing.T) {
	a := newIdentity(t)
	line := RosterLine(a.ID(), a.Public(), "desk")
	tab := a.ID() + "\t" + identity.EncodePublic(a.Public()) + "\tother"
	if err := rosterResult([]string{line}, a.ID(), 0); err == nil {
		t.Fatal("a denied id that is still listed was accepted")
	}
	if err := rosterResult([]string{line, tab}, a.ID(), 1); err == nil {
		t.Fatal("two lines for one node were accepted")
	}
	if err := rosterResult([]string{line}, a.ID(), 1); err != nil {
		t.Fatal(err)
	}
	if err := rosterResult([]string{"# " + a.ID()}, a.ID(), 0); err != nil {
		t.Fatal(err)
	}
}
