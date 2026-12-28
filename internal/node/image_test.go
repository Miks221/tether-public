package node

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/cursor/moltendb/moltentest"
	"github.com/Miks221/tether-public/internal/protocol"
)

var pngHead = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")

func codexPreviewHome(t *testing.T, text string) string {
	t.Helper()
	home := codexTestHome(t)
	pool, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(home, "state_5.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec("ALTER TABLE threads ADD COLUMN attached_thread_parent_id TEXT"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec("UPDATE threads SET name = 'Main', updated_at_ms = ? WHERE id = ?", time.Now().Add(-48*time.Hour).UnixMilli(), codexIdle); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec("UPDATE threads SET attached_thread_parent_id = ?, name = 'Side' WHERE id = ?", codexIdle, codexBusy); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(text)
	if err != nil {
		t.Fatal(err)
	}
	user := codexEvent("item_completed", `,"completed_at_ms":1,"item":{"type":"UserMessage","id":"u","content":[{"type":"text","text":`+string(encoded)+`}]}`)
	reply := codexEvent("item_completed", `,"completed_at_ms":2,"item":{"type":"AgentMessage","id":"a","content":[{"type":"Text","text":`+string(encoded)+`}]}`)
	if err := os.WriteFile(filepath.Join(home, "sessions", "busy.jsonl"), []byte(user+"\n"+reply+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return home
}

func TestConversationPreview(t *testing.T) {
	home := codexPreviewHome(t, "[prototype](demo%20page.html) [fake](bad.html) ![shot](shot.png) [outside](../elsewhere.html) [alias](alias.html)")
	server := newCodexNode(t, home)
	body := "<!doctype html><title>demo</title>"
	for file, data := range map[string]string{"demo page.html": body, "bad.html": "not a page", "shot.png": string(pngHead), "missing.html": body} {
		if err := os.WriteFile(filepath.Join(home, file), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(home, "demo page.html"), filepath.Join(home, "alias.html")); err != nil {
		t.Log("symlink unavailable on this platform")
	}
	const action = "conversation.preview"
	request := previewRequest{Host: hostCodex, ID: codexBusy, RowID: 2, Path: "demo%20page.html", Offset: 3, Length: 7}
	run := func(caller Caller, args previewRequest, name string) (any, error) {
		t.Helper()
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		return server.Do(context.Background(), caller, name, raw)
	}
	got, err := run(Caller{}, request, action)
	if err != nil || got.(imageAnswer).Mime != "text/html" || string(got.(imageAnswer).Data) != body[3:10] {
		t.Fatalf("read HTML: %v %v", got, err)
	}
	for _, path := range []string{"missing.html", "bad.html", "../elsewhere.html", "alias.html", "shot.png"} {
		other := request
		other.Path = path
		if _, err := run(Caller{}, other, action); err == nil {
			t.Errorf("accepted %q", path)
		}
	}
	for _, row := range []int64{0, 1, 3} {
		other := request
		other.RowID = row
		if _, err := run(Caller{}, other, action); err == nil {
			t.Errorf("accepted row %d", row)
		}
	}
	if !capability.Known(capability.ConversationPreview) || capability.DefaultSet()[capability.ConversationPreview] {
		t.Fatal("HTML must be a separate grant")
	}
	for _, caller := range []Caller{{Remote: true, Share: "guest"}, {Remote: true, Device: "unknown"}} {
		if _, err := run(caller, request, action); !isCode(err, protocol.CodeUnauthorized) {
			t.Errorf("missing read permission: %v", err)
		}
	}
	request.Path = "shot.png"
	if _, err := run(Caller{}, request, "conversation.image"); err != nil {
		t.Fatal(err)
	}
	if _, err := run(Caller{Remote: true, Device: "unknown"}, request, "conversation.image"); !isCode(err, protocol.CodeUnauthorized) {
		t.Fatal("image without Codex read")
	}
	request.Host = "other"
	if _, err := run(Caller{}, request, "conversation.image"); err == nil {
		t.Fatal("wrong host")
	}
	list, err := doCodex(t, server, "codex.conversations.list", map[string]int{"limit": 1})
	var rows []db.Conversation
	if err != nil || json.Unmarshal(list, &rows) != nil || len(rows) != 1 || rows[0].Parent == nil || rows[0].Parent.ID != codexIdle || rows[0].Parent.Title != "Main" {
		t.Fatalf("parent outside list: %s %v", list, err)
	}
	request.Host, request.ID, request.Path = hostCursor, "prototype", filepath.ToSlash(filepath.Join(home, "demo%20page.html"))
	server.SetHistory(&fakeHistory{page: db.Page{Bubbles: []db.Bubble{{RowID: 2, Role: "assistant", Text: "[demo](<" + request.Path + ">)"}}}})
	server.mu.Lock()
	server.workspaces = map[string]string{"prototype": home}
	server.mu.Unlock()
	got, err = run(Caller{}, request, action)
	if err != nil || string(got.(imageAnswer).Data) != body[3:10] {
		t.Fatalf("Cursor preview: %v %v", got, err)
	}
}

func imageArgs(id string, rowid int64, path string, offset int64, length int) string {
	b, _ := json.Marshal(map[string]any{"id": id, "rowid": rowid, "path": path, "offset": offset, "length": length})
	return string(b)
}

func TestConversationImageServesOnlyWhatTheMessageShows(t *testing.T) {
	dir := t.TempDir()
	shot := filepath.Join(dir, "shot.png")
	body := append(append([]byte{}, pngHead...), bytes.Repeat([]byte{7}, 700<<10)...)
	if err := os.WriteFile(shot, body, 0o600); err != nil {
		t.Fatal(err)
	}
	fake := filepath.Join(dir, "fake.png")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\necho not a picture\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(dir, "id_ed25519")
	if err := os.WriteFile(secret, pngHead, 0o600); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(dir, "other.png")
	if err := os.WriteFile(other, pngHead, 0o600); err != nil {
		t.Fatal(err)
	}
	n, logs := newTestNode(t)
	text := fmt.Sprintf("看这张\n![设置页](%s)\n还有 ![假](%s) 和 ![钥](%s)\n路径只是提到 %s", shot, fake, secret, other)
	h := &fakeHistory{page: db.Page{Bubbles: []db.Bubble{
		{ID: "b1", RowID: 41, Role: "assistant", Text: text},
		{ID: "b2", RowID: 43, Role: "user", Text: fmt.Sprintf("![mine](%s)", shot)},
	}}}
	n.SetHistory(h)

	got, err := call(t, n, "conversation.image", imageArgs("c1", 41, shot, 0, 0))
	if err != nil {
		t.Fatal(err)
	}
	meta := got.(imageAnswer)
	if meta.Size != int64(len(body)) || meta.Mime != "image/png" || len(meta.Data) != 0 || meta.MTime == 0 {
		t.Fatalf("meta: %+v", meta)
	}
	if h.gotID != "c1" || h.gotRead.AfterRowID != 40 || h.gotRead.Limit != 1 {
		t.Fatalf("read the message itself: %q %+v", h.gotID, h.gotRead)
	}
	var whole []byte
	for off := int64(0); off < meta.Size; {
		got, err := call(t, n, "conversation.image", imageArgs("c1", 41, shot, off, imageMaxChunk))
		if err != nil {
			t.Fatal(err)
		}
		c := got.(imageAnswer)
		if c.Offset != off || len(c.Data) == 0 || len(c.Data) > imageMaxChunk {
			t.Fatalf("chunk at %d: offset %d, %d bytes", off, c.Offset, len(c.Data))
		}
		whole = append(whole, c.Data...)
		off += int64(len(c.Data))
	}
	if !bytes.Equal(whole, body) {
		t.Fatalf("chunks put together: %d bytes, want %d", len(whole), len(body))
	}

	refuse := []struct {
		name, args, code string
	}{
		{"a path the message only mentions", imageArgs("c1", 41, other, 0, 0), protocol.CodeBadRequest},
		{"another message", imageArgs("c1", 42, shot, 0, 0), protocol.CodeBadRequest},
		{"a picture the person cited", imageArgs("c1", 43, shot, 0, 0), protocol.CodeBadRequest},
		{"not a picture inside", imageArgs("c1", 41, fake, 0, 0), protocol.CodeUnavailable},
		{"not a picture by name", imageArgs("c1", 41, secret, 0, 0), protocol.CodeUnavailable},
		{"a chunk too large", imageArgs("c1", 41, shot, 0, imageMaxChunk+1), protocol.CodeBadRequest},
		{"no rowid", imageArgs("c1", 0, shot, 0, 0), protocol.CodeBadRequest},
	}
	for _, r := range refuse {
		if _, err := call(t, n, "conversation.image", r.args); code(err) != r.code {
			t.Errorf("%s: %v, want %s", r.name, err, r.code)
		}
	}
	if strings.Contains(logs.String(), dir) {
		t.Fatalf("the log names a path: %s", logs.String())
	}
}

// A Molten conversation's rowids are its session's: the picture is found in
// the line conversation.read showed it in, not in the old library. A reply
// a tool call splits is two lines, each serving only what it shows.
func TestConversationImageMolten(t *testing.T) {
	dir := t.TempDir()
	shot := filepath.Join(dir, "first.png")
	body := append(append([]byte{}, pngHead...), bytes.Repeat([]byte{3}, 600<<10)...)
	if err := os.WriteFile(shot, body, 0o600); err != nil {
		t.Fatal(err)
	}
	second := filepath.Join(dir, "second.png")
	if err := os.WriteFile(second, pngHead, 0o600); err != nil {
		t.Fatal(err)
	}
	mine := filepath.Join(dir, "mine.png")
	if err := os.WriteFile(mine, pngHead, 0o600); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(dir, "other.png")
	if err := os.WriteFile(other, pngHead, 0o600); err != nil {
		t.Fatal(err)
	}
	notes := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(notes, pngHead, 0o600); err != nil {
		t.Fatal(err)
	}
	fake := filepath.Join(dir, "fake.jpg")
	if err := os.WriteFile(fake, pngHead, 0o600); err != nil {
		t.Fatal(err)
	}
	f := moltenFix(t)
	f.write(moltentest.Session{ID: "pic1", Title: "Pictures", CreatedAt: 100, Turns: []moltentest.Turn{{
		User: moltentest.User(fmt.Sprintf("这张 ![mine](%s)", mine)),
		Steps: []moltentest.Step{
			moltentest.Say(fmt.Sprintf("新方案\n![x](%s)\n还有 ![n](%s) 和 ![f](%s)，只是提到 %s", shot, notes, fake, other)),
			moltentest.ShellCall("look", "ls", "ok"),
			moltentest.Say(fmt.Sprintf("再看 ![y](%s)", second)),
		},
	}}})
	p := readPage(t, f.n, "pic1")
	if p.Source != "molten" {
		t.Fatalf("read source %q", p.Source)
	}
	row := func(role, has string) int64 {
		for _, b := range p.Bubbles {
			if b.Role == role && strings.Contains(b.Text, has) {
				return b.RowID
			}
		}
		t.Fatalf("no %s line with %q: %+v", role, has, p.Bubbles)
		return 0
	}
	first, later, user := row("assistant", shot), row("assistant", second), row("user", mine)
	if first == later {
		t.Fatalf("the split reply is one line: %d", first)
	}

	got, err := call(t, f.n, "conversation.image", imageArgs("pic1", first, shot, 0, 0))
	if err != nil {
		t.Fatal(err)
	}
	meta := got.(imageAnswer)
	if meta.Size != int64(len(body)) || meta.Mime != "image/png" || len(meta.Data) != 0 {
		t.Fatalf("meta: %+v", meta)
	}
	var whole []byte
	for off := int64(0); off < meta.Size; {
		got, err := call(t, f.n, "conversation.image", imageArgs("pic1", first, shot, off, imageMaxChunk))
		if err != nil {
			t.Fatal(err)
		}
		c := got.(imageAnswer)
		if c.Offset != off || len(c.Data) == 0 {
			t.Fatalf("chunk at %d: %+v", off, c.Offset)
		}
		whole = append(whole, c.Data...)
		off += int64(len(c.Data))
	}
	if !bytes.Equal(whole, body) {
		t.Fatalf("chunks put together: %d bytes, want %d", len(whole), len(body))
	}
	if got, err := call(t, f.n, "conversation.image", imageArgs("pic1", later, second, 0, 64)); err != nil || !bytes.Equal(got.(imageAnswer).Data, pngHead) {
		t.Fatalf("the line after the tool call: %v", err)
	}
	if f.hist.gotID != "" {
		t.Fatalf("the old library was asked for %q", f.hist.gotID)
	}

	refuse := []struct {
		name, args, code string
	}{
		{"a path the message only mentions", imageArgs("pic1", first, other, 0, 0), protocol.CodeBadRequest},
		{"another line's picture", imageArgs("pic1", first, second, 0, 0), protocol.CodeBadRequest},
		{"a picture the person cited", imageArgs("pic1", user, mine, 0, 0), protocol.CodeBadRequest},
		{"no such line", imageArgs("pic1", later+500, second, 0, 0), protocol.CodeBadRequest},
		{"not a picture by name", imageArgs("pic1", first, notes, 0, 0), protocol.CodeUnavailable},
		{"not that picture inside", imageArgs("pic1", first, fake, 0, 0), protocol.CodeUnavailable},
	}
	for _, r := range refuse {
		if _, err := call(t, f.n, "conversation.image", r.args); code(err) != r.code {
			t.Errorf("%s: %v, want %s", r.name, err, r.code)
		}
	}
}

func TestConversationImageRelativeAndFileURL(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "docs"), 0o700); err != nil {
		t.Fatal(err)
	}
	shot := filepath.Join(dir, "docs", "a.png")
	if err := os.WriteFile(shot, pngHead, 0o600); err != nil {
		t.Fatal(err)
	}
	n, _ := newTestNode(t)
	n.SetHistory(&fakeHistory{page: db.Page{Bubbles: []db.Bubble{{ID: "a5", RowID: 5, Role: "assistant", Text: "![](docs/a.png) ![u](file://" + filepath.ToSlash(shot) + ")"}}}})
	if _, err := call(t, n, "conversation.image", imageArgs("c2", 5, "docs/a.png", 0, 0)); code(err) != protocol.CodeUnavailable {
		t.Fatalf("relative without a workspace: %v", err)
	}
	n.mu.Lock()
	if n.workspaces == nil {
		n.workspaces = map[string]string{}
	}
	n.workspaces["c2"] = dir
	n.mu.Unlock()
	for _, ref := range []string{"docs/a.png", "file://" + filepath.ToSlash(shot)} {
		got, err := call(t, n, "conversation.image", imageArgs("c2", 5, ref, 0, 64))
		if err != nil {
			t.Fatalf("%s: %v", ref, err)
		}
		if a := got.(imageAnswer); !bytes.Equal(a.Data, pngHead) {
			t.Fatalf("%s: %q", ref, a.Data)
		}
	}
}
