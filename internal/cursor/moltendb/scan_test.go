package moltendb_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/cursor/moltendb"
	mt "github.com/Miks221/tether-public/internal/cursor/moltendb/moltentest"
)

func newReader(t *testing.T, root string) *moltendb.Reader {
	t.Helper()
	r, err := moltendb.New(root, mt.Layout(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

func ids(ss []moltendb.Session) []string {
	var out []string
	for _, s := range ss {
		out = append(out, s.ID)
	}
	slices.Sort(out)
	return out
}

func convIDs(cs []db.Conversation) []string {
	var out []string
	for _, c := range cs {
		out = append(out, c.ID)
	}
	return out
}

func scan(t *testing.T, r *moltendb.Reader) []moltendb.Session {
	t.Helper()
	ss, err := r.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return ss
}

func list(t *testing.T, r *moltendb.Reader, opt moltendb.ListOptions) []db.Conversation {
	t.Helper()
	cs, err := r.List(context.Background(), opt)
	if err != nil {
		t.Fatal(err)
	}
	return cs
}

// Cursor drops isUnread from meta.json once a session is read; its sidebar
// listing in the store still says false, and that is a read row.
func TestListUnreadFromListing(t *testing.T) {
	root := mt.NewRoot(t)
	put := func(id string, meta, listing *bool) {
		s := mt.Native(id)
		s.Unread, s.ListUnread = meta, listing
		mt.Write(t, root, s)
	}
	put("r1", nil, mt.Bool(false))
	put("r2", nil, mt.Bool(true))
	put("r3", mt.Bool(true), mt.Bool(false))
	put("r4", nil, nil)
	r := newReader(t, root)
	want := map[string]string{"r1": "false", "r2": "true", "r3": "true", "r4": "nil"}
	check := func() {
		t.Helper()
		for _, c := range list(t, r, moltendb.ListOptions{}) {
			got := "nil"
			if c.Unread != nil {
				got = fmt.Sprint(*c.Unread)
			}
			if got != want[c.ID] {
				t.Errorf("%s unread %s; want %s", c.ID, got, want[c.ID])
			}
		}
	}
	check()
	put("r2", nil, mt.Bool(false))
	want["r2"] = "false"
	check()
}

func TestScanMeta(t *testing.T) {
	root := mt.NewRoot(t)
	l := mt.Layout()
	mt.Write(t, root, mt.Native("n1"))
	mt.Write(t, root, mt.Imported("i1"))
	untitled := mt.Imported("u1")
	untitled.Title, untitled.CreatedAt, untitled.NoManifest = "", 500, true // no manifest: last rowid 0
	mt.Write(t, root, untitled)
	// an update time that is not a number: the creation time
	skew := mt.Imported("k1")
	skew.CreatedAt, skew.Meta = 1800, map[string]any{l.Meta.UpdatedMs: "soon"}
	mt.Write(t, root, skew)
	// none of the optional fields: the creation time, unread unknown, not archived
	mt.Write(t, root, mt.Bare("b1"))
	// an update time is taken as it is, older than the creation or not
	older := mt.Bare("o3")
	older.CreatedAt, older.UpdatedAt = 900, 100
	older.Sparse = false
	mt.Write(t, root, older)
	// not sessions: a bad directory name, an id that is not the directory's,
	// another schema, no meta.json, a plain file, meta.json that is not JSON
	mt.Write(t, root, mt.Native("bad.name"))
	wrong := mt.Native("w1")
	wrong.Meta = map[string]any{l.Meta.ID: "other"}
	mt.Write(t, root, wrong)
	old := mt.Native("o1")
	old.Meta = map[string]any{l.Meta.Schema: l.MetaSchema - 1}
	mt.Write(t, root, old)
	noSchema := mt.Native("o2")
	noSchema.Meta = map[string]any{l.Meta.Schema: nil}
	mt.Write(t, root, noSchema)
	if err := os.MkdirAll(filepath.Join(root, "sessions", "nometa"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sessions", "plainfile"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	junk := mt.Native("j1")
	junk.RawMeta = []byte("{not json")
	mt.Write(t, root, junk)

	r := newReader(t, root)
	ss := scan(t, r)
	if got := ids(ss); !slices.Equal(got, []string{"b1", "i1", "k1", "n1", "o3", "u1"}) {
		t.Fatalf("scanned %v", got)
	}
	byID := map[string]moltendb.Session{}
	for _, s := range ss {
		byID[s.ID] = s
	}
	if n := byID["n1"]; n.Title != "Native n1" || n.Workspace != "/work/alpha" || n.UpdatedAt != 2000 || n.Unread == nil || !*n.Unread || n.Archived || n.Parent || n.SideChat {
		t.Fatalf("native: %+v", n)
	}
	// no update time: the creation time; no unread field: unknown
	if i := byID["i1"]; i.Title != "Imported i1" || i.Workspace != "/work/beta" || i.UpdatedAt != 1000 || i.Unread != nil {
		t.Fatalf("imported: %+v", i)
	}
	if k := byID["k1"]; k.UpdatedAt != 1800 {
		t.Fatalf("an update time that is not a number: %+v", k)
	}
	if b := byID["b1"]; b.UpdatedAt != 1400 || b.Unread != nil || b.Archived {
		t.Fatalf("no optional fields: %+v", b)
	}
	if o := byID["o3"]; o.UpdatedAt != 100 || o.Unread == nil || *o.Unread {
		t.Fatalf("an older update time: %+v", o)
	}

	cs := list(t, r, moltendb.ListOptions{})
	if got := convIDs(cs); !slices.Equal(got, []string{"n1", "k1", "b1", "i1", "u1", "o3"}) {
		t.Fatalf("listed %v", got)
	}
	row := map[string]db.Conversation{}
	for _, c := range cs {
		row[c.ID] = c
	}
	if c := row["n1"]; c.Title != "Native n1" || c.Workspace != "/work/alpha" || c.UpdatedAt != 2000 || c.LastRowID != 2*1024 || c.Unread == nil || !*c.Unread {
		t.Fatalf("native row: %+v", c)
	}
	if c := row["b1"]; c.UpdatedAt != 1400 || c.Unread != nil || c.LastRowID != 1024 {
		t.Fatalf("bare row: %+v", c)
	}
	if c := row["i1"]; c.LastRowID != 1*1024 || c.Unread != nil {
		t.Fatalf("imported row: %+v", c)
	}
	if c := row["u1"]; c.Title != "Untitled" || c.LastRowID != 0 {
		t.Fatalf("untitled row: %+v", c)
	}
	if got := convIDs(list(t, r, moltendb.ListOptions{Workspace: "/work/beta/"})); !slices.Equal(got, []string{"k1", "i1", "u1"}) {
		t.Fatalf("workspace filter: %v", got)
	}
	if got := convIDs(list(t, r, moltendb.ListOptions{Workspace: "/work/gamma"})); !slices.Equal(got, []string{"b1", "o3"}) {
		t.Fatalf("workspace filter: %v", got)
	}
	if got := convIDs(list(t, r, moltendb.ListOptions{Limit: 1})); !slices.Equal(got, []string{"n1"}) {
		t.Fatalf("limit: %v", got)
	}
}

func TestScanSkipsArchivedAndChildren(t *testing.T) {
	// Cursor 3.32.25 has an archived field and no child or side-chat field
	root := mt.NewRoot(t)
	mt.Write(t, root, mt.Native("keep"))
	mt.Write(t, root, mt.Archived("arch"))
	mt.Write(t, root, mt.Child("kid", "keep"))
	if got := convIDs(list(t, newReader(t, root), moltendb.ListOptions{})); !slices.Equal(got, []string{"keep", "kid"}) {
		t.Fatalf("listed %v", got)
	}

	sp := mt.Synthetic()
	root = mt.NewRoot(t)
	mt.WriteSpec(t, root, sp, mt.Native("keep"))
	mt.WriteSpec(t, root, sp, mt.Archived("arch"))
	mt.WriteSpec(t, root, sp, mt.Child("kid", "keep"))
	mt.WriteSpec(t, root, sp, mt.SideChat("side"))
	r, err := moltendb.New(root, sp.Layout, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	ss := scan(t, r)
	if got := ids(ss); !slices.Equal(got, []string{"arch", "keep", "kid", "side"}) {
		t.Fatalf("scan keeps every record: %v", got)
	}
	for _, s := range ss {
		if s.Archived != (s.ID == "arch") || s.Parent != (s.ID == "kid") || s.SideChat != (s.ID == "side") {
			t.Fatalf("flags: %+v", s)
		}
	}
	if got := convIDs(list(t, r, moltendb.ListOptions{})); !slices.Equal(got, []string{"keep"}) {
		t.Fatalf("listed %v", got)
	}
	// the daemon's view replaces meta.json's on children; archived stays out
	shown := list(t, r, moltendb.ListOptions{Hidden: func(moltendb.Session) bool { return false }})
	got := convIDs(shown)
	slices.Sort(got)
	if !slices.Equal(got, []string{"keep", "kid", "side"}) {
		t.Fatalf("with the daemon's view: %v", got)
	}
}

func TestScanSkipsSymlinkAndOversize(t *testing.T) {
	root := mt.NewRoot(t)
	mt.Write(t, root, mt.Native("ok"))
	mt.LinkSession(t, root, "linked")
	mt.LinkMeta(t, root, "linkmeta")
	mt.Write(t, root, mt.OversizeMeta("big", 65<<10))
	dir := mt.Write(t, root, mt.Native("dblink"))
	store := filepath.Join(dir, "session.sqlite")
	b, err := os.ReadFile(store)
	if err != nil {
		t.Fatal(err)
	}
	copyPath := filepath.Join(t.TempDir(), "copy.sqlite")
	if err := os.WriteFile(copyPath, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(store); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(copyPath, store); err != nil {
		t.Skip(err)
	}

	r := newReader(t, root)
	if got := ids(scan(t, r)); !slices.Equal(got, []string{"dblink", "ok"}) {
		t.Fatalf("scanned %v", got)
	}
	cs := list(t, r, moltendb.ListOptions{})
	for _, c := range cs {
		if c.ID == "dblink" && c.LastRowID != 0 {
			t.Fatalf("a linked store was read: %+v", c)
		}
	}
	if _, err := r.Read(context.Background(), "dblink", db.ReadOptions{}); !errors.Is(err, moltendb.ErrUndecodable) {
		t.Fatalf("read through a linked store: %v", err)
	}
	if _, err := r.Read(context.Background(), "linked", db.ReadOptions{}); err == nil {
		t.Fatal("read through a linked session directory")
	}

	// a sessions directory or a root that is a link is not followed
	other := mt.NewRoot(t)
	mt.Write(t, other, mt.Native("x"))
	linkedSessions := filepath.Join(t.TempDir(), "daemon")
	if err := os.MkdirAll(linkedSessions, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(other, "sessions"), filepath.Join(linkedSessions, "sessions")); err != nil {
		t.Skip(err)
	}
	if ss, _ := newReader(t, linkedSessions).Scan(context.Background()); len(ss) != 0 {
		t.Fatalf("followed a linked sessions directory: %v", ids(ss))
	}
	linkedRoot := filepath.Join(t.TempDir(), "root-link")
	if err := os.Symlink(other, linkedRoot); err != nil {
		t.Skip(err)
	}
	if ss, _ := newReader(t, linkedRoot).Scan(context.Background()); len(ss) != 0 {
		t.Fatalf("followed a linked root: %v", ids(ss))
	}
}

func TestTranscriptNoFollow(t *testing.T) {
	root := mt.NewRoot(t)
	r := newReader(t, root)
	ctx := context.Background()
	mt.WriteTranscript(t, root, "p1", "t1", [2]string{"user", "first question"}, [2]string{"assistant", "first answer"})
	page, err := r.ReadTranscript(ctx, "t1", db.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !page.Partial || len(page.Bubbles) != 2 || page.Bubbles[0].Role != "user" || page.Bubbles[0].Text != "first question" ||
		page.Bubbles[1].Role != "assistant" || page.Bubbles[1].Text != "first answer" {
		t.Fatalf("transcript page: %+v", page)
	}
	if page.Bubbles[0].RowID >= page.Bubbles[1].RowID || page.NextAfterRowID != page.Bubbles[1].RowID {
		t.Fatalf("rowids: %+v", page)
	}

	elsewhere := t.TempDir()
	real := mt.WriteTranscript(t, elsewhere, "px", "real", [2]string{"user", "hidden"})
	link := func(target, path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, path); err != nil {
			t.Skip(err)
		}
	}
	// the file is a link
	link(real, filepath.Join(root, "projects", "p2", "agent-transcripts", "t2", "t2.jsonl"))
	// the session's directory is a link
	mt.WriteTranscript(t, elsewhere, "py", "t3", [2]string{"user", "hidden"})
	link(filepath.Join(elsewhere, "projects", "py", "agent-transcripts", "t3"), filepath.Join(root, "projects", "p3", "agent-transcripts", "t3"))
	// agent-transcripts is a link
	mt.WriteTranscript(t, elsewhere, "pz", "t4", [2]string{"user", "hidden"})
	link(filepath.Join(elsewhere, "projects", "pz", "agent-transcripts"), filepath.Join(root, "projects", "p4", "agent-transcripts"))
	// the project is a link
	mt.WriteTranscript(t, elsewhere, "pw", "t5", [2]string{"user", "hidden"})
	link(filepath.Join(elsewhere, "projects", "pw"), filepath.Join(root, "projects", "p5"))
	for _, id := range []string{"t2", "t3", "t4", "t5"} {
		if page, err := r.ReadTranscript(ctx, id, db.ReadOptions{}); !errors.Is(err, moltendb.ErrNotFound) {
			t.Fatalf("%s: followed a link: %+v %v", id, page, err)
		}
	}
	// projects itself is a link
	root2 := mt.NewRoot(t)
	link(filepath.Join(elsewhere, "projects"), filepath.Join(root2, "projects"))
	if _, err := newReader(t, root2).ReadTranscript(ctx, "t3", db.ReadOptions{}); !errors.Is(err, moltendb.ErrNotFound) {
		t.Fatalf("followed a linked projects directory: %v", err)
	}
	// too large
	mt.WriteTranscript(t, root, "p6", "t6", [2]string{"user", strings.Repeat("z", 4096)})
	moltendb.SetTranscriptLimit(r, 1024)
	if _, err := r.ReadTranscript(ctx, "t6", db.ReadOptions{}); !errors.Is(err, moltendb.ErrNotFound) {
		t.Fatalf("read an oversize transcript: %v", err)
	}
	if _, err := r.ReadTranscript(ctx, "../t1", db.ReadOptions{}); !errors.Is(err, moltendb.ErrBadID) {
		t.Fatalf("bad id: %v", err)
	}
}

func TestScanOpensOnlyAllowedFiles(t *testing.T) {
	root := mt.NewRoot(t)
	dir := mt.Write(t, root, mt.Native("a"))
	mt.WriteTranscript(t, root, "proj", "a", [2]string{"user", "q"})
	mt.WriteTranscript(t, root, "proj", "unrelated", [2]string{"user", "q"})
	for _, p := range []string{
		"daemon.json", "molten-daemon.pid", "settings.json", "mcp.json", "auth.json",
		filepath.Join("plugins", "x", "state.json"), filepath.Join("app", "data.json"),
		filepath.Join("sessions", "a", "extra.json"), filepath.Join("sessions", "a", "notes.txt"),
	} {
		full := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	r := newReader(t, root)
	var mu sync.Mutex
	var opened []string
	moltendb.OnOpen(r, func(path string) {
		mu.Lock()
		opened = append(opened, path)
		mu.Unlock()
	})
	ctx := context.Background()
	scan(t, r)
	list(t, r, moltendb.ListOptions{})
	if _, err := r.Read(ctx, "a", db.ReadOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ReadTranscript(ctx, "a", db.ReadOptions{}); err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{
		filepath.Join(dir, "meta.json"):                                              true,
		filepath.Join(dir, "session.sqlite"):                                         true,
		filepath.Join(root, "projects", "proj", "agent-transcripts", "a", "a.jsonl"): true,
	}
	mu.Lock()
	defer mu.Unlock()
	if len(opened) == 0 {
		t.Fatal("no open was reported")
	}
	seen := map[string]bool{}
	for _, p := range opened {
		if !allowed[p] {
			t.Errorf("opened %s", p)
		}
		seen[p] = true
	}
	if len(seen) != len(allowed) {
		t.Errorf("opened %v, want every one of %v", seen, allowed)
	}
}

func TestScanCachesByMtime(t *testing.T) {
	root := mt.NewRoot(t)
	l := mt.Layout()
	dir1 := mt.Write(t, root, mt.Native("c1"))
	dir2 := mt.Write(t, root, mt.Native("c2"))
	r := newReader(t, root)
	var mu sync.Mutex
	metaOpens := 0
	moltendb.OnOpen(r, func(path string) {
		if filepath.Base(path) == "meta.json" {
			mu.Lock()
			metaOpens++
			mu.Unlock()
		}
	})
	opens := func() int {
		mu.Lock()
		defer mu.Unlock()
		n := metaOpens
		metaOpens = 0
		return n
	}
	if got := ids(scan(t, r)); !slices.Equal(got, []string{"c1", "c2"}) || opens() != 2 {
		t.Fatalf("first scan: %v", got)
	}
	if got := ids(scan(t, r)); !slices.Equal(got, []string{"c1", "c2"}) {
		t.Fatalf("second scan: %v", got)
	}
	if n := opens(); n != 0 {
		t.Fatalf("an unchanged meta.json was opened again (%d)", n)
	}
	s := mt.Native("c1")
	s.Title = "Renamed"
	s.Meta = map[string]any{l.Meta.UpdatedMs: 9000}
	mt.Write(t, root, s)
	future := time.Now().Add(time.Minute)
	if err := os.Chtimes(filepath.Join(dir1, "meta.json"), future, future); err != nil {
		t.Fatal(err)
	}
	ss := scan(t, r)
	if n := opens(); n != 1 {
		t.Fatalf("changed meta.json opened %d times", n)
	}
	for _, s := range ss {
		if s.ID == "c1" && (s.Title != "Renamed" || s.UpdatedAt != 9000) {
			t.Fatalf("stale record: %+v", s)
		}
	}
	if err := os.RemoveAll(dir2); err != nil {
		t.Fatal(err)
	}
	if got := ids(scan(t, r)); !slices.Equal(got, []string{"c1"}) {
		t.Fatalf("after removal: %v", got)
	}
}
