package moltendb_test

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/cursor/moltendb"
	mt "github.com/Miks221/tether-public/internal/cursor/moltendb/moltentest"
)

// qa is a session of n turns, each a question and an answer.
func qa(id string, n int) mt.Session {
	s := mt.Session{ID: id, Title: id, CreatedAt: 100}
	for i := range n {
		s.Turns = append(s.Turns, mt.Turn{User: mt.User(fmt.Sprintf("q%d", i)), Steps: []mt.Step{mt.Say(fmt.Sprintf("a%d", i))}})
	}
	return s
}

func read(t *testing.T, r *moltendb.Reader, id string, opt db.ReadOptions) moltendb.Page {
	t.Helper()
	page, err := r.Read(context.Background(), id, opt)
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func texts(page moltendb.Page) []string {
	var out []string
	for _, b := range page.Bubbles {
		switch b.Role {
		case "tool":
			out = append(out, "tool:"+b.Tool.Name+":"+b.Tool.Summary)
		case "notice":
			out = append(out, "notice:"+b.Text)
		default:
			out = append(out, b.Role+":"+b.Text)
		}
	}
	return out
}

func rowid(seq, line int64) int64 { return seq*1024 + 1 + line }

func mark(seq int64) int64 { return seq*1024 + 1023 }

func TestReadTurnsWindow(t *testing.T) {
	root := mt.NewRoot(t)
	mt.Write(t, root, qa("w", 10))
	r := newReader(t, root)

	page := read(t, r, "w", db.ReadOptions{Limit: 4})
	if got := strings.Join(texts(page), " "); got != "user:q8 assistant:a8 user:q9 assistant:a9" {
		t.Fatalf("latest: %s", got)
	}
	if page.Bubbles[0].RowID != rowid(8, 0) || page.Bubbles[3].RowID != rowid(9, 1) {
		t.Fatalf("rowids: %d %d", page.Bubbles[0].RowID, page.Bubbles[3].RowID)
	}
	if page.NextAfterRowID != rowid(9, 1) || page.NextBeforeRowID != rowid(8, 0) {
		t.Fatalf("cursors: after %d before %d", page.NextAfterRowID, page.NextBeforeRowID)
	}
	if page.Truncated || page.Partial {
		t.Fatalf("flags: %+v", page)
	}

	page = read(t, r, "w", db.ReadOptions{BeforeRowID: rowid(8, 0), Limit: 3})
	if got := strings.Join(texts(page), " "); got != "assistant:a6 user:q7 assistant:a7" {
		t.Fatalf("before: %s", got)
	}
	if page.NextBeforeRowID != rowid(6, 1) {
		t.Fatalf("before cursor: %d", page.NextBeforeRowID)
	}

	page = read(t, r, "w", db.ReadOptions{AfterRowID: rowid(9, 0), Limit: 10})
	if got := strings.Join(texts(page), " "); got != "assistant:a9" || page.NextAfterRowID != rowid(9, 1) {
		t.Fatalf("after: %s next %d", got, page.NextAfterRowID)
	}
	page = read(t, r, "w", db.ReadOptions{AfterRowID: rowid(9, 1)})
	if len(page.Bubbles) != 0 || page.NextAfterRowID != rowid(9, 1) {
		t.Fatalf("after the end: %+v", page)
	}
	page = read(t, r, "w", db.ReadOptions{AfterRowID: rowid(2, 1), Limit: 3})
	if got := strings.Join(texts(page), " "); got != "user:q3 assistant:a3 user:q4" || page.NextAfterRowID != rowid(4, 0) {
		t.Fatalf("after mid: %s next %d", got, page.NextAfterRowID)
	}

	// sequences need not start at 0 nor be contiguous
	gap := qa("gap", 3)
	gap.FirstSeq = 40
	mt.Write(t, root, gap)
	page = read(t, r, "gap", db.ReadOptions{})
	if len(page.Bubbles) != 6 || page.Bubbles[0].RowID != rowid(40, 0) || page.Bubbles[5].RowID != rowid(42, 1) {
		t.Fatalf("offset sequence: %v", texts(page))
	}

	if _, err := r.Read(context.Background(), "nope", db.ReadOptions{}); !errors.Is(err, moltendb.ErrNotFound) {
		t.Fatalf("missing session: %v", err)
	}
	for _, bad := range []string{"../w", "", "a/b", strings.Repeat("x", 65)} {
		if _, err := r.Read(context.Background(), bad, db.ReadOptions{}); !errors.Is(err, moltendb.ErrBadID) {
			t.Fatalf("id %q: %v", bad, err)
		}
	}
}

func TestReadRowIDsMonotonic(t *testing.T) {
	root := mt.NewRoot(t)
	s := mt.Session{ID: "m", Title: "m", CreatedAt: 1}
	for i := range 7 {
		switch i % 3 {
		case 0:
			s.Turns = append(s.Turns, mt.Turn{User: mt.User(fmt.Sprintf("q%d", i)), Steps: []mt.Step{
				mt.Say("looking"),
				mt.ReadCall(fmt.Sprintf("/f%d", i), "contents"),
				mt.Say("done"),
				mt.Think("hmm"),
				mt.Say(fmt.Sprintf("a%d", i)),
			}})
		case 1:
			s.Turns = append(s.Turns, mt.Turn{Shell: fmt.Sprintf("echo %d", i)})
		default:
			s.Turns = append(s.Turns, mt.Turn{User: mt.User(fmt.Sprintf("q%d", i))})
		}
	}
	mt.Write(t, root, s)
	r := newReader(t, root)
	all := read(t, r, "m", db.ReadOptions{Limit: 500})
	for i := 1; i < len(all.Bubbles); i++ {
		if all.Bubbles[i].RowID <= all.Bubbles[i-1].RowID {
			t.Fatalf("rowids not increasing at %d: %v", i, all.Bubbles)
		}
		if all.Bubbles[i].ID == all.Bubbles[i-1].ID {
			t.Fatalf("duplicate line id %q", all.Bubbles[i].ID)
		}
	}
	want := strings.Join(texts(all), "|")

	// paging back from the latest page
	var back []db.Bubble
	page := read(t, r, "m", db.ReadOptions{Limit: 3})
	for len(page.Bubbles) > 0 {
		back = append(append([]db.Bubble{}, page.Bubbles...), back...)
		page = read(t, r, "m", db.ReadOptions{BeforeRowID: page.NextBeforeRowID, Limit: 3})
	}
	if got := strings.Join(texts(moltendb.Page{Page: db.Page{Bubbles: back}}), "|"); got != want {
		t.Fatalf("paging back:\n got %s\nwant %s", got, want)
	}
	// polling forward from the first line
	fwd := []db.Bubble{all.Bubbles[0]}
	after := all.Bubbles[0].RowID
	for {
		page := read(t, r, "m", db.ReadOptions{AfterRowID: after, Limit: 2})
		if len(page.Bubbles) == 0 {
			break
		}
		fwd = append(fwd, page.Bubbles...)
		after = page.NextAfterRowID
	}
	if got := strings.Join(texts(moltendb.Page{Page: db.Page{Bubbles: fwd}}), "|"); got != want {
		t.Fatalf("polling forward:\n got %s\nwant %s", got, want)
	}
}

func TestReadOnlyTextAndToolSummary(t *testing.T) {
	root := mt.NewRoot(t)
	// a step of a kind the layout does not name
	var proto []byte
	proto = protowire.AppendTag(proto, 77, protowire.BytesType)
	proto = protowire.AppendString(proto, "SECRET-PROTO")
	s := mt.Session{ID: "x", Title: "x", CreatedAt: 1, Turns: []mt.Turn{
		{User: &mt.Msg{ID: "u1", Text: "<timestamp>Mon</timestamp>\n<user_query>do it</user_query>", At: mt.UserAt}, Steps: []mt.Step{
			mt.Think("SECRET-THOUGHT"),
			mt.Say("Let me look."),
			mt.ShellCall("run the tests", "go test ./...", "SECRET-OUTPUT"),
			mt.ShellCall("", "make build\nrm -rf SECRET-SECOND-LINE", "SECRET-OUTPUT2"),
			mt.ReadCall("/src/a.go", "SECRET-FILE"),
			mt.McpCall("lookup", "srv", `{"q":"SECRET-MCP-ARGS"}`),
			mt.Tool(999, "SECRET-UNKNOWN-RESULT", mt.Arg{Field: 1, Text: "SECRET-UNKNOWN-ARG"}),
			{Raw: proto},
			{Text: "inline reply", Inline: true},
			mt.Say("All good."),
		}},
		{Shell: "make build\nrm -rf SECRET-SECOND-LINE"},
	}}
	mt.Write(t, root, s)
	r := newReader(t, root)
	page := read(t, r, "x", db.ReadOptions{})
	want := []string{
		"user:do it",
		"assistant:Let me look.",
		"tool:Shell:run the tests",
		"tool:Shell:make build",
		"tool:Read:/src/a.go",
		"tool:CallMcpTool:lookup",
		"assistant:inline reply",
		"assistant:All good.",
		"tool:Shell:make build",
	}
	if got := texts(page); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("lines:\n got %q\nwant %q", got, want)
	}
	if page.Truncated {
		t.Fatal("unnamed kinds of steps and tools are not cuts")
	}
	if page.Bubbles[0].Context == "" {
		t.Fatal("the user line's context was not split off")
	}
	if page.Bubbles[0].ID != "u1" || page.Bubbles[1].ID == "u1" {
		t.Fatalf("line ids: %q %q", page.Bubbles[0].ID, page.Bubbles[1].ID)
	}
	if page.Bubbles[0].CreatedAt != mt.UserAt || page.Bubbles[1].CreatedAt != mt.AssistantAt || page.Bubbles[2].CreatedAt != mt.AssistantAt {
		t.Fatalf("times: %d %d %d", page.Bubbles[0].CreatedAt, page.Bubbles[1].CreatedAt, page.Bubbles[2].CreatedAt)
	}
	b, _ := json.Marshal(page)
	if strings.Contains(string(b), "SECRET") {
		t.Fatalf("reasoning, tool output, context or a block's insides leaked: %s", b)
	}
}

