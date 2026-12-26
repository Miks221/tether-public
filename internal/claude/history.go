package claude

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/db"
)

var idPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func ValidID(id string) bool { return idPattern.MatchString(id) }

type Record struct {
	db.Conversation
	Model string
	Page  db.Page
}

type historyFile struct {
	name    string
	id      string
	updated int64
}

func (client Client) files(ctx context.Context, id string) (*os.Root, []historyFile, error) {
	if !filepath.IsAbs(client.Home) {
		return nil, nil, os.ErrNotExist
	}
	root, err := os.OpenRoot(client.Home)
	if err != nil {
		return nil, nil, err
	}
	var files []historyFile
	projects, err := root.Lstat("projects")
	if err != nil || !projects.IsDir() {
		root.Close()
		return nil, nil, os.ErrNotExist
	}
	dirs, err := fs.ReadDir(root.FS(), "projects")
	if err != nil {
		root.Close()
		return nil, nil, err
	}
	for _, dir := range dirs {
		if ctx.Err() != nil {
			root.Close()
			return nil, nil, ctx.Err()
		}
		if !dir.IsDir() {
			continue
		}
		folder := filepath.Join("projects", dir.Name())
		add := func(key string) {
			path := filepath.Join(folder, key+".jsonl")
			info, err := root.Lstat(path)
			if err == nil && info.Mode().IsRegular() {
				files = append(files, historyFile{path, key, info.ModTime().UnixMilli()})
			}
		}
		if id != "" {
			add(id)
			continue
		}
		entries, _ := fs.ReadDir(root.FS(), filepath.ToSlash(folder))
		for _, entry := range entries {
			key, ok := strings.CutSuffix(entry.Name(), ".jsonl")
			if ok && ValidID(key) && entry.Type().IsRegular() {
				add(key)
			}
		}
	}
	slices.SortStableFunc(files, func(left, right historyFile) int { return cmp.Compare(right.updated, left.updated) })
	return root, files, nil
}

func (client Client) List(ctx context.Context, limit int, workspace string) ([]db.Conversation, error) {
	root, files, err := client.files(ctx, "")
	out := []db.Conversation{}
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if limit <= 0 {
		limit = db.DefaultLimit
	}
	for _, file := range files {
		if len(out) >= min(limit, db.MaxLimit) {
			break
		}
		rec, err := file.read(ctx, root, nil)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err == nil && (workspace == "" || rec.Workspace == workspace) {
			out = append(out, rec.Conversation)
		}
	}
	return out, nil
}

func (client Client) Read(ctx context.Context, id string, opt db.ReadOptions) (Record, error) {
	if !ValidID(id) {
		return Record{}, os.ErrInvalid
	}
	root, files, err := client.files(ctx, id)
	if err != nil {
		return Record{}, err
	}
	defer root.Close()
	if len(files) != 1 {
		return Record{}, os.ErrNotExist
	}
	return files[0].read(ctx, root, &opt)
}

type historyRow struct {
	Type             string
	SessionID        string
	Cwd              string
	UUID             string
	Timestamp        time.Time
	IsSidechain      bool
	IsMeta           bool
	IsCompactSummary bool
	CustomTitle      string
	Message          struct {
		Role    string
		Content json.RawMessage
		Model   string
	}
}

func (row historyRow) visible() (string, string) {
	if row.IsMeta || row.IsSidechain || row.IsCompactSummary || row.Message.Role != row.Type || (row.Type != "user" && row.Type != "assistant") {
		return "", ""
	}
	var plain string
	if json.Unmarshal(row.Message.Content, &plain) == nil {
		return plain, ""
	}
	var blocks []struct{ Type, Text, Name string }
	if json.Unmarshal(row.Message.Content, &blocks) != nil {
		return "", ""
	}
	var texts []string
	var tool string
	for _, block := range blocks {
		if block.Type == "text" {
			texts = append(texts, block.Text)
		}
		if block.Type == "tool_use" && row.Type == "assistant" && len(block.Name) <= 128 {
			tool = block.Name
		}
	}
	return strings.Join(texts, "\n"), tool
}

