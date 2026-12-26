//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package relay

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestRosterAllowConcurrent(t *testing.T) {
	if line := os.Getenv("TETHER_ROSTER_LOCK_LINE"); line != "" {
		rosterEditGate = func() { time.Sleep(200 * time.Millisecond) }
		if err := Allow(os.Getenv("TETHER_ROSTER_LOCK_PATH"), line); err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			os.Exit(1)
		}
		os.Exit(0)
	}
	a, b := newIdentity(t), newIdentity(t)
	path, _ := writeRosterFile(t, "# keep\n")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	lineA := RosterLine(a.ID(), a.Public(), "desk")
	lineB := RosterLine(b.ID(), b.Public(), "phone")
	var wg sync.WaitGroup
	errCh := make(chan error, 2)
	for _, line := range []string{lineA, lineB} {
		wg.Add(1)
		go func(line string) {
			defer wg.Done()
			cmd := exec.Command(exe, "-test.run=^TestRosterAllowConcurrent$", "-test.count=1")
			cmd.Env = append(os.Environ(),
				"TETHER_ROSTER_LOCK_PATH="+path,
				"TETHER_ROSTER_LOCK_LINE="+line,
			)
			out, err := cmd.CombinedOutput()
			if err != nil {
				errCh <- fmt.Errorf("%v: %s", err, out)
			}
		}(line)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	nodes, err := ParseRoster(got)
	if err != nil {
		t.Fatal(err)
	}
	if nodes[a.ID()] == nil || nodes[b.ID()] == nil || len(nodes) != 2 {
		t.Fatalf("concurrent allow lost a node:\n%s", got)
	}
	if !strings.HasPrefix(string(got), "# keep\n") {
		t.Fatalf("comment dropped:\n%s", got)
	}
	fi, err := os.Stat(filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".lock"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("lock mode %o, want 0600", fi.Mode().Perm())
	}
}

func TestRosterAllowKeepsOtherGroup(t *testing.T) {
	gids, err := unix.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	egid := os.Getegid()
	other := -1
	for _, g := range gids {
		if g != egid {
			other = g
			break
		}
	}
	if other < 0 {
		t.Skip("the process has no second group")
	}
	a := newIdentity(t)
	path, _ := writeRosterFile(t, "# keep\n"+RosterLine(a.ID(), a.Public(), "desk")+"\n")
	if err := os.Chown(path, -1, other); err != nil {
		t.Skipf("cannot change the roster group: %v", err)
	}
	if err := Allow(path, RosterLine(a.ID(), a.Public(), "window")); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	_, gid, ok := fileOwner(fi)
	if !ok || gid != other {
		t.Fatalf("gid %d, want %d", gid, other)
	}
}
