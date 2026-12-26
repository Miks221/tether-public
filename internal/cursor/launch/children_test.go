package launch

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const fakeExe = "/Apps/Fake.app/Contents/MacOS/Fake"

func childTable(t0 time.Time) []ProcInfo {
	return []ProcInfo{
		{PID: 1, PPID: 0, CmdLine: "/sbin/launchd", Started: t0.Add(-time.Hour)},
		{PID: 50, PPID: 1, CmdLine: fakeExe, Started: t0},
		{PID: 51, PPID: 50, CmdLine: fakeExe + " Helper --type=gpu-process", Started: t0.Add(time.Second)},
		{PID: 52, PPID: 50, CmdLine: fakeExe + " Helper (Renderer) --type=renderer --marker", Started: t0.Add(2 * time.Second)},
		{PID: 53, PPID: 52, CmdLine: "/bin/rg -- --type=renderer --marker", Started: t0.Add(3 * time.Second)},                   // grandchild
		{PID: 54, PPID: 50, CmdLine: fakeExe + " --type=renderer --marker stale", Started: t0.Add(-time.Minute)},                // older than its parent: an orphan whose parent id was reused
		{PID: 60, PPID: 1, CmdLine: fakeExe + " --type=renderer --marker other main", Started: t0.Add(time.Second)},             // another tree
		{PID: 55, PPID: 50, CmdLine: fakeExe + " Helper --type=utility --utility-sub-type=node.mojom.NodeService", Started: t0}, // same tick as the main process
	}
}

func TestChildrenOfMain(t *testing.T) {
	t0 := time.Unix(1_800_000_000, 0)
	procs := childTable(t0)
	kids := ChildrenOf(procs, 50)
	var got []int
	for _, k := range kids {
		got = append(got, k.PID)
	}
	if fmt.Sprint(got) != "[51 52 55]" {
		t.Fatalf("direct children %v (grandchildren and orphans do not count)", got)
	}
	if kids[1].CmdLine != procs[3].CmdLine {
		t.Fatalf("command line not kept: %q", kids[1].CmdLine)
	}
	if ChildrenOf(procs, 999) != nil {
		t.Fatal("a main process that is not running has no children")
	}
	if ChildrenOf(procs, 53) != nil {
		t.Fatal("a leaf has no children")
	}
	// without start times (a lister that cannot read them) the parent id decides
	var bare []ProcInfo
	for _, p := range procs {
		p.Started = time.Time{}
		bare = append(bare, p)
	}
	if n := len(ChildrenOf(bare, 50)); n != 4 {
		t.Fatalf("by parent id: %d children", n)
	}
}

func TestChildrenChecksMainProcess(t *testing.T) {
	t0 := time.Unix(1_800_000_000, 0)
	procs := childTable(t0)
	var hint string
	l := New(Options{Executable: fakeExe})
	l.list = func(h string) ([]ProcInfo, error) { hint = h; return procs, nil }
	main := Process{PID: 50, Started: t0}
	kids, err := l.Children(main)
	if err != nil || len(kids) != 3 || hint != "Fake" {
		t.Fatalf("same main process: %v %v hint %q", kids, err, hint)
	}
	for name, c := range map[string]struct {
		main  Process
		procs []ProcInfo
	}{
		"gone":            {main, procs[2:]},
		"restarted":       {Process{PID: 50, Started: t0.Add(-time.Second)}, procs},
		"start unknown":   {Process{PID: 50}, procs},
		"pid now a child": {Process{PID: 52, Started: t0.Add(2 * time.Second)}, procs},
		"pid reused":      {main, append([]ProcInfo{{PID: 50, PPID: 1, CmdLine: "/usr/bin/python3 x.py", Started: t0}}, procs[2:]...)},
		"snapshot without start": {main, func() []ProcInfo {
			out := append([]ProcInfo(nil), procs...)
			out[1].Started = time.Time{}
			return out
		}()},
	} {
		l.list = func(string) ([]ProcInfo, error) { return c.procs, nil }
		kids, err := l.Children(c.main)
		if !errors.Is(err, ErrMainChanged) || kids != nil {
			t.Errorf("%s: %v %v", name, kids, err)
		}
	}
	l.list = func(string) ([]ProcInfo, error) { return nil, errors.New("ps failed") }
	if _, err := l.Children(main); err == nil || errors.Is(err, ErrMainChanged) {
		t.Fatalf("a failed snapshot: %v", err)
	}
	if kids, err := l.Children(Process{}); err != nil || kids != nil {
		t.Fatalf("no main process: %v %v", kids, err)
	}
}

// The lister reports start times on every platform, so Find's Process
// carries one and Children can check it.
func TestListerReadsStartTimes(t *testing.T) {
	self, _ := os.Executable()
	procs, err := listProcesses(filepath.Base(self))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range procs {
		if p.PID != os.Getpid() {
			continue
		}
		now := time.Now()
		if p.Started.IsZero() || p.Started.After(now.Add(2*time.Second)) || p.Started.Before(now.Add(-time.Hour)) {
			t.Fatalf("start time of this process: %v (now %v)", p.Started, now)
		}
		return
	}
	t.Fatal("this process not listed")
}

func TestParsePSTable(t *testing.T) {
	loc := time.FixedZone("X", 8*3600)
	out := []byte("" +
		"    1     0 Wed Dec  2 08:00:00 2026     /sbin/launchd\n" +
		"  500     1 Wed Dec  2 20:52:01 2026     /Apps/Fake.app/Contents/MacOS/Fake --flag\n" +
		"  501   500 Thu Jan 15 09:05:59 2027     /bin/zsh -l\n" +
		"  502   500 not a date at all  /x\n" +
		"garbage\n")
	procs := parsePSTable(out, loc)
	if len(procs) != 4 {
		t.Fatalf("%d rows: %+v", len(procs), procs)
	}
	want := time.Date(2026, 12, 2, 20, 52, 1, 0, loc)
	if p := procs[1]; p.PID != 500 || p.PPID != 1 || !p.Started.Equal(want) || p.CmdLine != "/Apps/Fake.app/Contents/MacOS/Fake --flag" {
		t.Fatalf("row %+v", p)
	}
	if !procs[2].Started.Equal(time.Date(2027, 1, 15, 9, 5, 59, 0, loc)) || procs[2].CmdLine != "/bin/zsh -l" {
		t.Fatalf("row %+v", procs[2])
	}
	if p := procs[3]; p.PID != 502 || !p.Started.IsZero() || p.CmdLine != "not a date at all  /x" {
		t.Fatalf("row without a start time %+v", p)
	}
}
