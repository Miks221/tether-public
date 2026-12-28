package node

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/codex"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/protocol"
)

const (
	codexIdle = "01a16775-84f9-7a83-af18-175b9af4bd26"
	codexBusy = "01a16778-9f51-7eb1-9271-11fc10ab2809"
	codexNew  = "01a16779-0000-7000-8000-000000000003"
)

func codexEvent(typ, extra string) string {
	return `{"timestamp":"2026-10-23T06:31:58.271Z","type":"event_msg","payload":{"type":"` + typ + `"` + extra + `}}`
}

// codexTestHome writes a Codex home with an idle and a generating thread.
func codexTestHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	user := codexEvent("item_completed", `,"completed_at_ms":1,"item":{"type":"UserMessage","id":"u1","content":[{"type":"text","text":"hi"}]}`)
	agent := codexEvent("item_completed", `,"completed_at_ms":2,"item":{"type":"AgentMessage","id":"m1","content":[{"type":"Text","text":"hello"}]}`)
	files := map[string][]string{
		"idle.jsonl": {codexEvent("task_started", `,"turn_id":"t1"`), user, agent, codexEvent("task_complete", `,"turn_id":"t1"`)},
		"busy.jsonl": {codexEvent("task_started", `,"turn_id":"t9"`), user},
	}
	sessions := filepath.Join(home, "sessions")
	if err := os.MkdirAll(sessions, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, lines := range files {
		if err := os.WriteFile(filepath.Join(sessions, name), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	pool, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(home, "state_5.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	now := time.Now().UnixMilli()
	for _, s := range []string{
		`CREATE TABLE threads (id TEXT PRIMARY KEY, rollout_path TEXT, updated_at INTEGER, source TEXT, cwd TEXT, title TEXT,
			archived INTEGER, updated_at_ms INTEGER, thread_source TEXT, preview TEXT, name TEXT)`,
	} {
		if _, err := pool.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range []struct {
		id, file string
		at       int64
	}{{codexIdle, "idle.jsonl", now - 1000}, {codexBusy, "busy.jsonl", now}} {
		if _, err := pool.Exec(`INSERT INTO threads VALUES (?, ?, 0, 'vscode', ?, 'title', 0, ?, 'user', '', '')`,
			r.id, filepath.Join(sessions, r.file), home, r.at); err != nil {
			t.Fatal(err)
		}
	}
	return home
}

func newCodexNode(t *testing.T, home string) *Node {
	t.Helper()
	cfg := testConfig(t)
	cfg.Codex.Home = home
	cfg.Codex.Executable = filepath.Join(t.TempDir(), "no-codex")
	n, err := New(cfg, Options{Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Close)
	return n
}

func doCodex(t *testing.T, n *Node, action string, args any) (json.RawMessage, error) {
	t.Helper()
	raw, _ := json.Marshal(args)
	res, err := n.Do(context.Background(), Caller{}, action, raw)
	if err != nil {
		return nil, err
	}
	out, _ := json.Marshal(res)
	return out, nil
}

func wantCode(t *testing.T, err error, code, text string) {
	t.Helper()
	var pe *protocol.Error
	if !errors.As(err, &pe) || pe.Code != code || !strings.Contains(pe.Message, text) {
		t.Fatalf("want %s %q, got %v", code, text, err)
	}
}

func TestCodexReadReceipts(t *testing.T) {
	home := codexTestHome(t)
	writer, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(home, "state_5.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := writer.Exec(statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TABLE thread_read_receipts(thread_id TEXT PRIMARY KEY, first_unread_turn TEXT, revision TEXT NOT NULL, last_published_turn TEXT)`)
	exec(`UPDATE threads SET updated_at_ms = 1000`)
	exec(`INSERT INTO thread_read_receipts VALUES (?, 'turn-1', '1', 'turn-1')`, codexIdle)
	node := newCodexNode(t, home)
	sub := node.Hub.Subscribe(16)
	check := func(want string) {
		t.Helper()
		raw, err := doCodex(t, node, "codex.conversations.list", map[string]any{})
		var rows []map[string]json.RawMessage
		if err != nil || json.Unmarshal(raw, &rows) != nil || len(rows) != 2 {
			t.Fatalf("list: %s %v", raw, err)
		}
		for _, row := range rows {
			expected := ""
			if string(row["id"]) == `"`+codexIdle+`"` {
				expected = want
			}
			if string(row["unread"]) != expected || string(row["updated_at"]) != "1000" {
				t.Fatalf("receipt: %s, expected %q", raw, expected)
			}
		}
	}
	tick := func(changed bool) {
		t.Helper()
		node.codexTick(t.Context())
		for {
			select {
			case event := <-sub.Events():
				if event.Type == protocol.EventHostsChanged {
					continue
				}
				if !changed || event.Type != protocol.EventConversationsChanged || string(event.Data) != `{"host":"codex","ids":[],"receipts":true}` {
					t.Fatalf("unexpected event: %s %s", event.Type, event.Data)
				}
				changed = false
			default:
				if changed {
					t.Fatal("missing receipt refresh")
				}
				return
			}
		}
	}
	check("true")
	tick(false)
	exec(`UPDATE thread_read_receipts SET first_unread_turn = NULL, revision = '2'`)
	check("false")
	tick(true)
	tick(false)
	exec(`UPDATE thread_read_receipts SET revision = '3'`)
	exec(`INSERT INTO thread_read_receipts VALUES (?, 'hidden', '4', 'hidden')`, codexNew)
	tick(false)
	exec(`DELETE FROM thread_read_receipts WHERE thread_id = ?`, codexIdle)
	tick(true)
	check("")
	exec(`INSERT INTO thread_read_receipts VALUES (?, 'turn-2', '5', 'turn-2')`, codexIdle)
	tick(true)
	check("true")
	exec(`ALTER TABLE thread_read_receipts RENAME TO unavailable`)
	check("true")
	tick(false)
	exec(`UPDATE unavailable SET first_unread_turn = NULL WHERE thread_id = ?`, codexIdle)
	exec(`ALTER TABLE unavailable RENAME TO thread_read_receipts`)
	tick(true)
	check("false")
}

func TestCodexListReadAndBusy(t *testing.T) {
	home := codexTestHome(t)
	n := newCodexNode(t, home)
	sub := n.Hub.Subscribe(16)
	sub.Watch(codexBusy, true)
	n.codexTick(context.Background())
	if ev := next(t, sub); ev.Type != protocol.EventConversation || ev.Conversation != codexBusy || !strings.Contains(string(ev.Data), `"generating":true`) {
		t.Fatalf("first event %s %s", ev.Type, ev.Data)
	}
	if ev := next(t, sub); ev.Type != protocol.EventConversationsChanged || !strings.Contains(string(ev.Data), `"host":"codex"`) {
		t.Fatalf("second event %s %s", ev.Type, ev.Data)
	}

	res, err := doCodex(t, n, "codex.conversations.list", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	var list []db.Conversation
	_ = json.Unmarshal(res, &list)
	if len(list) != 2 || list[0].ID != codexBusy || !list[0].Generating || list[1].Generating || list[1].Workspace != home || list[1].Unread != nil {
		t.Fatalf("list %s", res)
	}
	res, err = doCodex(t, n, "codex.conversation.read", map[string]any{"id": codexIdle})
	if err != nil {
		t.Fatal(err)
	}
	var page db.Page
	_ = json.Unmarshal(res, &page)
	if len(page.Bubbles) != 2 || page.Bubbles[1].Text != "hello" || page.NextAfterRowID != 3 {
		t.Fatalf("read %s", res)
	}
	res, err = doCodex(t, n, "codex.conversation.send", map[string]any{"id": codexBusy, "text": "more"})
	if err != nil || !strings.Contains(string(res), `"queued":true`) || !strings.Contains(string(res), `"position":1`) {
		t.Fatalf("send while busy: %s %v", res, err)
	}
	_, err = doCodex(t, n, "codex.conversation.send", map[string]any{"id": "nope", "text": "x"})
	wantCode(t, err, protocol.CodeBadRequest, "invalid")
	_, err = doCodex(t, n, "codex.conversation.send", map[string]any{"id": codexIdle, "text": " "})
	wantCode(t, err, protocol.CodeBadRequest, "non-empty")
	_, err = doCodex(t, n, "codex.conversation.new", map[string]any{"workspace": "relative", "prompt": "x"})
	wantCode(t, err, protocol.CodeBadRequest, "workspace")
}

type fakeFirstTurn struct {
	id   string
	done chan struct{}
	mu   sync.Mutex
	err  error
	stop int
}

func (f *fakeFirstTurn) ThreadID() string      { return f.id }
func (f *fakeFirstTurn) TurnID() string        { return "fixture-turn" }
func (f *fakeFirstTurn) Done() <-chan struct{} { return f.done }
func (f *fakeFirstTurn) Result() (int, error)  { return 2, f.err }
func (f *fakeFirstTurn) Interrupt(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stop++
	return nil
}

func TestCodexNewHandsOffAfterFirstTurn(t *testing.T) {
	home := codexTestHome(t)
	n := newCodexNode(t, home)
	ft := &fakeFirstTurn{id: codexNew, done: make(chan struct{})}
	var gotCwd, gotText string
	var gotOpt codex.TurnOptions
	var inBeforeTurn bool
	restoreStart := startFirstTurn
	startFirstTurn = func(_ context.Context, _ codex.Paths, cwd, text string, opt codex.TurnOptions, created func(string)) (firstTurn, error) {
		gotCwd, gotText, gotOpt = cwd, text, opt
		created(codexNew)
		_, inBeforeTurn = n.codexFirst(codexNew)
		return ft, nil
	}
	opened := make(chan string, 1)
	restoreOpen := codex.OpenThread
	codex.OpenThread = func(id string) error { opened <- id; return nil }
	t.Cleanup(func() { startFirstTurn, codex.OpenThread = restoreStart, restoreOpen })

	user := t.TempDir()
	t.Setenv("HOME", user)
	t.Setenv("USERPROFILE", user)
	refused := []string{home, filepath.Join(home, "sessions"), filepath.Dir(n.cfg.Paths.State), filepath.Join(home, "nope"), user, filepath.Dir(user)}
	for _, d := range []string{".ssh", filepath.Join(".config", "other"), filepath.Join("Library", "LaunchAgents"), filepath.Join("AppData", "Roaming", "Startup"),
		filepath.Join("go", "bin"), filepath.Join("Documents", "PowerShell")} {
		p := filepath.Join(user, d)
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
		refused = append(refused, p)
	}
	t.Setenv("PATH", filepath.Join(user, "go", "bin"))
	refused = append(refused, filepath.Join(user, "go"), filepath.Join(user, "Documents"))
	if runtime.GOOS != "linux" { // case-blind file systems
		refused = append(refused, strings.ToUpper(filepath.Join(user, ".ssh")), strings.ToUpper(user))
	}
	if link := filepath.Join(t.TempDir(), "link"); os.Symlink(filepath.Join(user, ".ssh"), link) == nil {
		refused = append(refused, link)
	}
	junction := func(target string) string { // "" where there are none
		link := filepath.Join(t.TempDir(), "junction")
		if runtime.GOOS != "windows" || exec.Command("cmd", "/c", "mklink", "/J", link, target).Run() != nil {
			return ""
		}
		return link
	}
	if j := junction(filepath.Join(user, "AppData", "Roaming", "Startup")); j != "" {
		_, err := doCodex(t, n, "codex.conversation.new", map[string]any{"workspace": j, "prompt": "x"})
		wantCode(t, err, protocol.CodeBadRequest, "project folder")
	}
	for _, ws := range refused {
		_, err := doCodex(t, n, "codex.conversation.new", map[string]any{"workspace": ws, "prompt": "x"})
		wantCode(t, err, protocol.CodeBadRequest, "workspace")
	}
	inHome := filepath.Join(user, "src", "proj")
	if err := os.MkdirAll(inHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := n.codexWorkspace(inHome); err != nil {
		t.Fatalf("a project in the home folder refused: %v", err)
	}
	if j := junction(filepath.Join(user, "src")); j != "" {
		if _, err := n.codexWorkspace(filepath.Join(j, "proj")); err != nil {
			t.Fatalf("a project below a junction refused: %v", err)
		}
	}
	_, err := doCodex(t, n, "codex.conversations.list", map[string]any{"workspace": `\\attacker\share`})
	wantCode(t, err, protocol.CodeBadRequest, "local")

	sub := n.Hub.Subscribe(16)
	sub.Watch(codexNew, true)
	project, ask := t.TempDir(), ""
	if project, err = filepath.EvalSymlinks(project); err != nil {
		t.Fatal(err)
	}
	ask = project
	if link := filepath.Join(t.TempDir(), "proj-link"); os.Symlink(project, link) == nil {
		ask = link // the first turn runs in the folder checked, not in what the link names later
	}
	_, err = doCodex(t, n, "codex.conversation.new", map[string]any{"workspace": ask, "prompt": "x", "model": "GPT 6; rm"})
	wantCode(t, err, protocol.CodeBadRequest, "model must")
	_, err = doCodex(t, n, "codex.conversation.new", map[string]any{"workspace": ask, "prompt": "x", "effort": "max!"})
	wantCode(t, err, protocol.CodeBadRequest, "effort is")
	res, err := doCodex(t, n, "codex.conversation.new", map[string]any{"workspace": ask, "prompt": "build it", "model": "gpt-6-astra", "effort": "high"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(res), codexNew) || gotCwd != project || gotText != "build it" || !inBeforeTurn {
		t.Fatalf("new: %s cwd=%q text=%q registered before the turn=%v", res, gotCwd, gotText, inBeforeTurn)
	}
	if gotOpt.Model != "gpt-6-astra" || gotOpt.Effort != "high" || len(gotOpt.Images) != 0 {
		t.Fatalf("model and effort not passed: %+v", gotOpt)
	}
	if ev := next(t, sub); ev.Type != protocol.EventConversationsChanged {
		t.Fatalf("event %s", ev.Type)
	}
	// the first turn works, and the count of Codex's working conversations says so
	if ev := next(t, sub); ev.Type != protocol.EventConversation || !strings.Contains(string(ev.Data), `"activity":{"kind":"working"}`) {
		t.Fatalf("activity %s %s", ev.Type, ev.Data)
	}
	if ev := next(t, sub); ev.Type != protocol.EventHostsChanged || !strings.Contains(string(ev.Data), `"codex":{"generating":1,"asking":0}`) {
		t.Fatalf("hosts %s %s", ev.Type, ev.Data)
	}
	res, err = doCodex(t, n, "codex.conversation.send", map[string]any{"id": codexNew, "text": "next"})
	if err != nil || !strings.Contains(string(res), `"queued":true`) {
		t.Fatalf("send during the first turn: %s %v", res, err)
	}
	if ev := next(t, sub); ev.Type != protocol.EventQueueChanged {
		t.Fatalf("event %s %s", ev.Type, ev.Data)
	}
	if _, err := doCodex(t, n, "codex.conversation.interrupt", map[string]any{"id": codexNew}); err != nil || ft.stop != 1 {
		t.Fatalf("interrupt: %v stop=%d", err, ft.stop)
	}
	close(ft.done)
	select {
	case id := <-opened:
		if id != codexNew {
			t.Fatalf("opened %s", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("conversation not handed to the desktop app")
	}
	ev := next(t, sub)
	for ev.Type == protocol.EventQueueChanged {
		ev = next(t, sub)
	}
	if ev.Type != protocol.EventConversation || !strings.Contains(string(ev.Data), `"handed_off"`) || !strings.Contains(string(ev.Data), `"refused_approvals":2`) {
		t.Fatalf("hand-off event %s", ev.Data)
	}
	if _, in := n.codexFirst(codexNew); in || n.codex.slots != 0 {
		t.Fatalf("first turn still registered (slots %d)", n.codex.slots)
	}
}

func TestCodexDisabledAndMissing(t *testing.T) {
	cfg := testConfig(t)
	cfg.Codex.Disabled = true
	n, err := New(cfg, Options{Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	_, err = doCodex(t, n, "codex.conversations.list", map[string]any{})
	wantCode(t, err, protocol.CodeUnsupported, "disabled")

	m := newCodexNode(t, filepath.Join(t.TempDir(), "none"))
	_, err = doCodex(t, m, "codex.conversations.list", map[string]any{})
	wantCode(t, err, protocol.CodeUnavailable, "has not run")
	res, err := doCodex(t, m, "codex.status", map[string]any{})
	if err != nil || !strings.Contains(string(res), `"installed":false`) {
		t.Fatalf("status %s %v", res, err)
	}
}