// TestSyntheticLayout reads a root laid out with made-up names and numbers:
// the reader holds none of Cursor's.
func TestSyntheticLayout(t *testing.T) {
	sp := mt.Synthetic()
	root := mt.NewRoot(t)
	s := mt.Native("syn")
	s.Turns[0].Steps = append(s.Turns[0].Steps, mt.Tool(9, "SECRET-OUT", mt.Arg{Field: 4, Text: "fallback"}, mt.Arg{Field: 2, Text: "first choice"}))
	mt.WriteSpec(t, root, sp, s)
	r, err := moltendb.New(root, sp.Layout, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	page := read(t, r, "syn", db.ReadOptions{})
	if got := strings.Join(texts(page), "|"); got != "user:hello there|assistant:hi, what next?|tool:sh-tool:first choice|tool:sh:ls -la" || page.Truncated {
		t.Fatalf("lines: %s truncated %v", got, page.Truncated)
	}
	cs := list(t, r, moltendb.ListOptions{})
	if len(cs) != 1 || cs[0].Title != "Native syn" || cs[0].UpdatedAt != 2000 || cs[0].LastRowID != 2*1024 || cs[0].Unread == nil || !*cs[0].Unread {
		t.Fatalf("list: %+v", cs)
	}
	// the same root read as Cursor 3.32.25 lays it out: no such records or tables
	cur := newReader(t, root)
	if ss := scan(t, cur); len(ss) != 0 {
		t.Fatalf("scanned another layout's records: %v", ids(ss))
	}
	if _, err := cur.Read(context.Background(), "syn", db.ReadOptions{}); !errors.Is(err, moltendb.ErrUndecodable) {
		t.Fatalf("read another layout's store: %v", err)
	}
}

func TestManifestVersion(t *testing.T) {
	root := mt.NewRoot(t)
	mt.Write(t, root, qa("ok", 2))
	other := qa("other", 2)
	other.Manifest = map[string]any{"manifestVersion": 3}
	mt.Write(t, root, other)
	junk := qa("junk", 1)
	junk.Manifest = map[string]any{"listHeads": "nine"}
	mt.Write(t, root, junk)
	none := qa("none", 1)
	none.NoManifest = true
	mt.Write(t, root, none)
	r := newReader(t, root)
	rows := map[string]int64{}
	for _, c := range list(t, r, moltendb.ListOptions{}) {
		rows[c.ID] = c.LastRowID
	}
	if rows["ok"] != 2*1024 || rows["other"] != 0 || rows["junk"] != 0 || rows["none"] != 0 {
		t.Fatalf("last rowids: %v", rows)
	}
	if _, err := r.Read(context.Background(), "other", db.ReadOptions{}); !errors.Is(err, moltendb.ErrUndecodable) {
		t.Fatalf("read a store of another manifest version: %v", err)
	}
	if got := texts(read(t, r, "none", db.ReadOptions{})); strings.Join(got, "|") != "user:q0|assistant:a0" {
		t.Fatalf("no manifest: %v", got)
	}
}

func TestReadBudget(t *testing.T) {
	root := mt.NewRoot(t)
	mt.Write(t, root, mt.OverBudget("b", 5, 1000))
	r := newReader(t, root)
	moltendb.SetBudget(r, 2600) // two turns of about 1.2 KB
	page := read(t, r, "b", db.ReadOptions{})
	if !page.Truncated {
		t.Fatal("not marked truncated")
	}
	got := texts(page)
	if len(got) != 4 || got[0] != "user:q3" || got[2] != "user:q4" {
		t.Fatalf("lines: %v", got)
	}
	if page.NextBeforeRowID != rowid(3, 0) || page.NextAfterRowID != rowid(4, 1) {
		t.Fatalf("cursors: %d %d", page.NextBeforeRowID, page.NextAfterRowID)
	}
	page = read(t, r, "b", db.ReadOptions{BeforeRowID: page.NextBeforeRowID})
	if got := texts(page); len(got) != 4 || got[0] != "user:q1" || !page.Truncated {
		t.Fatalf("paging back: %v", got)
	}
	page = read(t, r, "b", db.ReadOptions{AfterRowID: rowid(0, 1)})
	if got := texts(page); len(got) != 4 || got[0] != "user:q1" || got[2] != "user:q2" || !page.Truncated || page.NextAfterRowID != rowid(2, 1) {
		t.Fatalf("forward: %v next %d", got, page.NextAfterRowID)
	}
	// a budget below one turn still moves on: the part that fits and a mark
	moltendb.SetBudget(r, 500)
	page = read(t, r, "b", db.ReadOptions{})
	got = texts(page)
	if !page.Truncated || len(got) != 2 || got[0] != "user:q4" || got[1] != "notice:" {
		t.Fatalf("one turn over the budget: %v", got)
	}
	if last := page.Bubbles[1]; last.RowID != mark(4) || !last.Truncated {
		t.Fatalf("mark: %+v", last)
	}
	page = read(t, r, "b", db.ReadOptions{AfterRowID: rowid(4, 0)})
	if got := texts(page); len(got) != 1 || got[0] != "notice:" {
		t.Fatalf("polling inside a cut turn: %v", got)
	}
	if page := read(t, r, "b", db.ReadOptions{AfterRowID: mark(4)}); len(page.Bubbles) != 0 {
		t.Fatalf("polling past a cut turn: %v", texts(page))
	}
}

func TestStepsPerTurnCap(t *testing.T) {
	root := mt.NewRoot(t)
	turn := mt.Turn{User: mt.User("many")}
	for i := range 300 {
		turn.Steps = append(turn.Steps, mt.Say(fmt.Sprintf("s%d", i)))
	}
	mt.Write(t, root, mt.Session{ID: "c", Title: "c", CreatedAt: 1, Turns: []mt.Turn{turn, {User: mt.User("next")}}})
	r := newReader(t, root)
	page := read(t, r, "c", db.ReadOptions{Limit: 500})
	got := texts(page)
	if len(got) != 1+256+1+1 {
		t.Fatalf("%d lines", len(got))
	}
	// the first 64 steps, a gap, then the last 192, so the turn's answer shows
	if got[64] != "assistant:s63" || got[65] != "notice:" || got[66] != "assistant:s108" || got[257] != "assistant:s299" || got[258] != "user:next" {
		t.Fatalf("cap: %v %v", got[63:67], got[256:])
	}
	if !page.Truncated || !page.Bubbles[65].Truncated {
		t.Fatal("cut turn not marked")
	}
	for i := 1; i < 258; i++ {
		if page.Bubbles[i].RowID <= page.Bubbles[i-1].RowID {
			t.Fatalf("rowids out of order at %d", i)
		}
	}
	for _, b := range page.Bubbles[:258] {
		if b.RowID >= 1*1024 {
			t.Fatalf("line %q overflows its turn: %d", b.Text, b.RowID)
		}
	}
}

func TestDecodeBadTurn(t *testing.T) {
	root := mt.NewRoot(t)
	mt.Write(t, root, mt.Undecodable("u"))
	r := newReader(t, root)
	if page, err := r.Read(context.Background(), "u", db.ReadOptions{}); !errors.Is(err, moltendb.ErrUndecodable) {
		t.Fatalf("all turns bad: %+v %v", page, err)
	}

	l := mt.Layout()
	var group []byte
	group = protowire.AppendTag(group, protowire.Number(l.Turn.Agent), protowire.StartGroupType)
	group = protowire.AppendTag(group, protowire.Number(l.Turn.Agent), protowire.EndGroupType)
	bad := mt.Undecodable("mixed")
	mixed := mt.Session{ID: "mixed", Title: "mixed", CreatedAt: 1, Turns: []mt.Turn{
		{User: mt.User("one")},
		bad.Turns[0],
		{User: mt.User("two"), Steps: []mt.Step{{Text: "lost", Missing: true}, {Raw: []byte{0x0a, 0xff}}, mt.Say("kept")}},
		bad.Turns[2],
		{Raw: group},
		bad.Turns[3],
		{User: mt.User("three")},
	}}
	mt.Write(t, root, mixed)
	page := read(t, r, "mixed", db.ReadOptions{})
	if got := strings.Join(texts(page), "|"); got != "user:one|user:two|assistant:kept|user:three" {
		t.Fatalf("lines: %s", got)
	}
	if !page.Truncated {
		t.Fatal("skipped turns not marked")
	}

	noStore := mt.Native("nostore")
	noStore.NoStore = true
	mt.Write(t, root, noStore)
	if _, err := r.Read(context.Background(), "nostore", db.ReadOptions{}); !errors.Is(err, moltendb.ErrUndecodable) {
		t.Fatalf("no store: %v", err)
	}
	other := mt.Native("othertable")
	dir := mt.Write(t, root, other)
	if err := os.WriteFile(filepath.Join(dir, "session.sqlite"), []byte("SQLite format 3\x00 but not really"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Read(context.Background(), "othertable", db.ReadOptions{}); !errors.Is(err, moltendb.ErrUndecodable) {
		t.Fatalf("junk store: %v", err)
	}
	empty := mt.Session{ID: "empty", Title: "empty", CreatedAt: 1}
	mt.Write(t, root, empty)
	if page := read(t, r, "empty", db.ReadOptions{}); len(page.Bubbles) != 0 || page.Truncated {
		t.Fatalf("a session with no turns: %+v", page)
	}
}

func TestReaderIdleClose(t *testing.T) {
	root := mt.NewRoot(t)
	dir := mt.Write(t, root, qa("i", 2))
	r := newReader(t, root)
	moltendb.SetIdle(r, 50*time.Millisecond)
	if got := texts(read(t, r, "i", db.ReadOptions{})); got[0] != "user:q0" {
		t.Fatalf("read: %v", got)
	}
	if n := moltendb.OpenSessions(r); n != 1 {
		t.Fatalf("%d open after a read", n)
	}
	// a replaced file is reopened, not read through the old connection
	other := mt.NewRoot(t)
	newDir := mt.Write(t, other, mt.Native("i"))
	if err := os.Rename(filepath.Join(newDir, "session.sqlite"), filepath.Join(dir, "session.sqlite")); err != nil {
		t.Fatal(err)
	}
	if got := texts(read(t, r, "i", db.ReadOptions{})); got[0] != "user:hello there" {
		t.Fatalf("read after the file was replaced: %v", got)
	}
	deadline := time.Now().Add(3 * time.Second)
	for moltendb.OpenSessions(r) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("an idle session database stayed open")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := texts(read(t, r, "i", db.ReadOptions{})); got[0] != "user:hello there" {
		t.Fatalf("read after the idle close: %v", got)
	}
}

func TestBlobSizeLimit(t *testing.T) {
	root := mt.NewRoot(t)
	mt.Write(t, root, mt.HugeBlob("huge", 8<<20+1))
	mt.Write(t, root, mt.HugeBlob("fits", 8<<20-1024))
	r := newReader(t, root)
	page := read(t, r, "huge", db.ReadOptions{})
	if got := strings.Join(texts(page), "|"); got != "user:big one|assistant:small reply" || !page.Truncated {
		t.Fatalf("over the value limit: %s", got)
	}
	page = read(t, r, "fits", db.ReadOptions{})
	if len(page.Bubbles) != 3 || page.Bubbles[1].Role != "assistant" || !page.Bubbles[1].Truncated || len(page.Bubbles[1].Text) > db.MaxBubbleText {
		t.Fatalf("under the value limit: %d lines", len(page.Bubbles))
	}
}

// A held turn is not a conversation turn. The reader lists it only through
// HeldPreview, and a link in place of the store is not followed.
func TestHeldTurnIsNotATurn(t *testing.T) {
	root := mt.NewRoot(t)
	mt.Write(t, root, qa("h", 1))
	l := mt.Layout()
	const text, extra = "held-not-a-bubble", "SECRET-HELD-BODY"
	mt.PutBlock(t, root, "h", l, mt.HeldKey(l, "held-1"), mt.HeldBlob(l, text, extra))
	mt.PutBlock(t, root, "h", l, l.TurnPrefix+"held", []byte(text))
	r := newReader(t, root)
	page := read(t, r, "h", db.ReadOptions{})
	got := strings.Join(texts(page), " ")
	if strings.Contains(got, text) || strings.Contains(got, extra) {
		t.Fatalf("held turn was read as a bubble: %s", got)
	}
	if got != "user:q0 assistant:a0" {
		t.Fatalf("turns: %s", got)
	}
	if preview := r.HeldPreview(context.Background(), "h", "held-1"); preview != text || strings.Contains(preview, extra) {
		t.Fatalf("preview %q", preview)
	}
	if r.HeldPreview(context.Background(), "h", "missing") != "" {
		t.Fatal("missing preview")
	}
	if _, held := r.HeldTurn(context.Background(), "h", "held-1"); !held {
		t.Fatal("a stored held turn is held")
	}
	if _, held := r.HeldTurn(context.Background(), "h", "missing"); held {
		t.Fatal("a turn with no record is the daemon's own, not held")
	}
	if r.HeldPreview(context.Background(), "h", "../held-1") != "" {
		t.Fatal("a turn id is not a path")
	}
	if runtime.GOOS == "windows" {
		return
	}

	store := filepath.Join(root, "sessions", "h", "session.sqlite")
	real := store + ".real"
	if err := os.Rename(store, real); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, store); err != nil {
		t.Fatal(err)
	}
	if r.HeldPreview(context.Background(), "h", "held-1") != "" {
		t.Fatal("a linked store was followed")
	}
	if fi, err := os.Lstat(store); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("store link: %v", err)
	}
}

// pointRootTurn sets the session root block's lastTurn to the block id stored
// at turn sequence seq, and the manifest's turn count to heads. drop removes
// that index entry, the way a running turn sits only on the root block.
func pointRootTurn(t *testing.T, root, id string, seq, heads int64, drop bool) {
	t.Helper()
	l := mt.Layout()
	pool, err := sql.Open("sqlite", filepath.Join(root, "sessions", id, "session.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var turnID []byte
	if err := pool.QueryRow(`SELECT value FROM `+l.BlockTable+` WHERE key = ?`, mt.TurnKey(l, seq)).Scan(&turnID); err != nil {
		t.Fatal(err)
	}
	if drop {
		if _, err := pool.Exec(`DELETE FROM `+l.BlockTable+` WHERE key = ?`, mt.TurnKey(l, seq)); err != nil {
			t.Fatal(err)
		}
	}
	var man string
	if err := pool.QueryRow(`SELECT value FROM `+l.RecordTable+` WHERE key = ?`, l.ManifestKey).Scan(&man); err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(man), &doc); err != nil {
		t.Fatal(err)
	}
	rootHex, _ := doc["latestRootBlobIdHex"].(string)
	var blob []byte
	if err := pool.QueryRow(`SELECT value FROM `+l.BlockTable+` WHERE key = ?`, l.BlobPrefix+rootHex).Scan(&blob); err != nil {
		t.Fatal(err)
	}
	n := binary.LittleEndian.Uint32(blob[:4])
	var body map[string]any
	if err := json.Unmarshal(blob[4:4+n], &body); err != nil {
		t.Fatal(err)
	}
	body["lastTurn"] = hex.EncodeToString(turnID)
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	out := binary.LittleEndian.AppendUint32(nil, uint32(len(raw)))
	out = append(out, raw...)
	out = append(out, blob[4+n:]...)
	if _, err := pool.Exec(`UPDATE `+l.BlockTable+` SET value = ? WHERE key = ?`, out, l.BlobPrefix+rootHex); err != nil {
		t.Fatal(err)
	}
	headsMap, _ := doc["listHeads"].(map[string]any)
	headsMap["turns"] = heads
	doc["listHeads"] = headsMap
	raw, err = json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(`UPDATE `+l.RecordTable+` SET value = ? WHERE key = ?`, string(raw), l.ManifestKey); err != nil {
		t.Fatal(err)
	}
}

func TestReadIncludesTurnOnlyOnTheRootBlock(t *testing.T) {
	root := mt.NewRoot(t)
	mt.Write(t, root, qa("open", 2))
	pointRootTurn(t, root, "open", 1, 1, true)
	r := newReader(t, root)

	page := read(t, r, "open", db.ReadOptions{})
	if got := strings.Join(texts(page), " "); got != "user:q0 assistant:a0 user:q1 assistant:a1" {
		t.Fatalf("open turn: %s", got)
	}
	if page.Truncated || page.Bubbles[2].RowID != rowid(1, 0) || page.Bubbles[3].RowID != rowid(1, 1) {
		t.Fatalf("rowids: %+v truncated %v", texts(page), page.Truncated)
	}
	list, err := r.List(context.Background(), moltendb.ListOptions{Only: []string{"open"}})
	if err != nil || len(list) != 1 || list[0].LastRowID != 2*1024 {
		t.Fatalf("head %+v %v", list, err)
	}
}

func TestReadRootTurnAlreadyIndexedOnce(t *testing.T) {
	root := mt.NewRoot(t)
	mt.Write(t, root, qa("done", 2))
	pointRootTurn(t, root, "done", 1, 2, false)
	r := newReader(t, root)

	page := read(t, r, "done", db.ReadOptions{})
	if got := strings.Join(texts(page), " "); got != "user:q0 assistant:a0 user:q1 assistant:a1" {
		t.Fatalf("indexed turn twice: %s", got)
	}
	list, err := r.List(context.Background(), moltendb.ListOptions{Only: []string{"done"}})
	if err != nil || len(list) != 1 || list[0].LastRowID != 2*1024 {
		t.Fatalf("head %+v %v", list, err)
	}
}

func TestRefusedToolIsNotDone(t *testing.T) {
	root := mt.NewRoot(t)
	secret := "SECRET-BODY-must-not-render"
	s := mt.Session{ID: "e1", Title: "e", CreatedAt: 100, Turns: []mt.Turn{{
		User: mt.User("go"),
		Steps: []mt.Step{
			{Call: &mt.Call{Kind: 12, Args: []mt.Arg{{Field: 1, Text: "hello.txt"}}, Result: secret, ResultCase: 4}},
			{Call: &mt.Call{Kind: 1, Args: []mt.Arg{{Field: 1, Text: "echo hi"}}, Result: secret, ResultCase: 7}},
			{Call: &mt.Call{Kind: 12, Args: []mt.Arg{{Field: 1, Text: "ok.txt"}}, Result: secret, ResultCase: 1}},
		},
	}}}
	mt.Write(t, root, s)
	page := read(t, newReader(t, root), "e1", db.ReadOptions{})
	raw, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), secret) {
		t.Fatalf("result bytes left the store: %s", raw)
	}
	var editFail, shellFail, editOK bool
	for _, b := range page.Bubbles {
		if b.Role != "tool" || b.Tool == nil {
			continue
		}
		switch b.Tool.Summary {
		case "hello.txt":
			editFail = b.Tool.Status == "error" && b.Tool.Name == "Edit"
		case "echo hi":
			shellFail = b.Tool.Status == "error" && b.Tool.Name == "Shell"
		case "ok.txt":
			editOK = b.Tool.Status == "" && b.Tool.Name == "Edit"
		}
	}
	if !editFail || !shellFail || !editOK {
		t.Fatalf("tools %+v", texts(page))
	}
}

func TestSessionModelFromListing(t *testing.T) {
	root := mt.NewRoot(t)
	s := mt.Native("m1")
	s.Model = "grok-4.7"
	mt.Write(t, root, s)
	if got := newReader(t, root).SessionModel(context.Background(), "m1"); got != "grok-4.7" {
		t.Fatalf("model %q", got)
	}
	if got := newReader(t, root).SessionModel(context.Background(), "missing"); got != "" {
		t.Fatalf("missing %q", got)
	}
	bare := mt.Native("m2")
	mt.Write(t, root, bare)
	if got := newReader(t, root).SessionModel(context.Background(), "m2"); got != "" {
		t.Fatalf("listing without a model %q", got)
	}
}
