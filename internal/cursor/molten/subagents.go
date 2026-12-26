package molten

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"
)

const (
	linksFile     = "subagent-links.json"
	linksMax      = 4 << 20 // a larger links file is not read
	gateTailBytes = 8 << 20 // each engine log is read from this far before its end
	gateMarkBytes = 64      // bytes before the read offset that must not change for a read to go on from there
)

// gateLogs are the engine's log and the one it rotated, newest first.
var gateLogs = [2]string{"molten.log", "molten.log.1"}

var (
	gateMarkers = [2][]byte{[]byte("statsig:"), []byte("gates {")}
	gateValue   = regexp.MustCompile(`"glass_subagent_followups"\s*:\s*(true|false)\b`)
)

// EngineDir is the Molten engine's own data directory, <userData>/molten,
// for the state.vscdb path <userData>/User/globalStorage/state.vscdb, using
// goos's path rules.
func EngineDir(goos, stateDB string) string {
	if stateDB == "" {
		return ""
	}
	p := pathsFor(goos)
	return p.join(p.dir(p.dir(p.dir(stateDB))), "molten")
}

// Link is what subagent-links.json says of one session.
type Link struct {
	Parent   string
	Title    string
	Embedded bool
}

// Links reads the engine's subagent-links.json and keeps the last read
// while the file's size and modification time stay.
type Links struct {
	mu    sync.Mutex
	ok    bool
	path  string
	size  int64
	mod   time.Time
	links map[string]Link
}

// Read is the links in dir. A file that is missing, not a regular file (a
// symlink is not), larger than 4 MiB or not a JSON object is no links. An
// entry whose key or parentId is not a session id, or whose title is not a
// string, is skipped. The map is shared: callers do not change it.
func (l *Links) Read(dir string) map[string]Link {
	if dir == "" {
		return nil
	}
	path := filepath.Join(dir, linksFile)
	l.mu.Lock()
	defer l.mu.Unlock()
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() || before.Size() > linksMax {
		l.ok, l.links = false, nil
		return nil
	}
	if l.ok && l.path == path && l.size == before.Size() && l.mod.Equal(before.ModTime()) {
		return l.links
	}
	data, fi, err := readRegular(path, before, linksMax)
	if err != nil {
		l.ok, l.links = false, nil
		return nil
	}
	l.ok, l.path, l.size, l.mod, l.links = true, path, fi.Size(), fi.ModTime(), parseLinks(data)
	return l.links
}

// readRegular reads path, which Lstat found as before, when the file opened
// is that same regular file and no larger than max.
func readRegular(path string, before os.FileInfo, max int64) ([]byte, os.FileInfo, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !os.SameFile(before, fi) || !fi.Mode().IsRegular() || fi.Size() > max {
		return nil, nil, errors.New("molten: file changed while opening")
	}
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, nil, err
	}
	if int64(len(data)) > max {
		return nil, nil, errors.New("molten: file too large")
	}
	return data, fi, nil
}

func parseLinks(data []byte) map[string]Link {
	out := map[string]Link{}
	var top map[string]json.RawMessage
	if json.Unmarshal(data, &top) != nil {
		return out
	}
	for id, raw := range top {
		if !sessionID(id) {
			continue
		}
		var entry map[string]json.RawMessage
		if json.Unmarshal(raw, &entry) != nil || entry == nil {
			continue
		}
		parent, ok := jsonString(entry["parentId"])
		if !ok || !sessionID(parent) {
			continue
		}
		title, ok := jsonString(entry["title"])
		if !ok {
			continue
		}
		out[id] = Link{Parent: parent, Title: title, Embedded: bytes.Equal(bytes.TrimSpace(entry["embedded"]), []byte("true"))}
	}
	return out
}

// jsonString is raw as a string when raw is a JSON string (not null).
func jsonString(raw json.RawMessage) (string, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '"' {
		return "", false
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return "", false
	}
	return s, true
}

