package node

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/adapters"
	moltenspec "github.com/Miks221/tether-public/internal/cursor/adapters/v3_32_24/molten"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/cursor/launch"
	"github.com/Miks221/tether-public/internal/cursor/molten"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc/rpctest"
	"github.com/Miks221/tether-public/internal/cursor/moltendb/moltentest"
	"github.com/Miks221/tether-public/internal/protocol"
)

// moltenCursor is a Cursor whose main process and its children a test sets.
type moltenCursor struct {
	mu         sync.Mutex
	running    bool
	main       launch.Process
	kids       []launch.ProcInfo
	changed    int // Children answers ErrMainChanged this many more times
	finds      int
	children   int
	version    string
	versionSet bool
}

func (c *moltenCursor) Find() (launch.Process, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.finds++
	return c.main, c.running, nil
}

func (c *moltenCursor) Children(main launch.Process) ([]launch.ProcInfo, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.children++
	if c.changed > 0 {
		c.changed--
		return nil, launch.ErrMainChanged
	}
	if !c.running || main != c.main {
		return nil, launch.ErrMainChanged
	}
	return append([]launch.ProcInfo(nil), c.kids...), nil
}

func (c *moltenCursor) Launch(context.Context, ...string) (launch.Process, error) {
	return launch.Process{}, errors.New("no launch in tests")
}
func (c *moltenCursor) Restart(context.Context) (launch.Process, error) {
	return launch.Process{}, errors.New("no restart in tests")
}
func (c *moltenCursor) Open(context.Context, string) error { return errors.New("no open in tests") }
func (c *moltenCursor) OpenURL(context.Context, string) error {
	return errors.New("no deeplink in tests")
}
func (c *moltenCursor) setVersion(v string) {
	c.mu.Lock()
	c.version, c.versionSet = v, true
	c.mu.Unlock()
}

func (c *moltenCursor) Version() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.versionSet {
		return c.version
	}
	return moltenTestVersion
}
func (c *moltenCursor) DebugPort() int { return 0 }

// run starts a main process whose children are a plain renderer and, when
// molten is set, the Molten window's renderer.
func (c *moltenCursor) run(molten bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.running = true
	c.main = launch.Process{PID: 4242, Started: time.Now().Add(-time.Minute).Truncate(time.Second)}
	c.kids = []launch.ProcInfo{{PID: 4243, PPID: 4242, CmdLine: "Cursor Helper (Renderer) --type=renderer --lang=en-US"}}
	if molten {
		c.kids = append(c.kids, launch.ProcInfo{PID: 4244, PPID: 4242, CmdLine: "Cursor Helper (Renderer) --type=renderer --molten-crash-reports"})
	}
}

func (c *moltenCursor) stop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.running, c.kids = false, nil
}

func (c *moltenCursor) childrenCalls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.children
}

// moltenFixture is a node of Cursor 3.32.25 whose home is short enough for
// the daemon's unix socket, with a Molten root, a fake Cursor and a fake
// old library.
type moltenFixture struct {
	t    *testing.T
	n    *Node
	home string
	root string
	user string // the userData directory: logs/ is in it
	cur  *moltenCursor
	hist *fakeHistory
}

