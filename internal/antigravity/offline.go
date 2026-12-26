package antigravity

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/db"

	_ "modernc.org/sqlite"
)

const summariesDB = "conversation_summaries.db"

func offlineDSN(path string) string {
	return db.FileURI(path) + "?mode=ro"
}

// conversationDSN opens one conversations/<id>.db. Those files are WAL and
// have no -shm while the app is closed: mode=ro then tries to create the
// -shm and fails. immutable=1 reads the file as stored, creates no sidecar
// and takes no lock, so it is also safe while the app has the file open.
// The summaries database keeps mode=ro; it already has a -shm.
func conversationDSN(path string) string {
	return db.FileURI(path) + "?mode=ro&immutable=1"
}

func OfflineList(dataDir string) ([]db.Conversation, error) {
	path := filepath.Join(dataDir, summariesDB)
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, nil
	}
	if !fi.Mode().IsRegular() {
		return nil, nil
	}
	sqlDB, err := sql.Open("sqlite", offlineDSN(path))
	if err != nil {
		return nil, nil
	}
	defer sqlDB.Close()
	sqlDB.SetMaxOpenConns(1)
	rows, err := sqlDB.Query(`SELECT conversation_id, title, last_modified_time, workspace_uris, parent_conversation_id, nesting_depth FROM conversation_summaries`)
	if err != nil {
		return nil, nil
	}
	defer rows.Close()
	var out []db.Conversation
	for rows.Next() {
		var id, title, parent string
		var last any
		var uris []byte
		var depth int
		if err := rows.Scan(&id, &title, &last, &uris, &parent, &depth); err != nil {
			continue
		}
		if parent != "" || depth != 0 || !ValidID(id) {
			continue
		}
		item := db.Conversation{
			ID:        id,
			Title:     oneLine(title),
			UpdatedAt: parseLastMod(last),
			Workspace: firstWorkspace(uris),
			Status:    "completed",
			Offline:   true,
		}
		if item.Title == "" {
			item.Title = "Untitled"
		}
		out = append(out, item)
	}
	return out, nil
}

func parseLastMod(v any) int64 {
	switch t := v.(type) {
	case int64:
		return unixGuess(t).UnixMilli()
	case float64:
		return unixGuess(int64(t)).UnixMilli()
	case string:
		if t == "" {
			return 0
		}
		if n, err := json.Number(t).Int64(); err == nil {
			return unixGuess(n).UnixMilli()
		}
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
			if parsed, err := time.Parse(layout, t); err == nil {
				return parsed.UnixMilli()
			}
		}
	case time.Time:
		return t.UnixMilli()
	case []byte:
		return parseLastMod(string(t))
	}
	return 0
}

func firstWorkspace(raw []byte) string {
	s := strings.TrimSpace(string(raw))
	if s == "" {
		return ""
	}
	var uris []string
	if json.Unmarshal([]byte(s), &uris) == nil {
		for _, u := range uris {
			if p := PathFromURI(u); p != "" {
				return p
			}
		}
		return ""
	}
	return PathFromURI(s)
}

// OfflineSteps reads one conversation from conversations/<id>.db. steps[0] is
// sqlite idx rowBase, and later entries follow in idx order, with a zero Step
// where an idx is missing, so Rows' rowids are idx+1 after adding rowBase.
// A missing file, a path that leaves the conversations directory, or a
// database that cannot be read returns an error and no steps.
func OfflineSteps(dataDir, id string) ([]Step, int, error) {
	path, err := conversationPath(dataDir, id)
	if err != nil {
		return nil, 0, err
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, 0, err
	}
	if !fi.Mode().IsRegular() {
		return nil, 0, fmt.Errorf("antigravity conversation is not a file")
	}
	sqlDB, err := sql.Open("sqlite", conversationDSN(path))
	if err != nil {
		return nil, 0, err
	}
	defer sqlDB.Close()
	sqlDB.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = sqlDB.ExecContext(ctx, "PRAGMA query_only = ON")
	rows, err := sqlDB.QueryContext(ctx, `SELECT idx, step_type, status, metadata, step_payload, step_format FROM steps ORDER BY idx DESC LIMIT ?`, maxOfflineSteps)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	type rec struct {
		idx int
		st  Step
	}
	var rev []rec
	for rows.Next() {
		var idx, stepType, status int64
		var meta, payload []byte
		var format sql.NullInt64
		if err := rows.Scan(&idx, &stepType, &status, &meta, &payload, &format); err != nil {
			return nil, 0, err
		}
		if idx < 0 || idx > 1<<30 {
			continue
		}
		fmtN := -1
		if format.Valid {
			fmtN = int(format.Int64)
		}
		rev = append(rev, rec{idx: int(idx), st: decodeStep(int(stepType), int(status), fmtN, meta, payload)})
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if len(rev) == 0 {
		return []Step{}, 0, nil
	}
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	for len(rev) > 1 && rev[len(rev)-1].idx-rev[0].idx+1 > maxOfflineSteps {
		rev = rev[1:]
	}
	base := rev[0].idx
	span := rev[len(rev)-1].idx - base + 1
	if span < 1 || span > maxOfflineSteps {
		return nil, 0, fmt.Errorf("antigravity conversation steps are not a dense index")
	}
	out := make([]Step, span)
	for _, r := range rev {
		out[r.idx-base] = r.st
	}
	return out, base, nil
}

func conversationPath(dataDir, id string) (string, error) {
	if !ValidID(id) {
		return "", fmt.Errorf("antigravity conversation id")
	}
	dir := filepath.Join(dataDir, "conversations")
	path := filepath.Join(dir, id+".db")
	if filepath.Base(path) != id+".db" {
		return "", fmt.Errorf("antigravity conversation id")
	}
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(path))
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("antigravity conversation id")
	}
	return path, nil
}