// sessionID is the shape of a daemon session id.
func sessionID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for i, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || i > 0 && (r == '-' || r == '_')) {
			return false
		}
	}
	return true
}

// Gate reads the last glass_subagent_followups value the engine logged.
// Each log is read once in full (its last 8 MiB) and then only what was
// appended; a log that shrank, was replaced or was rewritten before the
// point already read is read again in full.
type Gate struct {
	mu    sync.Mutex
	files [2]gateFile
}

type gateFile struct {
	fi   os.FileInfo // the file read last; nil when none
	size int64
	mod  time.Time
	off  int64  // just past the last complete line read
	mark []byte // the bytes just before off
	seen bool   // a gate line was found before off
	on   bool
}

// Read is the latest value in dir/logs: molten.log first, then
// molten.log.1. known is false when neither holds one. A log that is not a
// regular file (a symlink is not) is not read. Only lines that carry both
// "statsig:" and "gates {" are looked at, and of those only this value.
func (g *Gate) Read(dir string) (on, known bool) {
	if dir == "" {
		return false, false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for i, name := range gateLogs {
		f := &g.files[i]
		f.scan(filepath.Join(dir, "logs", name))
		if f.seen {
			return f.on, true
		}
	}
	return false, false
}

func (f *gateFile) scan(path string) {
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() {
		*f = gateFile{}
		return
	}
	file, err := os.Open(path)
	if err != nil {
		*f = gateFile{}
		return
	}
	defer file.Close()
	fi, err := file.Stat()
	if err != nil || !os.SameFile(before, fi) || !fi.Mode().IsRegular() {
		*f = gateFile{}
		return
	}
	size, mod := fi.Size(), fi.ModTime()
	same := f.fi != nil && os.SameFile(f.fi, fi)
	if same && size == f.size && mod.Equal(f.mod) {
		return
	}
	if !same || size <= f.size || !bytes.Equal(readMark(file, f.off), f.mark) {
		*f = gateFile{}
	}
	start, cut := f.off, false
	if size-start > gateTailBytes {
		start, cut = size-gateTailBytes, true
		f.seen, f.on = false, false
	}
	buf := make([]byte, size-start)
	n, err := file.ReadAt(buf, start)
	if err != nil && !errors.Is(err, io.EOF) {
		*f = gateFile{}
		return
	}
	buf = buf[:n]
	base := start
	if cut {
		i := bytes.IndexByte(buf, '\n')
		if i < 0 {
			buf = nil
		} else {
			buf, base = buf[i+1:], base+int64(i+1)
		}
	}
	// a line still being written is read when it is complete
	buf = buf[:bytes.LastIndexByte(buf, '\n')+1]
	if on, ok := lastGate(buf); ok {
		f.seen, f.on = true, on
	}
	f.fi, f.size, f.mod, f.off = fi, size, mod, base+int64(len(buf))
	f.mark = readMark(file, f.off)
}

// readMark is the gateMarkBytes (fewer near the start) before off.
func readMark(file *os.File, off int64) []byte {
	start := max(off-gateMarkBytes, 0)
	buf := make([]byte, off-start)
	n, _ := file.ReadAt(buf, start)
	return buf[:n]
}

// lastGate is the value on the last gate line in buf.
func lastGate(buf []byte) (on, ok bool) {
	for len(buf) > 0 {
		i := bytes.LastIndexByte(buf[:len(buf)-1], '\n')
		line := buf[i+1:]
		buf = buf[:i+1]
		if !bytes.Contains(line, gateMarkers[0]) {
			continue
		}
		j := bytes.Index(line, gateMarkers[1])
		if j < 0 {
			continue
		}
		m := gateValue.FindAllSubmatch(line[j:], -1)
		if len(m) == 0 {
			continue
		}
		return string(m[len(m)-1][1]) == "true", true
	}
	return false, false
}
