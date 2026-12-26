package launch

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ErrMainChanged: the process Children was asked about is no longer that
// Cursor main process (gone, restarted, its id reused) or its start time
// cannot be confirmed.
var ErrMainChanged = errors.New("cursor: main process changed")

// Children lists the direct children of Cursor's main process main, with
// their command lines. It takes one process snapshot and first confirms in
// it that main.PID is still a Cursor main process started at main.Started;
// otherwise it returns ErrMainChanged and no children. A zero Process has
// no children.
func (l *Launcher) Children(main Process) ([]ProcInfo, error) {
	if main.PID <= 0 {
		return nil, nil
	}
	exe := l.Executable()
	procs, err := l.list(filepath.Base(exe))
	if err != nil {
		return nil, fmt.Errorf("cursor: list processes: %w", err)
	}
	var self *ProcInfo
	for i := range procs {
		if procs[i].PID == main.PID {
			self = &procs[i]
			break
		}
	}
	switch {
	case self == nil:
		return nil, fmt.Errorf("%w: pid %d is gone", ErrMainChanged, main.PID)
	case strings.Contains(self.CmdLine, "--type=") || !anyExeOf(*self, candidates(exe)):
		return nil, fmt.Errorf("%w: pid %d is not Cursor's main process", ErrMainChanged, main.PID)
	case main.Started.IsZero() || self.Started.IsZero():
		return nil, fmt.Errorf("%w: start time of pid %d unknown", ErrMainChanged, main.PID)
	case !self.Started.Equal(main.Started):
		return nil, fmt.Errorf("%w: pid %d started at another time", ErrMainChanged, main.PID)
	}
	return ChildrenOf(procs, main.PID), nil
}

func anyExeOf(p ProcInfo, exes []string) bool {
	for _, exe := range exes {
		if isExe(p, exe) {
			return true
		}
	}
	return false
}

// ChildrenOf is mainPID's direct children in procs (grandchildren are
// other programs' business: terminals, tools, extension processes). Where
// start times are known, a process started before its parent is not its
// child: its parent id belongs to an earlier process (treeOf).
func ChildrenOf(procs []ProcInfo, mainPID int) []ProcInfo {
	var parent *ProcInfo
	for i := range procs {
		if procs[i].PID == mainPID {
			parent = &procs[i]
			break
		}
	}
	if parent == nil {
		return nil
	}
	var out []ProcInfo
	for _, p := range procs {
		if p.PPID != mainPID || p.PID == mainPID {
			continue
		}
		if !p.Started.IsZero() && !parent.Started.IsZero() && p.Started.Before(parent.Started) {
			continue
		}
		out = append(out, p)
	}
	return out
}

// psRow is one line of `ps -o pid=,ppid=,lstart=,command=` under LC_ALL=C;
// lstart is "Wed Dec  2 20:52:01 2026" in local time.
var psRow = regexp.MustCompile(`^\s*(\d+)\s+(\d+)\s+(?:([A-Z][a-z]{2} [A-Z][a-z]{2} [ \d]\d \d{2}:\d{2}:\d{2} \d{4})\s+)?(.*)$`)

// parsePSTable reads ps output; a row whose start time does not parse keeps
// a zero Started.
func parsePSTable(out []byte, loc *time.Location) []ProcInfo {
	var procs []ProcInfo
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		m := psRow.FindStringSubmatch(sc.Text())
		if m == nil {
			continue
		}
		pid, _ := strconv.Atoi(m[1])
		ppid, _ := strconv.Atoi(m[2])
		p := ProcInfo{PID: pid, PPID: ppid, CmdLine: m[4]}
		if m[3] != "" {
			if t, err := time.ParseInLocation("Mon Jan _2 15:04:05 2006", m[3], loc); err == nil {
				p.Started = t
			}
		}
		procs = append(procs, p)
	}
	return procs
}