func (file historyFile) read(ctx context.Context, root *os.Root, opt *db.ReadOptions) (Record, error) {
	before, err := root.Lstat(file.name)
	if err != nil || !before.Mode().IsRegular() {
		return Record{}, os.ErrNotExist
	}
	opened, err := root.Open(file.name)
	if err != nil {
		return Record{}, err
	}
	defer opened.Close()
	info, err := opened.Stat()
	if err != nil || !os.SameFile(info, before) {
		return Record{}, os.ErrInvalid
	}
	rec := Record{Conversation: db.Conversation{ID: file.id, UpdatedAt: file.updated}, Page: db.Page{Bubbles: []db.Bubble{}}}
	var limit int
	if opt != nil {
		limit = min(opt.Limit, db.MaxLimit)
		if limit <= 0 {
			limit = db.DefaultLimit
		}
		rec.Page.NextAfterRowID = opt.AfterRowID

	}
	reader := bufio.NewReaderSize(opened, 64<<10)
	var line []byte
	var offset int64
	for {
		if err := ctx.Err(); err != nil {
			return Record{}, err
		}
		chunk, more, err := reader.ReadLine()
		if err == io.EOF {
			break
		}
		if err != nil {
			return Record{}, err
		}
		if len(line) <= 4<<20 {
			line = append(line, chunk...)
		}
		if more {
			continue
		}
		offset++
		data := line
		line = line[:0]
		if len(data) > 4<<20 || !bytes.Contains(data, []byte(`"message"`)) && !bytes.Contains(data, []byte(`"customTitle"`)) {
			continue
		}
		var row historyRow
		if json.Unmarshal(data, &row) != nil || row.SessionID != file.id || row.IsSidechain {
			continue
		}
		if row.Type == "custom-title" && row.CustomTitle != "" {
			rec.Title = short(row.CustomTitle, 120)
			continue
		}
		text, tool := row.visible()
		if text == "" && tool == "" {
			continue
		}
		if rec.Workspace == "" {
			if row.Type != "user" || row.Cwd == "" {
				continue
			}
			rec.Workspace = row.Cwd
			if rec.Title == "" {
				first, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
				rec.Title = short(strings.TrimSpace(first), 120)
			}
		}
		if row.Type == "assistant" && row.Message.Model != "" && row.Message.Model != "<synthetic>" {
			rec.Model = row.Message.Model
		}
		rec.LastRowID = offset
		if opt == nil {
			const tailBytes = 64 << 10
			tail := make([]byte, min(info.Size(), int64(tailBytes)))
			if _, err := opened.ReadAt(tail, max(0, info.Size()-tailBytes)); err == nil {
				for _, entry := range bytes.Split(tail, []byte{'\n'}) {
					if !bytes.Contains(entry, []byte(`"customTitle"`)) {
						continue
					}
					var latest historyRow
					if json.Unmarshal(entry, &latest) == nil && latest.Type == "custom-title" && !latest.IsSidechain && latest.SessionID == file.id && latest.CustomTitle != "" {
						rec.Title = short(latest.CustomTitle, 120)
					}
				}
			}
			break
		}
		if offset <= opt.AfterRowID || opt.BeforeRowID > 0 && offset >= opt.BeforeRowID {
			continue
		}
		if opt.AfterRowID > 0 && len(rec.Page.Bubbles) >= limit {
			continue
		}
		bubble := db.Bubble{ID: strconv.FormatInt(offset, 10), RowID: offset, Role: row.Type, Text: short(text, 32<<10)}
		bubble.Truncated = len(text) > len(bubble.Text)
		if !row.Timestamp.IsZero() {
			bubble.CreatedAt = row.Timestamp.UnixMilli()
		}
		if tool != "" && text == "" {
			bubble.Role = "tool"
			bubble.Tool = &db.ToolCall{Name: tool}
		}
		rec.Page.Bubbles = append(rec.Page.Bubbles, bubble)
		if len(rec.Page.Bubbles) > limit {
			rec.Page.Bubbles = rec.Page.Bubbles[1:]
		}
	}
	if rec.Workspace == "" {
		return Record{}, os.ErrNotExist
	}
	if count := len(rec.Page.Bubbles); count > 0 {
		if opt.AfterRowID == 0 {
			rec.Page.NextBeforeRowID = rec.Page.Bubbles[0].RowID
		}
		if opt.BeforeRowID == 0 {
			rec.Page.NextAfterRowID = rec.Page.Bubbles[count-1].RowID
		}
	}
	return rec, nil
}

func short(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	return strings.ToValidUTF8(text[:limit], "")
}
