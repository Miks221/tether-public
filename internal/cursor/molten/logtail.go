package molten

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

const (
	logTailBytes = 256 << 10         // main.log is read from this far before its end
	logDirSlack  = 2 * time.Minute   // a log directory may be named this long before the main process's start time
	logDirLayout = "20060102T150405" // log directory names, local time
)

// LogsRoot is <userData>/logs for the state.vscdb path
// <userData>/User/globalStorage/state.vscdb, using goos's path rules.
func LogsRoot(goos, stateDB string) string {
	if stateDB == "" {
		return ""
	}
	p := pathsFor(goos)
	return p.join(p.dir(p.dir(p.dir(stateDB))), "logs")
}

// LogDir picks the log directory of the running main process: the newest
// one named no earlier than its start time minus logDirSlack (current).
// Without a running main process (or its start time) it is the newest
// directory, not current. Symlinks and names that are not log directory
// names are skipped; "" when there is none.
func LogDir(logsRoot string, mainStart time.Time, running bool) (dir string, current bool) {
	if logsRoot == "" {
		return "", false
	}
	entries, err := os.ReadDir(logsRoot)
	if err != nil {
		return "", false
	}
	byStart := running && !mainStart.IsZero()
	floor := mainStart.Add(-logDirSlack)
	var best time.Time
	for _, e := range entries {
		if !e.IsDir() { // a DirEntry of a symlink is not a directory
			continue
		}
		at, err := time.ParseInLocation(logDirLayout, e.Name(), time.Local)
		if err != nil || (byStart && at.Before(floor)) {
			continue
		}
		if dir == "" || at.After(best) {
			dir, best = filepath.Join(logsRoot, e.Name()), at
		}
	}
	return dir, dir != "" && byStart
}

// MainLogVerdict reads the last logTailBytes of dir/main.log and returns the
// verdict of the last decision line in it. Only lines carrying the spec's
// tag are looked at, and of those only the verdict leaves this function. A
// line cut by the start of the window and an unterminated last line are
// dropped. main.log must be a regular file, not a symlink.
func MainLogVerdict(s *Spec, dir string) (Verdict, error) {
	if s == nil {
		return VerdictNone, errors.New("molten: no spec")
	}
	path := filepath.Join(dir, "main.log")
	before, err := os.Lstat(path)
	if err != nil {
		return VerdictNone, err
	}
	if !before.Mode().IsRegular() {
		return VerdictNone, fmt.Errorf("molten: main.log is not a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return VerdictNone, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return VerdictNone, err
	}
	if !os.SameFile(before, fi) {
		return VerdictNone, fmt.Errorf("molten: main.log changed while opening")
	}
	start := fi.Size() - logTailBytes
	if start < 0 {
		start = 0
	}
	buf := make([]byte, fi.Size()-start)
	n, err := f.ReadAt(buf, start)
	if err != nil && !errors.Is(err, io.EOF) {
		return VerdictNone, err
	}
	buf = buf[:n]
	if start > 0 {
		i := bytes.IndexByte(buf, '\n')
		if i < 0 {
			return VerdictNone, nil
		}
		buf = buf[i+1:]
	}
	// a line still being written is not a line yet
	buf = buf[:bytes.LastIndexByte(buf, '\n')+1]
	return lastVerdict(s, buf), nil
}

// logPrefix is the time stamp and level that start every line of an
// Electron main log ("2026-12-02 20:52:01.123 [info] ").
var logPrefix = regexp.MustCompile(`^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}(?:\.\d+)? \[[a-z]+\] `)

// lastVerdict scans complete lines from the end. A decision line has the
// tag right after the log prefix; a tag quoted later in a message does not
// count.
func lastVerdict(s *Spec, buf []byte) Verdict {
	tag := []byte(s.LogTag)
	for len(buf) > 0 {
		i := bytes.LastIndexByte(buf[:len(buf)-1], '\n')
		line := bytes.TrimRight(buf[i+1:], "\r\n")
		buf = buf[:i+1]
		p := logPrefix.FindIndex(line)
		if p == nil || !bytes.HasPrefix(line[p[1]:], tag) {
			continue
		}
		for _, r := range s.LogRules {
			if r.Pattern != nil && r.Pattern.Match(line) {
				return r.Verdict
			}
		}
	}
	return VerdictNone
}

// ReadHint is LogDir followed by MainLogVerdict: the hint recognition uses.
// Anything unreadable is no hint.
func ReadHint(s *Spec, logsRoot string, mainStart time.Time, running bool) LogHint {
	dir, current := LogDir(logsRoot, mainStart, running)
	if dir == "" {
		return LogHint{}
	}
	v, err := MainLogVerdict(s, dir)
	if err != nil || v == VerdictNone {
		return LogHint{}
	}
	return LogHint{Verdict: v, Current: current}
}
