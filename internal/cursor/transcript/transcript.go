// Package transcript reads the text of an agent a conversation cites.
// Cursor keeps one JSONL per agent under ~/.cursor/projects:
//
//	<project>/agent-transcripts/<id>/<id>.jsonl
//	<project>/agent-transcripts/<parent>/subagents/<id>.jsonl
//
// The preview is the opening request and the latest text. Tool arguments
// stay on the machine: a card that showed them would copy commands off it.
package transcript

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/Miks221/tether-public/internal/cursor/db"
)

const (
	maxFile      = 64 << 20 // larger than this is not a transcript we will open
	maxRead      = 8 << 20  // read whole files up to here; bigger ones give a head and a tail
	edgeRead     = 512 << 10
	maxLineRunes = 4000 // markdown keeps its lines: a reply is read, not glanced at
	maxTail      = 8
)

// ErrBadID is an id that is not an agent id. It never reaches the disk.
var ErrBadID = errors.New("transcript: invalid id")

var agentID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// Line is one stretch of text the card shows. A user line is split as the
// thread splits a user message: the typed text, its context blocks and the
// replies to an agent's questions (db.SplitUserText).
type Line struct {
	Role    string      `json:"role"` // "user" or "assistant"
	Text    string      `json:"text"`
	Context string      `json:"context,omitempty"`
	Answers []db.Answer `json:"answers,omitempty"`
}

func (l Line) same(o Line) bool {
	return l.Role == o.Role && l.Text == o.Text && l.Context == o.Context && len(l.Answers) == len(o.Answers)
}

// Preview is what the card needs. Found is false when no file holds that id.
type Preview struct {
	Found bool   `json:"found"`
	Lines []Line `json:"lines,omitempty"`
	Cut   bool   `json:"cut,omitempty"` // some text was left out
	Gap   bool   `json:"gap,omitempty"` // lines between the first request and the latest ones were left out
}

// Read looks up id under root (the Cursor projects directory) and returns
// its text. A missing file is a preview with Found false, not an error.
func Read(ctx context.Context, root, id string) (Preview, error) {
	if !agentID.MatchString(id) {
		return Preview{}, ErrBadID
	}
	if err := ctx.Err(); err != nil {
		return Preview{}, err
	}
	path, err := find(root, id)
	if err != nil || path == "" {
		return Preview{}, err
	}
	return read(ctx, path)
}

// ReadFile reads the transcript in f, a file the caller found and opened
// itself (without following links). Anything but a regular file of at most
// the size limit is a preview with Found false. f stays open.
func ReadFile(ctx context.Context, f *os.File) (Preview, error) {
	if err := ctx.Err(); err != nil {
		return Preview{}, err
	}
	info, err := f.Stat()
	if err != nil {
		return Preview{}, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxFile {
		return Preview{}, nil
	}
	return readOpen(ctx, f, info)
}

// find returns the transcript file for id, or "" when there is none. A match
// that resolves outside root (a link planted in the tree) is not a match.
func find(root, id string) (string, error) {
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	patterns := []string{
		filepath.Join(rootAbs, "*", "agent-transcripts", id, id+".jsonl"),
		filepath.Join(rootAbs, "*", "agent-transcripts", "*", "subagents", id+".jsonl"),
	}
	for _, pattern := range patterns {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			return "", err
		}
		for _, match := range matches {
			if resolved, ok := inside(rootAbs, match); ok {
				return resolved, nil
			}
		}
	}
	return "", nil
}

// inside reports the resolved path when it is a regular file inside root.
func inside(root, path string) (string, bool) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", false
	}
	rootResolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		rootResolved = root
	}
	rel, err := filepath.Rel(rootResolved, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	info, err := os.Lstat(resolved)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxFile {
		return "", false
	}
	return resolved, true
}

func read(ctx context.Context, path string) (Preview, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Preview{}, nil
		}
		return Preview{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return Preview{}, err
	}
	return readOpen(ctx, f, info)
}

func readOpen(ctx context.Context, f *os.File, info os.FileInfo) (Preview, error) {
	var chunks [][]byte
	cut := false
	if info.Size() <= maxRead {
		buf, err := io.ReadAll(io.LimitReader(f, maxRead+1))
		if err != nil {
			return Preview{}, err
		}
		chunks = [][]byte{buf}
	} else {
		cut = true
		head := make([]byte, edgeRead)
		n, err := io.ReadFull(f, head)
		if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
			return Preview{}, err
		}
		head = head[:n]
		tail := make([]byte, edgeRead)
		if _, err := f.Seek(info.Size()-int64(len(tail)), io.SeekStart); err != nil {
			return Preview{}, err
		}
		n, err = io.ReadFull(f, tail)
		if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
			return Preview{}, err
		}
		tail = tail[:n]
		if i := bytes.IndexByte(tail, '\n'); i >= 0 {
			tail = tail[i+1:]
		} else {
			tail = nil
		}
		chunks = [][]byte{head, tail}
	}
	if err := ctx.Err(); err != nil {
		return Preview{}, err
	}
	lines, shortened, dropped := collect(chunks)
	gap := (cut || dropped) && len(lines) > 1
	return Preview{Found: true, Lines: lines, Cut: cut || shortened || dropped, Gap: gap}, nil
}

// collect keeps the first thing asked and the latest text. A line that is
// only a tool call contributes nothing: its arguments are not text.
// shortened is set when a line was cut short, dropped when lines between
// the first request and the latest ones were left out.
func collect(chunks [][]byte) (lines []Line, shortened, dropped bool) {
	var first *Line
	var tail []Line
	var seen int
	for _, chunk := range chunks {
		sc := bufio.NewScanner(bytes.NewReader(chunk))
		sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
		for sc.Scan() {
			line, short, ok := lineText(sc.Bytes())
			if !ok {
				continue
			}
			shortened = shortened || short
			seen++
			if first == nil && line.Role == "user" {
				copy := line
				first = &copy
			}
			tail = append(tail, line)
			if len(tail) > maxTail {
				tail = tail[1:]
			}
		}
	}
	if first != nil && (len(tail) == 0 || !tail[0].same(*first)) {
		tail = append([]Line{*first}, tail...)
	}
	return tail, shortened, seen > len(tail)
}

func lineText(raw []byte) (line Line, shortened, ok bool) {
	var row struct {
		Role    string `json:"role"`
		Message struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal(raw, &row); err != nil {
		return Line{}, false, false
	}
	if row.Role != "user" && row.Role != "assistant" {
		return Line{}, false, false
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if len(row.Message.Content) == 0 || json.Unmarshal(row.Message.Content, &parts) != nil {
		return Line{}, false, false
	}
	var b strings.Builder
	for _, part := range parts {
		if part.Type != "text" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(part.Text)
	}
	line = Line{Role: row.Role, Text: b.String()}
	if line.Role == "user" {
		line.Text, line.Context, line.Answers = db.SplitUserText(line.Text)
	}
	line.Text = blankRun.ReplaceAllString(strings.TrimSpace(line.Text), "\n\n")
	if line.Text == "" && line.Context == "" && len(line.Answers) == 0 {
		return Line{}, false, false
	}
	if utf8.RuneCountInString(line.Text) > maxLineRunes {
		line.Text = string([]rune(line.Text)[:maxLineRunes]) + "…"
		shortened = true
	}
	return line, shortened, true
}

var blankRun = regexp.MustCompile(`\n{3,}`)
