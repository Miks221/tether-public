package dsh

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/klauspost/compress/zstd"
)

// While DSH is closed its sessions are read from disk, read-only:
// <home>/sessions/<cwd key>/<id>/session.v4.jsonl.zstd (session.jsonl.zstd
// before format 4). The first line is the session header, the rest are the
// events the bridge's sessionController.inspect would return. Titles and the
// last prompt time come from DSH's own list cache,
// <home>/storages/session_projcache/sessions/<id>.json. Only regular files
// are read; a session file larger than MaxOfflineLog once decompressed is not.
const (
	MaxOfflineLog   = 64 << 20
	maxOfflineCache = 4 << 20
	maxHeaderLine   = 64 << 10
)

// ErrOfflineUnavailable is any session that cannot be read from disk.
var ErrOfflineUnavailable = errors.New("dsh: offline session unavailable")

var sessionLogs = []string{"session.v4.jsonl.zstd", "session.jsonl.zstd"}

// formats are the session header versions whose events Project knows.
var formats = map[int]bool{0: true, 4: true}

// OfflineRow is one session in the list read from disk.
type OfflineRow struct {
	ID        string
	Title     string
	Workspace string
	UpdatedAt int64
}

type header struct {
	Type      string `json:"type"`
	Version   int    `json:"version"`
	ID        string `json:"id"`
	CreatedAt int64  `json:"createdAt"`
	Cwd       string `json:"cwd"`
	Origin    string `json:"origin"`
}

// OfflineList is the sessions under home, newest first, at most limit.
// valid filters the ids (the node's pattern); same compares workspaces.
func OfflineList(home, workspace string, limit int, valid func(string) bool, same func(a, b string) bool) []OfflineRow {
	keys, err := os.ReadDir(filepath.Join(home, "sessions"))
	if err != nil {
		return nil
	}
	dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(MaxOfflineLog))
	if err != nil {
		return nil
	}
	defer dec.Close()
	var rows []OfflineRow
	var untitled []string
	for _, key := range keys {
		if !key.IsDir() {
			continue
		}
		dirs, err := os.ReadDir(filepath.Join(home, "sessions", key.Name()))
		if err != nil {
			continue
		}
		for _, d := range dirs {
			if !d.IsDir() || !valid(d.Name()) {
				continue
			}
			path, fi := sessionLog(filepath.Join(home, "sessions", key.Name(), d.Name()))
			if path == "" {
				continue
			}
			h, ok := readHeader(dec, path)
			if !ok || h.ID != d.Name() || h.Origin == "subagent" || h.Cwd == "" {
				continue
			}
			if workspace != "" && !same(h.Cwd, workspace) {
				continue
			}
			title, last, known := cachedHint(home, h.ID)
			at := max(h.CreatedAt, last)
			if at == 0 {
				at = fi.ModTime().UnixMilli()
			}
			rows = append(rows, OfflineRow{ID: h.ID, Title: title, Workspace: h.Cwd, UpdatedAt: at})
			if !known {
				untitled = append(untitled, h.ID)
			}
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].UpdatedAt != rows[j].UpdatedAt {
			return rows[i].UpdatedAt > rows[j].UpdatedAt
		}
		return rows[i].ID < rows[j].ID
	})
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}
	// as the bridge does, a session the cache has no title for is folded,
	// and only when it is on this page
	need := map[string]bool{}
	for _, id := range untitled {
		need[id] = true
	}
	for i := range rows {
		if !need[rows[i].ID] {
			continue
		}
		if p, err := OfflineProject(home, rows[i].ID); err == nil {
			rows[i].Title, _ = clip(oneLine(p.Title), maxDetail)
		}
	}
	return rows
}