// shortHome is a private directory with a path short enough that the
// daemon's socket under it stays within macOS's 104 bytes.
func shortHome(t *testing.T) string {
	t.Helper()
	base, err := filepath.EvalSymlinks(os.TempDir())
	if runtime.GOOS != "windows" {
		base, err = filepath.EvalSymlinks("/tmp")
	}
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(base, "mh")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func moltenUserData(t *testing.T) (string, func(*config.Node)) {
	user := t.TempDir()
	return user, func(c *config.Node) {
		c.Cursor.StateDB = filepath.Join(user, "User", "globalStorage", "state.vscdb")
	}
}

func newMoltenFixture(t *testing.T, home string, mods ...func(*config.Node)) *moltenFixture {
	t.Helper()
	user, setUser := moltenUserData(t)
	n := newMoltenNode(t, home, Options{}, append([]func(*config.Node){setUser}, mods...)...)
	return moltenFixtureOf(t, n, home, user)
}

func moltenFixtureOf(t *testing.T, n *Node, home, user string) *moltenFixture {
	t.Helper()
	f := &moltenFixture{t: t, n: n, home: home, user: user, cur: &moltenCursor{}, hist: &fakeHistory{}}
	f.root = selectedRoot(home, moltenSpec(t))
	if err := os.MkdirAll(filepath.Join(f.root, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	n.SetCursor(f.cur)
	n.SetHistory(f.hist)
	n.cursorSettingsPath = filepath.Join(t.TempDir(), "cursor-settings-missing.json")
	n.moltenModesPinned = true
	n.moltenModesFile = filepath.Join(t.TempDir(), "run-modes-absent.json")
	return f
}

func moltenFix(t *testing.T, mods ...func(*config.Node)) *moltenFixture {
	t.Helper()
	return newMoltenFixture(t, shortHome(t), mods...)
}

// moltenFixStarted is moltenFix on a started node that windows can reach.
func moltenFixStarted(t *testing.T) *moltenFixture {
	t.Helper()
	home := shortHome(t)
	user, setUser := moltenUserData(t)
	n := moltenBridge(t, home, Options{}, setUser)
	return moltenFixtureOf(t, n, home, user)
}

// daemon starts a fake daemon of Cursor 3.32.25 in the fixture's root.
func (f *moltenFixture) daemon() *rpctest.Daemon {
	f.t.Helper()
	b := moltenspec.Spec()
	d := rpctest.New(f.t, &b.Profile)
	d.Stop()
	d.Root = f.root
	d.SetInfo(func(i *rpctest.Info) { i.Version = moltenTestVersion })
	d.Restart()
	return d
}

func (f *moltenFixture) write(s moltentest.Session) {
	f.t.Helper()
	moltentest.Write(f.t, f.root, s)
}

// mainLog writes a main log of the Cursor main process that runs (or of the
// last one when none runs) holding line.
func (f *moltenFixture) mainLog(line string) {
	f.t.Helper()
	f.cur.mu.Lock()
	at := f.cur.main.Started
	f.cur.mu.Unlock()
	if at.IsZero() {
		at = time.Now().Add(-time.Hour)
	}
	dir := filepath.Join(f.user, "logs", at.Local().Format("20060102T150405"))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		f.t.Fatal(err)
	}
	text := at.Format("2006-01-02 15:04:05.000") + " [info] " + line + "\n"
	if err := os.WriteFile(filepath.Join(dir, "main.log"), []byte(text), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

const (
	logOpensMolten  = "[MoltenAgentsWindow] Agents Window opens Molten: the Agents Window Type setting overrides molten_agents_window for the signed-in account"
	logOpensBuiltin = "[MoltenAgentsWindow] Agents Window opens the built-in Agents Window: molten_agents_window is off for the signed-in account"
)

func (f *moltenFixture) step() { f.n.moltenStep(context.Background()) }

// sessions answers ListSessions with rows.
func onSessions(d *rpctest.Daemon, rows ...map[string]any) {
	d.On(rpc.ListSessions(), func(rpctest.Call) rpctest.Reply {
		if rows == nil {
			return rpctest.Reply{Body: map[string]any{}}
		}
		return rpctest.Reply{Body: map[string]any{moltenspec.Spec().List.Sessions: rows}}
	})
}

// daemonRow is one session of a ListSessions answer; kv adds fields by the
// bundle's names.
func daemonRow(id, status string, kv ...any) map[string]any {
	l := moltenspec.Spec().List
	row := map[string]any{l.ID: id, l.Status: status}
	for i := 0; i+1 < len(kv); i += 2 {
		row[kv[i].(string)] = kv[i+1]
	}
	return row
}

func byID(list []db.Conversation) map[string]db.Conversation {
	out := map[string]db.Conversation{}
	for _, c := range list {
		out[c.ID] = c
	}
	return out
}

func readPage(t *testing.T, n *Node, id string) cursorPage {
	t.Helper()
	res, err := call(t, n, "conversation.read", `{"id":"`+id+`"}`)
	if err != nil {
		t.Fatalf("read %s: %v", id, err)
	}
	return res.(cursorPage)
}

func readPageErr(t *testing.T, n *Node, id string) error {
	t.Helper()
	_, err := call(t, n, "conversation.read", `{"id":"`+id+`"}`)
	return err
}

func pageText(p cursorPage) string {
	var b strings.Builder
	for _, l := range p.Bubbles {
		b.WriteString(l.Text)
		b.WriteByte('\n')
	}
	return b.String()
}

func TestMoltenUnknownReadOnly(t *testing.T) {
	f := moltenFix(t)
	d := f.daemon()
	f.write(moltentest.Native("mol1"))
	f.hist.list = []db.Conversation{{ID: "leg1", Title: "Legacy", UpdatedAt: 1, Status: "completed"}}
	f.hist.page = db.Page{Bubbles: []db.Bubble{{ID: "b1", RowID: 1, Role: "user", Text: "legacy text"}}}
	f.step()
	st := status(t, f.n)
	if st.Surface != string(molten.SurfaceUnknown) || st.Molten.Control || st.Molten.Reason != string(molten.ReasonSurface) {
		t.Fatalf("status surface %q molten %+v", st.Surface, st.Molten)
	}
	rows := byID(cursorList(t, f.n))
	if rows["mol1"].Source != "molten" || rows["leg1"].Source != "glass" {
		t.Fatalf("rows %+v", rows)
	}
	if p := readPage(t, f.n, "mol1"); p.Source != "molten" || !strings.Contains(pageText(p), "hello there") {
		t.Fatalf("molten read %+v", p)
	}
	if p := readPage(t, f.n, "leg1"); p.Source != "glass" || !strings.Contains(pageText(p), "legacy text") {
		t.Fatalf("legacy read %+v", p)
	}
	if r, _ := f.n.moltenRoute(context.Background(), "mol1"); r != routeReadOnly {
		t.Fatalf("route %v, want read-only", r)
	}
	if r, _ := f.n.moltenRoute(context.Background(), "leg1"); r != routeGlass {
		t.Fatalf("legacy route %v, want glass", r)
	}
	if d.Conns() != 0 {
		t.Fatalf("the daemon was dialed %d times", d.Conns())
	}
}

func TestMoltenGlassSurfaceUnchanged(t *testing.T) {
	f := moltenFixStarted(t)
	d := f.daemon()
	f.cur.run(false)
	f.write(moltentest.Native("mol1"))
	f.hist.list = []db.Conversation{{ID: "leg1", Title: "Legacy", UpdatedAt: 5, Status: "completed", Workspace: "/w/a"}}
	f.hist.page = db.Page{Bubbles: []db.Bubble{{ID: "b1", RowID: 7, Role: "assistant", Text: "legacy answer"}}, NextAfterRowID: 7}
	dialCursor(t, f.n, 1, true)
	waitBridge(t, f.n, 1)
	waitFor(t, underLoad, func() bool { f.step(); return f.n.moltenSurface() == molten.SurfaceGlass })
	st := status(t, f.n)
	if st.Surface != "glass" || st.Molten.Control || st.Molten.Reason != string(molten.ReasonSurface) {
		t.Fatalf("status surface %q molten %+v", st.Surface, st.Molten)
	}
	rows := byID(cursorList(t, f.n))
	leg := rows["leg1"]
	if leg.Source != "glass" || leg.Title != "Legacy" || leg.UpdatedAt != 5 || leg.Status != "completed" || leg.Workspace != "/w/a" {
		t.Fatalf("legacy row changed: %+v", leg)
	}
	if rows["mol1"].Source != "molten" {
		t.Fatalf("molten row %+v", rows["mol1"])
	}
	p := readPage(t, f.n, "leg1")
	if p.Source != "glass" || p.Partial || p.NextAfterRowID != 7 || pageText(p) != "legacy answer\n" {
		t.Fatalf("legacy read changed: %+v", p)
	}
	if r, _ := f.n.moltenRoute(context.Background(), "leg1"); r != routeGlass {
		t.Fatalf("legacy route %v", r)
	}
	if r, _ := f.n.moltenRoute(context.Background(), "mol1"); r != routeReadOnly {
		t.Fatalf("molten-only route in Glass %v, want read-only", r)
	}
	if d.Conns() != 0 {
		t.Fatalf("the daemon was dialed in Glass mode")
	}
}

func TestMoltenRoutesBySource(t *testing.T) {
	f := moltenFix(t)
	d := f.daemon()
	onSessions(d, daemonRow("mol1", moltenspec.Spec().Enums.SessionIdle))
	f.cur.run(true)
	f.write(moltentest.Native("mol1"))
	f.hist.list = []db.Conversation{{ID: "leg1", Title: "Legacy", UpdatedAt: 1}}
	f.hist.page = db.Page{Bubbles: []db.Bubble{{ID: "b1", RowID: 1, Role: "user", Text: "legacy text"}}}
	sub := f.n.Hub.Subscribe(16)
	defer sub.Close()
	f.step()
	st := status(t, f.n)
	if st.Surface != "molten" || !st.Molten.Control || st.Molten.Reason != "" {
		t.Fatalf("status surface %q molten %+v", st.Surface, st.Molten)
	}
	if r, why := f.n.moltenRoute(context.Background(), "mol1"); r != routeMolten {
		t.Fatalf("molten route %v (%s)", r, why)
	}
	if r, _ := f.n.moltenRoute(context.Background(), "leg1"); r != routeReadOnly {
		t.Fatalf("not imported: route %v, want read-only", r)
	}
	if p := readPage(t, f.n, "mol1"); p.Source != "molten" {
		t.Fatalf("molten read source %q", p.Source)
	}
	if p := readPage(t, f.n, "leg1"); p.Source != "glass" {
		t.Fatalf("legacy read source %q", p.Source)
	}
	deadline := time.After(underLoad)
	for {
		select {
		case ev := <-sub.Events():
			if ev.Type == eventCursorSurface {
				if !strings.Contains(string(ev.Data), `"surface":"molten"`) || !strings.Contains(string(ev.Data), `"control":true`) {
					t.Fatalf("surface event %s", ev.Data)
				}
				return
			}
		case <-deadline:
			t.Fatal("no cursor.surface event")
		}
	}
}

func TestMoltenBridgeNotPicked(t *testing.T) {
	f := moltenFixStarted(t)
	d := f.daemon()
	onSessions(d, daemonRow("mol1", moltenspec.Spec().Enums.SessionIdle))
	f.cur.run(true)
	f.write(moltentest.Native("mol1"))
	fb := dialCursor(t, f.n, 1, false)
	sub := watchUI(t, f.n, "mol1")
	fb.send(BridgeState{Active: "mol1", InputReady: true, Focused: true})
	waitUI(t, sub, "mol1")
	waitFor(t, underLoad, func() bool { f.step(); return f.n.moltenSurface() == molten.SurfaceMolten })
	if f.n.br.pick("mol1") != nil {
		t.Fatal("the classic window was picked for a Molten conversation")
	}
	if r, why := f.n.moltenRoute(context.Background(), "mol1"); r != routeMolten {
		t.Fatalf("route %v (%s)", r, why)
	}
	if ops := fb.opList(); len(ops) != 0 {
		t.Fatalf("bridge ops %v", ops)
	}
}

func TestMoltenNoSpecGlass(t *testing.T) {
	f := moltenFix(t, func(c *config.Node) { c.Cursor.Version = "3.32.24" })
	d := f.daemon()
	f.cur.run(true)
	f.write(moltentest.Native("mol1"))
	f.hist.list = []db.Conversation{{ID: "leg1", Title: "Legacy", UpdatedAt: 1}}
	f.step()
	st := status(t, f.n)
	if st.Surface != "glass" || st.Molten.Control || st.Molten.Reason != string(molten.ReasonNoSpec) {
		t.Fatalf("status surface %q molten %+v", st.Surface, st.Molten)
	}
	list := cursorList(t, f.n)
	if len(list) != 1 || list[0].ID != "leg1" || list[0].Source != "" {
		t.Fatalf("list %+v, want the old library as before", list)
	}
	if f.n.owned("mol1") {
		t.Fatal("a version without a Molten spec checked session directories")
	}
	if f.cur.childrenCalls() != 0 || d.Conns() != 0 {
		t.Fatalf("recognition ran: children %d conns %d", f.cur.childrenCalls(), d.Conns())
	}
}

func TestMoltenIdePanelNotOwned(t *testing.T) {
	f := moltenFix(t)
	d := f.daemon()
	onSessions(d, daemonRow("mol1", moltenspec.Spec().Enums.SessionIdle))
	f.cur.run(true)
	f.write(moltentest.Native("mol1"))
	f.hist.list = []db.Conversation{{ID: "ide1", Title: "IDE panel", UpdatedAt: 3}}
	f.step()
	hook(t, f.n, "sessionStart", `{"session_id":"ide1","workspace_roots":["/w/ide"]}`)
	hook(t, f.n, "afterAgentThought", `{"conversation_id":"ide1","text":"t"}`)
	if f.n.owned("ide1") {
		t.Fatal("an IDE panel conversation counts as Molten")
	}
	rows := byID(cursorList(t, f.n))
	if ide := rows["ide1"]; ide.Source != "glass" || !ide.Generating {
		t.Fatalf("IDE row %+v", ide)
	}
	molten := 0
	for _, r := range rows {
		if r.Source == "molten" {
			molten++
		}
	}
	if molten != 1 {
		t.Fatalf("%d Molten rows, want 1", molten)
	}
	if r, _ := f.n.moltenRoute(context.Background(), "mol1"); r != routeMolten {
		t.Fatalf("molten route %v", r)
	}
}

func TestMoltenHomeWorkspaceStillMolten(t *testing.T) {
	f := moltenFix(t)
	d := f.daemon()
	onSessions(d, daemonRow("home1", moltenspec.Spec().Enums.SessionIdle))
	f.cur.run(true)
	s := moltentest.Native("home1")
	s.Workspace = f.home
	f.write(s)
	f.step()
	if !f.n.owned("home1") {
		t.Fatal("not owned")
	}
	row := byID(cursorList(t, f.n))["home1"]
	if row.Source != "molten" || row.Workspace == "" {
		t.Fatalf("row %+v", row)
	}
	if r, why := f.n.moltenRoute(context.Background(), "home1"); r != routeMolten {
		t.Fatalf("route %v (%s)", r, why)
	}
	if p := readPage(t, f.n, "home1"); p.Source != "molten" {
		t.Fatalf("read source %q", p.Source)
	}
}

func TestMoltenListMergeDedup(t *testing.T) {
	f := moltenFix(t)
	f.write(moltentest.Native("n1"))
	f.write(moltentest.Imported("i1"))
	f.hist.list = []db.Conversation{
		{ID: "i1", Title: "Old i1", UpdatedAt: 500, Status: "completed", LastRowID: 9},
		{ID: "g1", Title: "Glass only", UpdatedAt: 100, Status: "completed"},
	}
	list := cursorList(t, f.n)
	seen := map[string]int{}
	for _, c := range list {
		seen[c.ID]++
	}
	if len(list) != 3 || seen["n1"] != 1 || seen["i1"] != 1 || seen["g1"] != 1 {
		t.Fatalf("list %+v", list)
	}
	rows := byID(list)
	if i1 := rows["i1"]; i1.Source != "molten" || i1.Title != "Imported i1" || i1.UpdatedAt != 1000 || i1.Workspace != "/work/beta" || i1.LastRowID != 1024 {
		t.Fatalf("imported row %+v", i1)
	}
	if n1 := rows["n1"]; n1.Source != "molten" || n1.UpdatedAt != 2000 || n1.Unread == nil || !*n1.Unread {
		t.Fatalf("native row %+v", n1)
	}
	if g1 := rows["g1"]; g1.Source != "glass" || g1.Title != "Glass only" {
		t.Fatalf("glass row %+v", g1)
	}
	if list[0].ID != "n1" || list[1].ID != "i1" || list[2].ID != "g1" {
		t.Fatalf("order %s %s %s, want newest first", list[0].ID, list[1].ID, list[2].ID)
	}
}

func TestMoltenListGlassOnlyRows(t *testing.T) {
	f := moltenFix(t)
	f.write(moltentest.Native("n1"))
	f.hist.list = []db.Conversation{
		{ID: "g1", Title: "One", UpdatedAt: 300},
		{ID: "g2", Title: "Two", UpdatedAt: 200},
	}
	rows := byID(cursorList(t, f.n))
	if rows["g1"].Source != "glass" || rows["g2"].Source != "glass" || rows["n1"].Source != "molten" {
		t.Fatalf("rows %+v", rows)
	}
	f.hist.err = errors.New("old library gone")
	list := cursorList(t, f.n)
	if len(list) != 1 || list[0].ID != "n1" {
		t.Fatalf("without the old library: %+v", list)
	}
}

// A session that exists on disk but the daemon does not list is not shown
// while the control plane is listing, matching Cursor's sidebar.
func TestMoltenListDaemonCatalogOnly(t *testing.T) {
	f := moltenFix(t)
	d := f.daemon()
	onSessions(d, daemonRow("p1", moltenspec.Spec().Enums.SessionIdle))
	f.cur.run(true)
	f.write(moltentest.Native("p1"))
	f.write(moltentest.Bare("disk-only"))
	f.step()
	rows := byID(cursorList(t, f.n))
	if _, ok := rows["disk-only"]; ok {
		t.Fatalf("disk-only listed: %+v", rows)
	}
	if rows["p1"].Source != "molten" {
		t.Fatalf("rows %+v", rows)
	}
}

func TestMoltenListSkipsChildren(t *testing.T) {
	f := moltenFix(t)
	d := f.daemon()
	l, e := moltenspec.Spec().List, moltenspec.Spec().Enums
	onSessions(d,
		daemonRow("p1", e.SessionIdle),
		daemonRow("c1", e.SessionIdle, l.Parent, map[string]any{"parentSessionId": "p1"}),
		daemonRow("s1", e.SessionIdle, l.SideChat, map[string]any{"parentSessionId": "p1"}),
		daemonRow("b1", e.SessionIdle),
	)
	f.cur.run(true)
	for _, s := range []moltentest.Session{moltentest.Native("p1"), moltentest.Native("c1"), moltentest.Native("s1"),
		moltentest.Archived("a1"), moltentest.Bare("b1")} {
		f.write(s)
	}
	// imported from the old library, which still lists them
	f.hist.list = []db.Conversation{{ID: "a1", Title: "Old a1", UpdatedAt: 9}, {ID: "c1", Title: "Old c1", UpdatedAt: 8}}
	f.step()
	rows := byID(cursorList(t, f.n))
	for _, id := range []string{"a1", "c1", "s1"} {
		if _, ok := rows[id]; ok {
			t.Fatalf("%s listed: %+v", id, rows)
		}
	}
	if rows["p1"].Source != "molten" || rows["b1"].Source != "molten" {
		t.Fatalf("rows %+v", rows)
	}
}

func TestMoltenListDaemonStatus(t *testing.T) {
	f := moltenFix(t)
	d := f.daemon()
	l, e := moltenspec.Spec().List, moltenspec.Spec().Enums
	var mu sync.Mutex
	rows := []map[string]any{
		daemonRow("r1", e.SessionRunning, l.RunningTurn, "t-r1"),
		daemonRow("w1", e.SessionAwaitingInput, l.RunningTurn, "t-w1", l.LastOutcome, e.OutcomeCompleted),
		daemonRow("i1", e.SessionIdle, l.LastOutcome, e.OutcomeCompleted),
	}
	d.On(rpc.ListSessions(), func(rpctest.Call) rpctest.Reply {
		mu.Lock()
		defer mu.Unlock()
		return rpctest.Reply{Body: map[string]any{l.Sessions: rows}}
	})
	f.cur.run(true)
	for _, id := range []string{"r1", "w1", "i1"} {
		f.write(moltentest.Native(id))
	}
	sub := f.n.Hub.Subscribe(64)
	defer sub.Close()
	sub.Watch("r1", true)
	f.step()
	got := byID(cursorList(t, f.n))
	if r1 := got["r1"]; !r1.Generating || r1.Status != "generating" || r1.RunningTurnID != "t-r1" || r1.Asking || r1.Unread == nil || !*r1.Unread {
		t.Fatalf("running row %+v", r1)
	}
	if w1 := got["w1"]; w1.Generating || !w1.Asking || w1.RunningTurnID != "t-w1" {
		t.Fatalf("waiting row %+v", w1)
	}
	if i1 := got["i1"]; i1.Generating || i1.Asking || i1.RunningTurnID != "" || i1.Status != "completed" {
		t.Fatalf("idle row %+v", i1)
	}
	if c := status(t, f.n).Hosts[hostCursor]; c.Generating != 1 || c.Asking != 1 {
		t.Fatalf("host counts %+v", c)
	}
	if p := readPage(t, f.n, "r1"); p.RunningTurnID != "t-r1" {
		t.Fatalf("read running turn %q", p.RunningTurnID)
	}
	waitMoltenEvent(t, sub, "r1", `"generating":true`)

	mu.Lock()
	rows[0] = daemonRow("r1", e.SessionIdle, l.LastOutcome, e.OutcomeInterrupted)
	mu.Unlock()
	f.step()
	ev := waitMoltenEvent(t, sub, "r1", `"generating":false`)
	if !strings.Contains(ev, `"reason":"interrupted"`) {
		t.Fatalf("turn end %s", ev)
	}
	if r1 := byID(cursorList(t, f.n))["r1"]; r1.Generating || r1.RunningTurnID != "" || r1.Status != "aborted" {
		t.Fatalf("stopped row %+v", r1)
	}
	if c := status(t, f.n).Hosts[hostCursor]; c.Generating != 0 || c.Asking != 1 {
		t.Fatalf("host counts after the stop %+v", c)
	}
}

// A parent turn that ends while a subagent is still running is not a stop.
// The phone hears that child, and a side chat is not one of them.
func TestMoltenChildProgressSurvivesParentEnd(t *testing.T) {
	f := moltenFix(t)
	d := f.daemon()
	l, e := moltenspec.Spec().List, moltenspec.Spec().Enums
	var mu sync.Mutex
	rows := []map[string]any{
		daemonRow("p1", e.SessionRunning, l.RunningTurn, "t-p1"),
		daemonRow("c1", e.SessionRunning, l.RunningTurn, "t-c1", l.Parent, map[string]any{"parentSessionId": "p1"}, l.UpdatedAt, int64(1700000000000)),
		daemonRow("s1", e.SessionRunning, l.RunningTurn, "t-s1", l.SideChat, map[string]any{"parentSessionId": "p1"}),
	}
	d.On(rpc.ListSessions(), func(rpctest.Call) rpctest.Reply {
		mu.Lock()
		defer mu.Unlock()
		return rpctest.Reply{Body: map[string]any{l.Sessions: rows}}
	})
	f.cur.run(true)
	f.write(moltentest.Native("p1"))
	child := moltentest.Child("c1", "p1")
	child.Title = "Synthetic child"
	f.write(child)
	f.write(moltentest.SideChat("s1"))
	sub := f.n.Hub.Subscribe(64)
	defer sub.Close()
	sub.Watch("p1", true)
	f.step()
	got := byID(cursorList(t, f.n))
	if _, ok := got["c1"]; ok {
		t.Fatal("a subagent was listed as its own conversation")
	}
	if _, ok := got["s1"]; ok {
		t.Fatal("a side chat was listed as its own conversation")
	}
	ev := waitMoltenEvent(t, sub, "p1", `"subagents"`)
	if !strings.Contains(ev, "Synthetic child") || strings.Contains(ev, `"id":"s1"`) {
		t.Fatalf("subagents %s", ev)
	}
	if !strings.Contains(ev, "ls -la") {
		t.Fatalf("child status %s", ev)
	}

	mu.Lock()
	rows[0] = daemonRow("p1", e.SessionIdle, l.LastOutcome, e.OutcomeInterrupted)
	mu.Unlock()
	f.step()
	end := waitMoltenEvent(t, sub, "p1", `"turn_ended":true`)
	if strings.Contains(end, `"reason"`) {
		t.Fatalf("a parent waiting on a child was a stop: %s", end)
	}
	page := readPage(t, f.n, "p1")
	if len(page.Subagents) != 1 || page.Subagents[0].ID != "c1" || page.Subagents[0].Title != "Synthetic child" || !page.Subagents[0].Generating {
		t.Fatalf("read subagents %+v", page.Subagents)
	}
	if len(page.Stops) != 0 {
		t.Fatalf("stop remembered %+v", page.Stops)
	}
}

func waitMoltenEvent(t *testing.T, sub *Sub, conv, want string) string {
	t.Helper()
	deadline := time.After(underLoad)
	for {
		select {
		case ev, ok := <-sub.Events():
			if !ok {
				t.Fatal("subscription closed")
			}
			if ev.Type == protocol.EventConversation && ev.Conversation == conv &&
				strings.Contains(string(ev.Data), `"type":"cursor_molten"`) && strings.Contains(string(ev.Data), want) {
				return string(ev.Data)
			}
		case <-deadline:
			t.Fatalf("no cursor_molten event with %s for %s", want, conv)
		}
	}
}

// A session waiting for input stays in the phone list when the daemon's
// next ListSessions omits it, matching what the sidebar still shows.
func TestMoltenListKeepsAwaitingWhenDaemonOmits(t *testing.T) {
	f := moltenFix(t)
	d := f.daemon()
	l, e := moltenspec.Spec().List, moltenspec.Spec().Enums
	var mu sync.Mutex
	rows := []map[string]any{
		daemonRow("w1", e.SessionAwaitingInput, l.RunningTurn, "t-w1"),
	}
	d.On(rpc.ListSessions(), func(rpctest.Call) rpctest.Reply {
		mu.Lock()
		defer mu.Unlock()
		return rpctest.Reply{Body: map[string]any{l.Sessions: rows}}
	})
	f.cur.run(true)
	f.write(moltentest.Native("w1"))
	f.step()
	if w1 := byID(cursorList(t, f.n))["w1"]; !w1.Asking || w1.Generating {
		t.Fatalf("waiting row %+v", w1)
	}
	mu.Lock()
	rows = nil
	mu.Unlock()
	f.step()
	if w1 := byID(cursorList(t, f.n))["w1"]; !w1.Asking || w1.Generating {
		t.Fatalf("row after omit %+v", w1)
	}
	for i := 1; i <= moltenOmitPolls; i++ {
		f.step()
	}
	if w1 := byID(cursorList(t, f.n))["w1"]; w1.Asking {
		t.Fatalf("row still waiting after %d omitted lists %+v", moltenOmitPolls+1, w1)
	}
}

func TestMoltenListMissingSessions(t *testing.T) {
	f := moltenFix(t)
	d := f.daemon()
	onSessions(d)
	f.cur.run(true)
	f.write(moltentest.Native("n1"))
	f.step()
	if st := status(t, f.n); !st.Molten.Control {
		t.Fatalf("an answer without sessions turned the control plane off: %+v", st.Molten)
	}
	if n1 := byID(cursorList(t, f.n))["n1"]; n1.Source != "molten" || n1.Generating || n1.Asking {
		t.Fatalf("row %+v", n1)
	}
	if len(d.CallsTo(rpc.ListSessions())) == 0 {
		t.Fatal("ListSessions not called")
	}
}

func TestMoltenListUpdatedAt(t *testing.T) {
	f := moltenFix(t)
	d := f.daemon()
	l, e := moltenspec.Spec().List, moltenspec.Spec().Enums
	onSessions(d,
		daemonRow("u1", e.SessionIdle, l.UpdatedAt, "9000"),
		daemonRow("d1", e.SessionIdle, l.UpdatedAt, "7000"),
		daemonRow("d2", e.SessionIdle, l.UpdatedAt, "1970-01-01T00:00:08Z"),
		daemonRow("c1", e.SessionIdle),
		daemonRow("b1", e.SessionIdle),
		daemonRow("r1", e.SessionIdle),
	)
	f.cur.run(true)
	f.write(moltentest.Native("u1"))
	f.write(moltentest.Imported("d1"))
	f.write(moltentest.Imported("d2"))
	f.write(moltentest.Imported("c1"))
	f.write(moltentest.Bare("b1"))
	read := moltentest.Native("r1")
	read.Unread, read.ListUnread = nil, moltentest.Bool(false)
	f.write(read)
	f.step()
	rows := byID(cursorList(t, f.n))
	want := map[string]int64{"u1": 2000, "d1": 7000, "d2": 8000, "c1": 1000, "b1": 1400, "r1": 2000}
	for id, at := range want {
		if rows[id].UpdatedAt != at {
			t.Fatalf("%s updated %d, want %d (rows %+v)", id, rows[id].UpdatedAt, at, rows)
		}
	}
	if rows["d1"].Unread != nil || rows["b1"].Unread != nil {
		t.Fatalf("unread without isUnread: %+v %+v", rows["d1"].Unread, rows["b1"].Unread)
	}
	if rows["u1"].Unread == nil || !*rows["u1"].Unread {
		t.Fatal("isUnread true not reported")
	}
	// read in Cursor: meta.json has no isUnread, the listing says false
	if rows["r1"].Unread == nil || *rows["r1"].Unread {
		t.Fatalf("read session unread %v; want false", rows["r1"].Unread)
	}
}

// A session with no updatedAtMs and a newer daemon time still enters the
// merge once the library is past the 500 cut. The cut is by that time.
func TestMoltenListDaemonTimeBeforeCut(t *testing.T) {
	f := moltenFix(t)
	d := f.daemon()
	l, e := moltenspec.Spec().List, moltenspec.Spec().Enums
	onSessions(d, daemonRow("late", e.SessionIdle, l.UpdatedAt, "90000"))
	f.cur.run(true)
	for i := 0; i < db.MaxLimit; i++ {
		id := fmt.Sprintf("m%03d", i)
		f.write(moltentest.Session{ID: id, Title: id, CreatedAt: 1000, UpdatedAt: 10000, NoStore: true})
	}
	f.write(moltentest.Session{ID: "late", Title: "Late", CreatedAt: 1, NoStore: true})
	f.step()
	res, err := call(t, f.n, "conversations.list", `{"limit":500}`)
	if err != nil {
		t.Fatal(err)
	}
	rows := byID(res.([]db.Conversation))
	if len(rows) != 1 {
		t.Fatalf("merged %d rows, want only daemon-listed sessions", len(rows))
	}
	if rows["late"].UpdatedAt != 90000 {
		t.Fatalf("late %+v", rows["late"])
	}
}

func TestReadTurnFollowsBlobId(t *testing.T) {
	f := moltenFix(t)
	s := moltentest.Session{ID: "turns3", Title: "Three", CreatedAt: 100, Turns: []moltentest.Turn{
		{User: moltentest.User("first q"), Steps: []moltentest.Step{moltentest.Say("first a")}},
		{User: moltentest.User("second q"), Steps: []moltentest.Step{moltentest.Say("second a")}},
		{User: moltentest.User("third q"), Steps: []moltentest.Step{moltentest.Say("third a")}},
	}}
	f.write(s)
	p := readPage(t, f.n, "turns3")
	text := pageText(p)
	for _, w := range []string{"first a", "second a", "third q", "third a"} {
		if !strings.Contains(text, w) {
			t.Fatalf("read lacks %q:\n%s", w, text)
		}
	}
	last := p.Bubbles[len(p.Bubbles)-1]
	if last.RowID <= 2*1024 || last.RowID >= 3*1024 {
		t.Fatalf("last line rowid %d, want in turn 2", last.RowID)
	}
	if row := byID(cursorList(t, f.n))["turns3"]; row.LastRowID != 3*1024 {
		t.Fatalf("last rowid %d, want the turn count times 1024", row.LastRowID)
	}
}

func TestMoltenReadFallbacks(t *testing.T) {
	f := moltenFix(t)
	f.write(moltentest.Undecodable("u1"))
	moltentest.WriteTranscript(t, f.root, "proj", "u1", [2]string{"user", "from transcript"}, [2]string{"assistant", "transcript answer"})
	p := readPage(t, f.n, "u1")
	if p.Source != "molten" || !p.Partial || !strings.Contains(pageText(p), "transcript answer") {
		t.Fatalf("transcript fallback %+v", p)
	}

	f.write(moltentest.Undecodable("u2"))
	f.hist.page = db.Page{Bubbles: []db.Bubble{{ID: "b1", RowID: 1, Role: "assistant", Text: "old library text"}}}
	p = readPage(t, f.n, "u2")
	if p.Source != "glass" || !p.Partial || !strings.Contains(pageText(p), "old library text") {
		t.Fatalf("old library fallback %+v", p)
	}

	f.hist.err = errors.New("not there either")
	_, err := call(t, f.n, "conversation.read", `{"id":"u2"}`)
	if code(err) != protocol.CodeUnavailable {
		t.Fatalf("no source left: %v", err)
	}
	if _, err := call(t, f.n, "conversation.read", `{"id":"../x"}`); code(err) != protocol.CodeBadRequest {
		t.Fatalf("bad id: %v", err)
	}
	f.hist.err = db.ErrNotFound
	_, err = call(t, f.n, "conversation.read", `{"id":"gone-both"}`)
	if code(err) != protocol.CodeBadRequest || !strings.Contains(err.Error(), "no such conversation") {
		t.Fatalf("missing both: %v", err)
	}
}

// A session gone from the library after the list (no transcript either)
// still reads from the old library.
func TestMoltenReadMissingFallsBackToGlass(t *testing.T) {
	f := moltenFix(t)
	f.write(moltentest.Native("other"))
	if f.n.moltenReader() == nil {
		t.Fatal("no session library")
	}
	f.hist.page = db.Page{Bubbles: []db.Bubble{{ID: "b1", RowID: 1, Role: "assistant", Text: "old library text"}}}
	p, err := f.n.readMolten(context.Background(), "gone1", db.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if p.Source != "glass" || !p.Partial || !strings.Contains(pageText(p), "old library text") {
		t.Fatalf("old library fallback %+v", p)
	}
}

func TestMoltenReadSourceSwitch(t *testing.T) {
	f := moltenFix(t)
	f.hist.page = db.Page{Bubbles: []db.Bubble{{ID: "b1", RowID: 3, Role: "assistant", Text: "before the import"}}}
	if p := readPage(t, f.n, "x1"); p.Source != "glass" || p.Partial {
		t.Fatalf("before %+v", p)
	}
	s := moltentest.Native("x1")
	f.write(s)
	p := readPage(t, f.n, "x1")
	if p.Source != "molten" || strings.Contains(pageText(p), "before the import") || !strings.Contains(pageText(p), "hello there") {
		t.Fatalf("after %+v", p)
	}
}

func TestMoltenReadOnlyWhenControlOff(t *testing.T) {
	cases := []struct {
		name   string
		mods   []func(*config.Node)
		daemon bool
		setup  func(*moltenFixture, *rpctest.Daemon)
		reason molten.Reason
	}{
		{name: "daemon-missing", reason: molten.ReasonDaemonMissing},
		{name: "peer", daemon: true, reason: molten.ReasonPeer, setup: func(f *moltenFixture, d *rpctest.Daemon) {
			if err := os.Chmod(filepath.Join(f.root, d.Profile.Socket), 0o666); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "handshake", daemon: true, reason: molten.ReasonHandshake, setup: func(f *moltenFixture, d *rpctest.Daemon) {
			h := d.Profile.Handshake
			d.On(rpc.GetDaemonInfo(), func(rpctest.Call) rpctest.Reply {
				return rpctest.Reply{Body: map[string]any{h.RespRevision: "2", h.RespPID: d.Info().PID, h.RespLocalLoop: true}}
			})
		}},
		{name: "version", daemon: true, reason: molten.ReasonVersion, setup: func(f *moltenFixture, d *rpctest.Daemon) {
			d.SetInfo(func(i *rpctest.Info) { i.Version = "3.32.24" })
		}},
		{name: "no-spec", daemon: true, reason: molten.ReasonNoSpec, mods: []func(*config.Node){func(c *config.Node) { c.Cursor.Version = "3.32.24" }}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if runtime.GOOS == "windows" && c.name == "peer" {
				t.Skip("socket modes are a unix check")
			}
			f := moltenFix(t, c.mods...)
			var d *rpctest.Daemon
			if c.daemon {
				d = f.daemon()
				onSessions(d)
				if c.setup != nil {
					c.setup(f, d)
				}
			}
			f.cur.run(true)
			f.write(moltentest.Native("mol1"))
			f.hist.list = []db.Conversation{{ID: "leg1", Title: "Legacy", UpdatedAt: 1}}
			f.step()
			st := status(t, f.n)
			if st.Molten.Control || st.Molten.Reason != string(c.reason) {
				t.Fatalf("molten %+v, want off for %s", st.Molten, c.reason)
			}
			rows := byID(cursorList(t, f.n))
			if _, ok := rows["leg1"]; !ok {
				t.Fatalf("list %+v", rows)
			}
			if c.reason == molten.ReasonNoSpec {
				return
			}
			if rows["mol1"].Source != "molten" {
				t.Fatalf("molten row %+v", rows["mol1"])
			}
			if p := readPage(t, f.n, "mol1"); p.Source != "molten" || len(p.Bubbles) == 0 {
				t.Fatalf("read %+v", p)
			}
			if r, why := f.n.moltenRoute(context.Background(), "mol1"); r != routeReadOnly || why != string(c.reason) {
				t.Fatalf("route %v (%s)", r, why)
			}
			if d != nil && len(d.CallsTo(rpc.ListSessions())) != 0 {
				t.Fatal("sessions listed without a control plane")
			}
		})
	}
}

func TestMoltenPeerRootListRead(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("daemon root mode checks need a non-root Unix user")
	}
	f := moltenFix(t)
	const id = "peerList"
	if err := os.MkdirAll(filepath.Join(f.root, "sessions", id), 0o700); err != nil {
		t.Fatal(err)
	}
	f.hist.page = db.Page{Bubbles: []db.Bubble{{ID: "g1", RowID: 1, Role: "assistant", Text: "must-not-read-glass"}}}
	if err := os.Chmod(f.root, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(f.root, 0o700) })
	f.n.setMoltenSurface(molten.SurfaceMolten)
	f.cur.run(true)
	f.step()
	st := status(t, f.n)
	if st.Molten.Reason != string(molten.ReasonPeer) || st.Molten.Root != string(molten.ReasonPeer) || st.Molten.Control {
		t.Fatalf("status %+v", st.Molten)
	}
	rows := byID(cursorList(t, f.n))
	row, ok := rows[id]
	if !ok || row.Source != "molten" {
		t.Fatalf("list %+v", rows)
	}
	if err := readPageErr(t, f.n, id); code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), string(molten.ReasonPeer)) {
		t.Fatalf("read %v", err)
	}
	f.n.mx.ctl.mu.Lock()
	opened := f.n.mx.ctl.reader != nil || f.n.mx.ctl.client != nil
	f.n.mx.ctl.mu.Unlock()
	if opened {
		t.Fatal("a refused root opened a session library or a daemon client")
	}
	if matches, _ := filepath.Glob(filepath.Join(f.root, "sessions", id, "*.sqlite*")); len(matches) != 0 {
		t.Fatalf("sqlite opened: %v", matches)
	}

	f.n.setMoltenSurface(molten.SurfaceGlass)
	st = status(t, f.n)
	if st.Molten.Reason != string(molten.ReasonSurface) || st.Molten.Root != string(molten.ReasonPeer) || st.Molten.Control {
		t.Fatalf("surface still blocks writes, status %+v", st.Molten)
	}
	if r, why := f.n.moltenRoute(context.Background(), id); r != routeReadOnly || why != string(molten.ReasonSurface) {
		t.Fatalf("route %v (%s), want read-only surface", r, why)
	}
}

func TestMoltenStatusKeepsCheckedControl(t *testing.T) {
	f := moltenFix(t)
	d := f.daemon()
	onSessions(d)
	f.cur.run(true)
	f.step()
	st := status(t, f.n)
	if st.Surface != "molten" || !st.Molten.Control || st.Molten.Reason != "" || st.Molten.Root != "" {
		t.Fatalf("checked molten %+v surface %s", st.Molten, st.Surface)
	}
	f.cur.run(false)
	f.mainLog(logOpensMolten)
	f.step()
	st = status(t, f.n)
	if st.Surface != string(molten.SurfaceMoltenHint) || !st.Molten.Control || st.Molten.Reason != "" || st.Molten.Root != "" {
		t.Fatalf("checked hint %+v surface %s", st.Molten, st.Surface)
	}
}

func TestMoltenCompliantRootNoDaemonStillMolten(t *testing.T) {
	f := moltenFix(t)
	f.n.setMoltenSurface(molten.SurfaceMolten)
	f.write(moltentest.Native("mol1"))
	f.hist.list = []db.Conversation{{ID: "leg1", Title: "Legacy", UpdatedAt: 1}}
	f.cur.run(true)
	f.step()
	st := status(t, f.n)
	if st.Molten.Control || st.Molten.Reason != string(molten.ReasonDaemonMissing) {
		t.Fatalf("molten %+v", st.Molten)
	}
	rows := byID(cursorList(t, f.n))
	if rows["mol1"].Source != "molten" {
		t.Fatalf("molten row %+v", rows["mol1"])
	}
	if rows["leg1"].Source != "glass" {
		t.Fatalf("legacy row %+v", rows["leg1"])
	}
	if p := readPage(t, f.n, "mol1"); p.Source != "molten" {
		t.Fatalf("read %+v", p)
	}
	if _, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"hi"}`); code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), string(molten.ReasonDaemonMissing)) {
		t.Fatalf("send %v", err)
	}
}

func TestMoltenSocketPathTooLong(t *testing.T) {
	ok := "/Users/u/.grok/agent-host-daemon/daemon.sock"
	long := "/" + strings.Repeat("d", 92) + "/.grok/agent-host-daemon/daemon.sock"
	if len(long) <= 104 {
		t.Fatalf("fixture path is %d bytes", len(long))
	}
	if moltenSocketTooLong("darwin", ok) {
		t.Fatal("a short path is refused")
	}
	if !moltenSocketTooLong("darwin", long) {
		t.Fatalf("a %d-byte socket path is dialed on macOS", len(long))
	}
	if moltenSocketTooLong("windows", long) {
		t.Fatal("Windows has no socket path")
	}
}

func TestMoltenSocketPathUnavailable(t *testing.T) {
	t.Run("long-root", func(t *testing.T) {
		if runtime.GOOS != "darwin" {
			t.Skip("the 104-byte limit is macOS's")
		}
		home := filepath.Join(shortHome(t), strings.Repeat("h", 70))
		if err := os.MkdirAll(home, 0o700); err != nil {
			t.Fatal(err)
		}
		f := newMoltenFixture(t, home)
		if sock := filepath.Join(f.root, moltenspec.Spec().Profile.Socket); len(sock) <= 104 {
			t.Fatalf("socket path %d bytes", len(sock))
		}
		f.cur.run(true)
		f.write(moltentest.Native("mol1"))
		f.step()
		st := status(t, f.n)
		if st.Surface != "molten" || st.Molten.Control || st.Molten.Reason != string(molten.ReasonDaemonMissing) {
			t.Fatalf("status %q %+v", st.Surface, st.Molten)
		}
		if f.n.mx.ctl.client != nil {
			t.Fatal("a client was made for a socket past the limit")
		}
		if row := byID(cursorList(t, f.n))["mol1"]; row.Source != "molten" {
			t.Fatalf("list %+v", row)
		}
	})
	t.Run("failed-log", func(t *testing.T) {
		f := moltenFix(t)
		d := f.daemon()
		f.cur.run(false)
		f.mainLog("[MoltenAgentsWindow] Molten failed to start: daemon failed: socket path is past the 104 bytes")
		f.step()
		st := status(t, f.n)
		if st.Surface != string(molten.SurfaceGlassHint) || st.Molten.Control {
			t.Fatalf("status %q %+v", st.Surface, st.Molten)
		}
		if d.Conns() != 0 {
			t.Fatal("dialed after the daemon failed to start")
		}
	})
}

func TestMoltenSwitchOff(t *testing.T) {
	off := false
	f := moltenFix(t, func(c *config.Node) { c.Cursor.Molten = &off })
	d := f.daemon()
	f.cur.run(true)
	f.write(moltentest.Native("mol1"))
	f.hist.list = []db.Conversation{{ID: "leg1", Title: "Legacy", UpdatedAt: 1}}
	f.step()
	st := status(t, f.n)
	if st.Surface != "glass" || st.Molten.Control || st.Molten.Reason != string(molten.ReasonOff) {
		t.Fatalf("status %q %+v", st.Surface, st.Molten)
	}
	list := cursorList(t, f.n)
	if len(list) != 1 || list[0].ID != "leg1" || list[0].Source != "" {
		t.Fatalf("list %+v, want the old library as before", list)
	}
	if f.n.mx.ctl.reader != nil || f.n.mx.ctl.client != nil {
		t.Fatal("the session library or the daemon was opened with the switch off")
	}
	if d.Conns() != 0 || f.cur.childrenCalls() != 0 {
		t.Fatalf("conns %d children %d", d.Conns(), f.cur.childrenCalls())
	}
	if !f.n.owned("mol1") {
		t.Fatal("the exit guard stopped checking session directories")
	}
	enqueueText(t, f.n, "mol1", "stay")
	if out := stopHook(t, f.n, "mol1", "completed", "g1"); strings.Contains(out, "followup_message") {
		t.Fatalf("stop hook %s", out)
	}
	if r, why := f.n.moltenRoute(context.Background(), "mol1"); r != routeReadOnly || why != string(molten.ReasonOff) {
		t.Fatalf("route %v (%s)", r, why)
	}
}

// The recognition retries once on a main process that changed under it.
func TestMoltenRecognizeMainChanged(t *testing.T) {
	f := moltenFix(t)
	f.cur.run(true)
	f.cur.mu.Lock()
	f.cur.changed = 1
	f.cur.mu.Unlock()
	f.step()
	if s := f.n.moltenSurface(); s != molten.SurfaceMolten {
		t.Fatalf("surface %s", s)
	}
	f.cur.stop()
	f.mainLog(logOpensBuiltin)
	f.step()
	if s := f.n.moltenSurface(); s != molten.SurfaceGlassHint {
		t.Fatalf("surface after the switch %s", s)
	}
	f.cur.run(false)
	f.mainLog(logOpensMolten)
	f.step()
	if st := status(t, f.n); st.Surface != string(molten.SurfaceMoltenHint) {
		t.Fatalf("surface %q", st.Surface)
	}
}

// capHistory applies List's limit the way the old library does, keeping the
// prefix of a newest-first list.
type capHistory struct{ *fakeHistory }

func (h capHistory) List(ctx context.Context, opt db.ListOptions) ([]db.Conversation, error) {
	rows, err := h.fakeHistory.List(ctx, opt)
	if err != nil {
		return nil, err
	}
	limit := opt.Limit
	if limit <= 0 {
		limit = db.DefaultLimit
	}
	if limit > db.MaxLimit {
		limit = db.MaxLimit
	}
	if len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}

func TestMoltenListLimitAfterMerge(t *testing.T) {
	f := moltenFix(t)
	shared := moltentest.Native("both")
	shared.UpdatedAt = 10
	shared.CreatedAt = 10
	f.write(shared)
	f.write(moltentest.Archived("arch"))
	f.hist.list = []db.Conversation{
		{ID: "both", Title: "Old both", UpdatedAt: 1000},
		{ID: "arch", Title: "Archived", UpdatedAt: 900},
		{ID: "glass-keep", Title: "Keep", UpdatedAt: 800},
	}
	f.n.SetHistory(capHistory{fakeHistory: f.hist})
	res, err := call(t, f.n, "conversations.list", `{"limit":1}`)
	if err != nil {
		t.Fatal(err)
	}
	list := res.([]db.Conversation)
	if len(list) != 1 || list[0].ID != "glass-keep" || list[0].Source != "glass" {
		t.Fatalf("list %+v, want glass-keep; the shared id must not spend the only slot", list)
	}
	if f.hist.gotList.Limit != db.MaxLimit {
		t.Fatalf("old library scanned with limit %d, want %d", f.hist.gotList.Limit, db.MaxLimit)
	}
	if p := readPage(t, f.n, "both"); p.Source != "molten" {
		t.Fatalf("shared read source %q", p.Source)
	}
	wide, err := call(t, f.n, "conversations.list", `{"limit":10}`)
	if err != nil {
		t.Fatal(err)
	}
	rows := byID(wide.([]db.Conversation))
	if _, ok := rows["arch"]; ok {
		t.Fatal("archived session kept from the old library")
	}
	if rows["both"].Source != "molten" || rows["both"].UpdatedAt != 10 || rows["glass-keep"].Source != "glass" {
		t.Fatalf("rows %+v", rows)
	}
}

func TestMoltenListWorkspaceFollowsMolten(t *testing.T) {
	f := moltenFix(t)
	s := moltentest.Native("same")
	s.Workspace = "/work/molten"
	f.write(s)
	f.hist.list = []db.Conversation{
		{ID: "same", Title: "Old", UpdatedAt: 50, Workspace: "/work/glass"},
		{ID: "glass-only", Title: "Glass", UpdatedAt: 40, Workspace: "/work/glass"},
	}
	old, err := call(t, f.n, "conversations.list", `{"workspace":"/work/glass"}`)
	if err != nil {
		t.Fatal(err)
	}
	oldRows := byID(old.([]db.Conversation))
	if _, ok := oldRows["same"]; ok {
		t.Fatalf("old workspace kept the shared id: %+v", oldRows["same"])
	}
	if oldRows["glass-only"].Source != "glass" || oldRows["glass-only"].Workspace != "/work/glass" {
		t.Fatalf("glass row %+v", oldRows["glass-only"])
	}
	neu, err := call(t, f.n, "conversations.list", `{"workspace":"/work/molten"}`)
	if err != nil {
		t.Fatal(err)
	}
	row := byID(neu.([]db.Conversation))["same"]
	if row.Source != "molten" || row.Workspace != "/work/molten" || row.Title != "Native same" {
		t.Fatalf("molten workspace row %+v", row)
	}
	all := byID(cursorList(t, f.n))
	if all["same"].Source != "molten" || all["same"].Workspace != "/work/molten" {
		t.Fatalf("unfiltered row %+v", all["same"])
	}
	if all["glass-only"].Source != "glass" {
		t.Fatalf("unfiltered glass %+v", all["glass-only"])
	}
}

// cappedHistory is the old library with a 500-row page and a before cursor,
// newest first, the way db.List pages.
type cappedHistory struct {
	rows     []db.Conversation
	calls    int
	pages    int
	failFrom int
	failOnly bool
	failErr  error
	onList   func(db.ListOptions)
}

func (h *cappedHistory) List(_ context.Context, opt db.ListOptions) ([]db.Conversation, error) {
	h.calls++
	if h.onList != nil {
		h.onList(opt)
	}
	if opt.Only == nil {
		h.pages++
	}
	// failFrom counts workspace pages. An id lookup is not a later page.
	if (h.failOnly && opt.Only != nil) || (h.failFrom > 0 && opt.Only == nil && h.pages >= h.failFrom) {
		if h.failErr != nil {
			return nil, h.failErr
		}
		return nil, protocol.NewError(protocol.CodeUnavailable, "conversation history unavailable")
	}
	out := append([]db.Conversation(nil), h.rows...)
	if opt.Only != nil {
		keep := map[string]bool{}
		for _, id := range opt.Only {
			keep[id] = true
		}
		picked := make([]db.Conversation, 0, len(opt.Only))
		for _, c := range out {
			if keep[c.ID] {
				picked = append(picked, c)
			}
		}
		return picked, nil
	}
	if opt.Workspace != "" {
		picked := make([]db.Conversation, 0, len(out))
		for _, c := range out {
			if db.WorkspaceMatch(opt.Workspace, c.Workspace) {
				picked = append(picked, c)
			}
		}
		out = picked
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].UpdatedAt != out[j].UpdatedAt {
			return out[i].UpdatedAt > out[j].UpdatedAt
		}
		return out[i].ID < out[j].ID
	})
	if opt.BeforeID != "" {
		i := 0
		for i < len(out) {
			c := out[i]
			if c.UpdatedAt < opt.BeforeAt || (c.UpdatedAt == opt.BeforeAt && c.ID > opt.BeforeID) {
				break
			}
			i++
		}
		out = out[i:]
	}
	limit := opt.Limit
	if limit <= 0 {
		limit = db.DefaultLimit
	}
	if limit > db.MaxLimit {
		limit = db.MaxLimit
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (h *cappedHistory) Read(context.Context, string, db.ReadOptions) (db.Page, error) {
	return db.Page{}, nil
}

func TestMoltenListWorkspacePastMoved(t *testing.T) {
	f := moltenFix(t)
	hist := &cappedHistory{}
	for i := 0; i < db.MaxLimit; i++ {
		id := fmt.Sprintf("m%03d", i)
		at := int64(10_000 - i)
		moltentest.Write(f.t, f.root, moltentest.Session{
			ID: id, Title: "Moved", Workspace: "/work/other",
			CreatedAt: at, UpdatedAt: at, NoStore: true,
		})
		hist.rows = append(hist.rows, db.Conversation{ID: id, Title: "Old " + id, UpdatedAt: at, Workspace: "/work/glass"})
	}
	hist.rows = append(hist.rows, db.Conversation{ID: "keep", Title: "Keep", UpdatedAt: 1, Workspace: "/work/glass"})
	f.n.SetHistory(hist)
	res, err := call(t, f.n, "conversations.list", `{"limit":1,"workspace":"/work/glass"}`)
	if err != nil {
		t.Fatal(err)
	}
	list := res.([]db.Conversation)
	if len(list) != 1 || list[0].ID != "keep" || list[0].Source != "glass" || list[0].Workspace != "/work/glass" {
		t.Fatalf("list %+v", list)
	}
	if hist.calls < 2 {
		t.Fatalf("old library pages %d, want a second page after the moved rows", hist.calls)
	}
}

func TestMoltenListWorkspaceLegacyPageFailsBeforeLimit(t *testing.T) {
	f := moltenFix(t)
	hist := &cappedHistory{failFrom: 2}
	for i := 0; i < db.MaxLimit; i++ {
		id := fmt.Sprintf("m%03d", i)
		at := int64(10_000 - i)
		moltentest.Write(f.t, f.root, moltentest.Session{
			ID: id, Title: "Moved", Workspace: "/work/other",
			CreatedAt: at, UpdatedAt: at, NoStore: true,
		})
		hist.rows = append(hist.rows, db.Conversation{ID: id, Title: "Old " + id, UpdatedAt: at, Workspace: "/work/glass"})
	}
	hist.rows = append(hist.rows, db.Conversation{ID: "keep", Title: "Keep", UpdatedAt: 1, Workspace: "/work/glass"})
	f.n.SetHistory(hist)
	_, err := call(t, f.n, "conversations.list", `{"limit":1,"workspace":"/work/glass"}`)
	if code(err) != protocol.CodeUnavailable {
		t.Fatalf("want unavailable after page failure before limit, got %v", err)
	}
}

func TestMoltenListWorkspaceLegacyPageFailsAfterLimit(t *testing.T) {
	f := moltenFix(t)
	f.write(moltentest.Session{ID: "mol1", Title: "Molten", Workspace: "/work/glass", CreatedAt: 5000, UpdatedAt: 5000})
	hist := &cappedHistory{failFrom: 2}
	for i := 0; i < db.MaxLimit; i++ {
		id := fmt.Sprintf("m%03d", i)
		at := int64(10_000 - i)
		moltentest.Write(f.t, f.root, moltentest.Session{
			ID: id, Title: "Moved", Workspace: "/work/other",
			CreatedAt: at, UpdatedAt: at, NoStore: true,
		})
		hist.rows = append(hist.rows, db.Conversation{ID: id, Title: "Old " + id, UpdatedAt: at, Workspace: "/work/glass"})
	}
	f.n.SetHistory(hist)
	_, err := call(t, f.n, "conversations.list", `{"limit":1,"workspace":"/work/glass"}`)
	if code(err) != protocol.CodeUnavailable {
		t.Fatalf("want unavailable when the filled row is still older than the cursor, got %v", err)
	}
}

func TestMoltenListWorkspaceLegacyPageStableFill(t *testing.T) {
	f := moltenFix(t)
	f.write(moltentest.Session{ID: "mol1", Title: "Molten", Workspace: "/work/glass", CreatedAt: 20_000, UpdatedAt: 20_000})
	hist := &cappedHistory{failFrom: 2}
	for i := 0; i < db.MaxLimit; i++ {
		id := fmt.Sprintf("m%03d", i)
		at := int64(10_000 - i)
		moltentest.Write(f.t, f.root, moltentest.Session{
			ID: id, Title: "Moved", Workspace: "/work/other",
			CreatedAt: at, UpdatedAt: at, NoStore: true,
		})
		hist.rows = append(hist.rows, db.Conversation{ID: id, Title: "Old " + id, UpdatedAt: at, Workspace: "/work/glass"})
	}
	f.n.SetHistory(hist)
	res, err := call(t, f.n, "conversations.list", `{"limit":1,"workspace":"/work/glass"}`)
	if err != nil {
		t.Fatal(err)
	}
	list := res.([]db.Conversation)
	if len(list) != 1 || list[0].ID != "mol1" || list[0].Source != "molten" {
		t.Fatalf("list %+v", list)
	}
	if hist.pages != 1 {
		t.Fatalf("pages %d, want one page once the top is stable", hist.pages)
	}
}

func TestMoltenListPageCounterpartUnavailable(t *testing.T) {
	f := moltenFix(t)
	hist := &cappedHistory{rows: []db.Conversation{{ID: "g1", Title: "Glass", UpdatedAt: 100, Workspace: "/work/glass"}}}
	hist.onList = func(opt db.ListOptions) {
		if opt.Only != nil {
			return
		}
		sess := filepath.Join(f.root, "sessions")
		if err := os.RemoveAll(sess); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(sess, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f.n.SetHistory(hist)
	_, err := call(t, f.n, "conversations.list", `{"limit":1,"workspace":"/work/glass"}`)
	if code(err) != protocol.CodeUnavailable {
		t.Fatalf("want unavailable when the other library cannot be read back, got %v", err)
	}
}

func TestMoltenListLegacyCounterpartUnavailable(t *testing.T) {
	f := moltenFix(t)
	f.write(moltentest.Session{ID: "mol1", Title: "Molten", Workspace: "/work/glass", CreatedAt: 50, UpdatedAt: 50})
	hist := &cappedHistory{
		failOnly: true,
		failErr:  errors.New("old library lookup failed"),
		rows:     []db.Conversation{{ID: "g1", Title: "Glass", UpdatedAt: 100, Workspace: "/work/glass"}},
	}
	f.n.SetHistory(hist)
	_, err := call(t, f.n, "conversations.list", `{"limit":2,"workspace":"/work/glass"}`)
	if code(err) != protocol.CodeUnavailable {
		t.Fatalf("want unavailable when the old library cannot fill in the other side, got %v", err)
	}
}

func TestMoltenListWorkspaceTruncatedAtCap(t *testing.T) {
	f := moltenFix(t)
	f.write(moltentest.Session{ID: "old", Title: "Old", Workspace: "/work/glass", CreatedAt: 1, UpdatedAt: 1})
	hist := &cappedHistory{}
	for i := 0; i < legacyListPages*db.MaxLimit; i++ {
		id := fmt.Sprintf("m%04d", i)
		at := int64(20_000 - i)
		moltentest.Write(f.t, f.root, moltentest.Session{
			ID: id, Title: "Moved", Workspace: "/work/other",
			CreatedAt: at, UpdatedAt: at, NoStore: true,
		})
		hist.rows = append(hist.rows, db.Conversation{ID: id, Title: "Old " + id, UpdatedAt: at, Workspace: "/work/glass"})
	}
	hist.rows = append(hist.rows, db.Conversation{ID: "keep", Title: "Keep", UpdatedAt: 2, Workspace: "/work/glass"})
	f.n.SetHistory(hist)
	res, err := call(t, f.n, "conversations.list", `{"limit":1,"workspace":"/work/glass"}`)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := res.(conversationList)
	if !ok || !got.Truncated {
		t.Fatalf("result %#v, want a truncated list", res)
	}
	for _, c := range got.Conversations {
		if c.ID == "keep" {
			t.Fatal("a row past the cap was listed")
		}
	}
}

func TestMoltenEmptyVersionRecognizesAndLists(t *testing.T) {
	f := moltenFix(t, func(c *config.Node) { c.Cursor.Version = "" })
	f.cur.setVersion("")
	f.cur.run(true)
	f.write(moltentest.Native("m1"))
	f.hist.list = []db.Conversation{{ID: "g1", Title: "Glass", UpdatedAt: 1}}
	f.step()
	st := status(t, f.n)
	if st.Surface != string(molten.SurfaceMolten) || st.Molten.Reason == string(molten.ReasonNoSpec) {
		t.Fatalf("status surface %q molten %+v", st.Surface, st.Molten)
	}
	rows := byID(cursorList(t, f.n))
	if rows["m1"].Source != "molten" || rows["g1"].Source != "glass" {
		t.Fatalf("rows %+v", rows)
	}
}

func TestMoltenRegisterMoltenServesNode(t *testing.T) {
	const ver = "0.0.1-fake"
	if adapters.MoltenBundleFor(ver) == nil {
		base := moltenspec.Spec()
		surface := *base.Surface
		surface.RendererArgs = []string{"--fake-molten-marker"}
		bundle := base
		bundle.Surface = &surface
		adapters.RegisterMolten(ver, func() adapters.Bundle { return bundle })
	}
	f := moltenFix(t, func(c *config.Node) { c.Cursor.Version = ver })
	f.cur.run(false)
	f.cur.mu.Lock()
	f.cur.kids = append(f.cur.kids, launch.ProcInfo{PID: 9, PPID: f.cur.main.PID, CmdLine: "Cursor Helper --type=renderer --fake-molten-marker"})
	f.cur.mu.Unlock()
	f.write(moltentest.Native("m1"))
	f.hist.list = []db.Conversation{{ID: "g1", Title: "Glass", UpdatedAt: 1}}
	f.step()
	if f.n.moltenSurface() != molten.SurfaceMolten {
		t.Fatalf("surface %s", f.n.moltenSurface())
	}
	rows := byID(cursorList(t, f.n))
	if rows["m1"].Source != "molten" || rows["g1"].Source != "glass" {
		t.Fatalf("rows %+v", rows)
	}
	if adapters.MoltenFor("3.32.24") != nil {
		t.Fatal("a version with no registration gained a bundle")
	}
}

func TestMoltenStatusGenerating(t *testing.T) {
	f := moltenFix(t)
	d := f.daemon()
	f.cur.run(true)
	l, e := moltenspec.Spec().List, moltenspec.Spec().Enums
	onSessions(d, daemonRow("sub1", e.SessionRunning, l.RunningTurn, "t-sub", l.Parent, map[string]any{"parentSessionId": "mol1"}))
	f.write(moltentest.Native("sub1"))
	f.step()
	st := status(t, f.n)
	if st.Generating || st.Hosts[hostCursor].Generating != 0 {
		t.Fatalf("hidden child: generating %v hosts %+v", st.Generating, st.Hosts[hostCursor])
	}
	if _, ok := byID(cursorList(t, f.n))["sub1"]; ok {
		t.Fatal("a child session was listed")
	}

	onSessions(d, daemonRow("mol1", e.SessionRunning, l.RunningTurn, "t-run"))
	f.write(moltentest.Native("mol1"))
	f.step()
	st = status(t, f.n)
	row := byID(cursorList(t, f.n))["mol1"]
	if !st.Generating || st.Hosts[hostCursor].Generating != 1 || !row.Generating {
		t.Fatalf("running: status %v hosts %+v row %+v", st.Generating, st.Hosts[hostCursor], row)
	}

	onSessions(d, daemonRow("mol1", e.SessionAwaitingInput, l.RunningTurn, "t-ask"))
	f.step()
	st = status(t, f.n)
	row = byID(cursorList(t, f.n))["mol1"]
	if st.Generating || st.Hosts[hostCursor].Generating != 0 || row.Generating {
		t.Fatalf("awaiting: status %v hosts %+v row %+v", st.Generating, st.Hosts[hostCursor], row)
	}

	onSessions(d, daemonRow("mol1", e.SessionIdle))
	f.step()
	st = status(t, f.n)
	row = byID(cursorList(t, f.n))["mol1"]
	if st.Generating || st.Hosts[hostCursor].Generating != 0 || row.Generating {
		t.Fatalf("idle: status %v hosts %+v row %+v", st.Generating, st.Hosts[hostCursor], row)
	}
}

func TestMoltenReadUnsearchableSessions(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("a mode of 000 needs a non-root Unix user")
	}
	f := moltenFix(t)
	f.cur.run(true)
	f.hist.page = db.Page{Bubbles: []db.Bubble{{ID: "g1", RowID: 1, Role: "assistant", Text: "glass fallback"}}}
	f.step()
	plain := readPage(t, f.n, "leg1")
	if f.n.owned("leg1") || plain.Source != "glass" || plain.Partial || !strings.Contains(pageText(plain), "glass fallback") {
		t.Fatalf("missing directory %+v owned %v", plain, f.n.owned("leg1"))
	}

	sessions := filepath.Join(f.root, "sessions")
	if err := os.Chmod(sessions, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(sessions, 0o700) })
	b, root := f.n.moltenLibrary()
	if !f.n.owned("mol1") || moltenHas(b, root, "mol1") {
		t.Fatalf("owned %v moltenHas %v", f.n.owned("mol1"), moltenHas(b, root, "mol1"))
	}
	got := readPage(t, f.n, "mol1")
	if got.Source != "glass" || !got.Partial || !strings.Contains(pageText(got), "glass fallback") {
		t.Fatalf("unsearchable %+v %s", got, pageText(got))
	}
}

func TestMoltenReadSkipsTruncatedRoots(t *testing.T) {
	home, spec := moltenHome(t)
	root := selectedRoot(home, spec)
	parent := filepath.Dir(root)
	base := filepath.Base(root)
	if err := os.MkdirAll(filepath.Join(root, spec.Root.Sessions), 0o700); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 70; i++ {
		if err := os.MkdirAll(filepath.Join(parent, fmt.Sprintf("%s-%02d", base, i)), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	n := moltenBridge(t, home, Options{})
	const id = "glassTrunc"
	n.SetHistory(&fakeHistory{page: db.Page{Bubbles: []db.Bubble{{ID: "g1", RowID: 1, Role: "user", Text: "full glass page"}}}})
	hit, why := n.ownReason(id)
	if !hit || why != ownTrunc {
		t.Fatalf("owned %v why %v", hit, why)
	}
	page := readPage(t, n, id)
	if page.Source != "glass" || page.Partial || !strings.Contains(pageText(page), "full glass page") {
		t.Fatalf("read %+v %s", page, pageText(page))
	}
	fb := dialCursor(t, n, 1, true)
	enqueueText(t, n, id, "stay")
	if out := stopHook(t, n, id, "completed", "g1"); out != "{}" || queueTexts(t, n, id) != "stay" {
		t.Fatalf("write %s queue %q", out, queueTexts(t, n, id))
	}
	n.tryDispatch(id, "idle")
	if ops := fb.opList(); len(ops) != 0 {
		t.Fatalf("bridge ops %v", ops)
	}
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		return
	}
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(root, 0o700) })
	if n.moltenRootReason() != molten.ReasonPeer {
		t.Fatalf("root %s", n.moltenRootReason())
	}
	hit, why = n.ownReason(id)
	if !hit || why != ownTrunc {
		t.Fatalf("peer trunc owned %v why %v", hit, why)
	}
	if err := readPageErr(t, n, id); code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), string(molten.ReasonPeer)) {
		t.Fatalf("peer trunc read %v", err)
	}
}

func TestMoltenQueueCursorItemsWhenUnreadable(t *testing.T) {
	t.Run("peer", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Getuid() == 0 {
			t.Skip("daemon root mode checks need a non-root Unix user")
		}
		f, d := moltenReady(t)
		s := moltenspec.Spec()
		onSessions(d, daemonRow("mol1", s.Enums.SessionIdle, s.List.QueuedTurns, []string{"z-turn", "a-turn"}))
		f.step()
		if err := os.Chmod(f.root, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(f.root, 0o700) })
		f.n.mx.ctl.mu.Lock()
		cached := append([]string(nil), f.n.mx.ctl.sess["mol1"].queuedIDs...)
		reader := f.n.mx.ctl.reader
		f.n.mx.ctl.mu.Unlock()
		if len(cached) != 2 || cached[0] != "z-turn" || cached[1] != "a-turn" {
			t.Fatalf("cache %v", cached)
		}
		view := queueCursor(t, f.n, "mol1")
		if view.CursorItems == nil || len(*view.CursorItems) != 0 {
			t.Fatalf("cursor_items %+v", view.CursorItems)
		}
		f.n.mx.ctl.mu.Lock()
		after := append([]string(nil), f.n.mx.ctl.sess["mol1"].queuedIDs...)
		opened := f.n.mx.ctl.reader != nil && f.n.mx.ctl.reader != reader
		f.n.mx.ctl.mu.Unlock()
		if len(after) != 2 || after[0] != "z-turn" || opened {
			t.Fatalf("cache %v opened %v", after, opened)
		}
	})
	t.Run("daemon-missing", func(t *testing.T) {
		f := moltenFix(t)
		f.cur.run(true)
		f.write(moltentest.Native("mol1"))
		f.step()
		view := queueCursor(t, f.n, "mol1")
		if view.CursorItems == nil || len(*view.CursorItems) != 0 {
			t.Fatalf("cursor_items %+v", view.CursorItems)
		}
		f.n.mx.ctl.mu.Lock()
		opened := f.n.mx.ctl.reader != nil
		f.n.mx.ctl.mu.Unlock()
		if opened {
			t.Fatal("queue.list opened the session library")
		}
	})
	t.Run("off", func(t *testing.T) {
		off := false
		f := moltenFix(t, func(c *config.Node) { c.Cursor.Molten = &off })
		f.write(moltentest.Native("mol1"))
		f.step()
		if !f.n.owned("mol1") {
			t.Fatal("owned")
		}
		view := queueCursor(t, f.n, "mol1")
		if view.CursorItems == nil || len(*view.CursorItems) != 0 {
			t.Fatalf("cursor_items %+v", view.CursorItems)
		}
		f.n.mx.ctl.mu.Lock()
		opened := f.n.mx.ctl.reader != nil
		f.n.mx.ctl.mu.Unlock()
		if opened {
			t.Fatal("queue.list opened the session library with the switch off")
		}
	})
}

func TestMoltenPeerRootPromotesDaemonReasons(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("daemon root mode checks need a non-root Unix user")
	}
	t.Run("handshake", func(t *testing.T) {
		f := moltenFix(t)
		d := f.daemon()
		h := d.Profile.Handshake
		d.On(rpc.GetDaemonInfo(), func(rpctest.Call) rpctest.Reply {
			return rpctest.Reply{Body: map[string]any{h.RespRevision: "2", h.RespPID: d.Info().PID, h.RespLocalLoop: true}}
		})
		f.cur.run(true)
		f.step()
		if st := status(t, f.n); st.Molten.Reason != string(molten.ReasonHandshake) || st.Molten.Root != "" {
			t.Fatalf("before %+v", st.Molten)
		}
		if err := os.Chmod(f.root, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(f.root, 0o700) })
		st := status(t, f.n)
		if st.Molten.Reason != string(molten.ReasonPeer) || st.Molten.Root != string(molten.ReasonPeer) || st.Molten.Control {
			t.Fatalf("after %+v", st.Molten)
		}
	})
	t.Run("version", func(t *testing.T) {
		f := moltenFix(t)
		d := f.daemon()
		d.SetInfo(func(i *rpctest.Info) { i.Version = "3.32.24" })
		f.cur.run(true)
		f.step()
		if st := status(t, f.n); st.Molten.Reason != string(molten.ReasonVersion) || st.Molten.Root != "" {
			t.Fatalf("before %+v", st.Molten)
		}
		if err := os.Chmod(f.root, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(f.root, 0o700) })
		st := status(t, f.n)
		if st.Molten.Reason != string(molten.ReasonPeer) || st.Molten.Root != string(molten.ReasonPeer) || st.Molten.Control {
			t.Fatalf("after %+v", st.Molten)
		}
	})
	t.Run("stale-log", func(t *testing.T) {
		f := moltenFix(t)
		f.daemon()
		f.write(moltentest.Native("mol1"))
		f.cur.stop()
		f.mainLog(logOpensMolten)
		f.step()
		if st := status(t, f.n); st.Molten.Reason != string(molten.ReasonStaleLog) {
			t.Fatalf("before %+v", st.Molten)
		}
		if err := os.Chmod(f.root, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(f.root, 0o700) })
		st := status(t, f.n)
		if st.Molten.Reason != string(molten.ReasonStaleLog) || st.Molten.Root != string(molten.ReasonPeer) || st.Molten.Control {
			t.Fatalf("after %+v", st.Molten)
		}
	})
}

func TestMoltenStatusOmitsRootWithoutAdmission(t *testing.T) {
	t.Run("off", func(t *testing.T) {
		off := false
		f := moltenFix(t, func(c *config.Node) { c.Cursor.Molten = &off })
		if err := os.Chmod(f.root, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(f.root, 0o700) })
		f.step()
		st := status(t, f.n)
		if st.Molten.Reason != string(molten.ReasonOff) || st.Molten.Root != "" || st.Molten.Control {
			t.Fatalf("%+v", st.Molten)
		}
	})
	t.Run("no-spec", func(t *testing.T) {
		f := moltenFix(t, func(c *config.Node) { c.Cursor.Version = "3.32.24" })
		if err := os.Chmod(f.root, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(f.root, 0o700) })
		f.step()
		st := status(t, f.n)
		if st.Molten.Reason != string(molten.ReasonNoSpec) || st.Molten.Root != "" || st.Molten.Control {
			t.Fatalf("%+v", st.Molten)
		}
	})
}