// OfflineProject folds one session read from disk. A session still open in
// DSH is not; the node reads from disk only while no bridge is connected.
func OfflineProject(home, id string) (Projection, error) {
	if id == "" || id == "." || id == ".." || filepath.Base(id) != id || strings.ContainsAny(id, `/\`) {
		return Projection{}, ErrOfflineUnavailable
	}
	path := findLog(home, id)
	if path == "" {
		return Projection{}, ErrOfflineUnavailable
	}
	events, err := readEvents(path, id)
	if err != nil {
		return Projection{}, err
	}
	p := Project(events)
	// nothing runs or waits while DSH is closed
	p.Generating, p.Asks = false, nil
	return p, nil
}

func findLog(home, id string) string {
	keys, err := os.ReadDir(filepath.Join(home, "sessions"))
	if err != nil {
		return ""
	}
	for _, key := range keys {
		if !key.IsDir() {
			continue
		}
		dir := filepath.Join(home, "sessions", key.Name(), id)
		if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
			continue
		}
		if path, _ := sessionLog(dir); path != "" {
			return path
		}
	}
	return ""
}

// sessionLog is the regular session file in dir, format 4 first.
func sessionLog(dir string) (string, os.FileInfo) {
	for _, name := range sessionLogs {
		path := filepath.Join(dir, name)
		fi, err := os.Lstat(path)
		if err == nil && fi.Mode().IsRegular() {
			return path, fi
		}
	}
	return "", nil
}

func readHeader(dec *zstd.Decoder, path string) (header, bool) {
	f, err := os.Open(path)
	if err != nil {
		return header{}, false
	}
	defer f.Close()
	if err := dec.Reset(f); err != nil {
		return header{}, false
	}
	line, err := bufio.NewReaderSize(io.LimitReader(dec, maxHeaderLine), 4096).ReadSlice('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return header{}, false
	}
	var h header
	if json.Unmarshal(bytes.TrimSpace(line), &h) != nil || h.Type != "session" || !formats[h.Version] {
		return header{}, false
	}
	return h, true
}

func readEvents(path, id string) ([]Event, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, ErrOfflineUnavailable
	}
	defer f.Close()
	dec, err := zstd.NewReader(f, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(MaxOfflineLog))
	if err != nil {
		return nil, ErrOfflineUnavailable
	}
	defer dec.Close()
	raw, err := io.ReadAll(io.LimitReader(dec, MaxOfflineLog+1))
	// a file DSH was writing when it stopped can end in a cut frame: what
	// came before it is kept, and the cut last line is dropped below
	if err != nil && len(raw) == 0 {
		return nil, ErrOfflineUnavailable
	}
	if len(raw) > MaxOfflineLog {
		return nil, ErrOfflineUnavailable
	}
	lines := bytes.Split(raw, []byte("\n"))
	var h header
	if len(lines) == 0 || json.Unmarshal(bytes.TrimSpace(lines[0]), &h) != nil || h.Type != "session" || h.ID != id || !formats[h.Version] || h.Origin == "subagent" {
		return nil, ErrOfflineUnavailable
	}
	events := make([]Event, 0, len(lines))
	for _, line := range lines[1:] {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var e Event
		if json.Unmarshal(line, &e) != nil || e.Type == "" {
			continue
		}
		events = append(events, e)
	}
	return events, nil
}

// cachedHint is the title and last prompt time DSH's list cache keeps for id.
// known is false when the cache has no title row for it.
func cachedHint(home, id string) (title string, last int64, known bool) {
	path := filepath.Join(home, "storages", "session_projcache", "sessions", id+".json")
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > maxOfflineCache {
		return "", 0, false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", 0, false
	}
	var doc struct {
		Record struct {
			Rows struct {
				Title *struct {
					Val *string `json:"val"`
				} `json:"title"`
				Meta *struct {
					Val struct {
						LastPromptAt float64 `json:"lastPromptAt"`
					} `json:"val"`
				} `json:"sessionListMetadata"`
			} `json:"rows"`
		} `json:"record"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return "", 0, false
	}
	rows := doc.Record.Rows
	if rows.Meta != nil {
		last = int64(rows.Meta.Val.LastPromptAt)
	}
	if rows.Title != nil {
		known = true
		if rows.Title.Val != nil {
			title, _ = clip(oneLine(strings.TrimSpace(*rows.Title.Val)), maxDetail)
		}
	}
	return title, last, known
}
