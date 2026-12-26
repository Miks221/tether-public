package node

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/cursorhold"
	"github.com/Miks221/tether-public/internal/protocol"
)

// writeStateDB makes a state.vscdb with one conversation at path.
func writeStateDB(t *testing.T, path, id string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	h, err := sql.Open("sqlite", db.WriteDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	composer, _ := json.Marshal(map[string]any{"composerId": id, "name": "T", "lastUpdatedAt": 1700000000000,
		"fullConversationHeadersOnly": []map[string]any{{"bubbleId": "b1", "type": 1}}})
	bubble, _ := json.Marshal(map[string]any{"bubbleId": "b1", "type": 1, "text": "hi"})
	for _, q := range []string{
		`CREATE TABLE cursorDiskKV (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)`,
		`CREATE TABLE ItemTable (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)`,
	} {
		if _, err := h.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.Exec(`INSERT INTO cursorDiskKV VALUES (?, ?), (?, ?)`, "composerData:"+id, string(composer), "bubbleId:"+id+":b1", string(bubble)); err != nil {
		t.Fatal(err)
	}
}

type holdClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *holdClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *holdClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newHoldNode(t *testing.T, cfg config.Node, clock *holdClock) (*Node, *syncBuffer) {
	t.Helper()
	logs := &syncBuffer{}
	n, err := New(cfg, Options{Version: "test", Logger: slog.New(slog.NewJSONHandler(logs, nil)), Now: clock.now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Close)
	return n, logs
}

const conv1 = "11111111-1111-4111-8111-111111111111"

// TestCursorHoldClosesHistoryAndRefusesIt: a hold closes the reader the node
// opened, refuses every history read and the actions that would start
// Cursor or touch its database, persists across a node restart, and ends
// on release or on time, after which the history opens again.
func TestCursorHoldClosesHistoryAndRefusesIt(t *testing.T) {
	cfg := testConfig(t)
	writeStateDB(t, cfg.Cursor.StateDB, conv1)
	clock := &holdClock{t: time.Date(2026, 11, 26, 3, 30, 0, 0, time.UTC)}
	n, logs := newHoldNode(t, cfg, clock)
	fc := &fakeCursor{}
	n.SetCursor(fc)

	if _, err := call(t, n, "conversations.list", `{}`); err != nil {
		t.Fatalf("list before the hold: %v", err)
	}
	n.mu.Lock()
	opened := n.reader != nil
	n.mu.Unlock()
	if !opened {
		t.Fatal("the list opened no reader")
	}

	res, err := call(t, n, actionCursorHold, `{"for":"45m","reason":"db-maintenance"}`)
	if err != nil {
		t.Fatal(err)
	}
	st := res.(HoldStatus)
	if !st.Held || st.HistoryClosed == nil || !*st.HistoryClosed || st.Reason != "db-maintenance" || !st.Until.Equal(clock.now().Add(45*time.Minute)) {
		t.Fatalf("hold: %+v", st)
	}
	n.mu.Lock()
	closed := n.reader == nil && n.hist == nil
	n.mu.Unlock()
	if !closed {
		t.Fatal("the reader is still open during the hold")
	}
	if h, ok, err := cursorhold.Read(cfg.CursorHoldPath()); err != nil || !ok || h.Reason != "db-maintenance" {
		t.Fatalf("hold file: %+v %v %v", h, ok, err)
	}
	if fi, err := os.Stat(cfg.CursorHoldPath()); err != nil || (fi.Mode().Perm()&0o077 != 0 && os.PathSeparator == '/') {
		t.Fatalf("hold file mode: %v %v", fi, err)
	}

	for _, req := range [][2]string{
		{"conversations.list", `{}`},
		{"conversation.read", `{"id":"` + conv1 + `"}`},
		{"cursor.restart", `{}`},
		{"conversation.new", `{"prompt":"x"}`},
		{"account.capture", `{}`},
	} {
		_, err := call(t, n, req[0], req[1])
		if code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "held for maintenance") {
			t.Fatalf("%s during the hold: %v", req[0], err)
		}
	}
	// with Cursor down and no bridge, a send or a continue is queued or
	// refused, never a deeplink or a launch
	for _, req := range [][2]string{
		{"conversation.send", `{"id":"` + conv1 + `","text":"x"}`},
		{"agent.continue", `{"id":"` + conv1 + `"}`},
	} {
		if _, err := call(t, n, req[0], req[1]); code(err) != protocol.CodeUnavailable {
			t.Fatalf("%s during the hold: %v", req[0], err)
		}
	}
	n.mu.Lock()
	reopened := n.reader != nil
	n.mu.Unlock()
	if reopened || fc.launches != 0 || fc.restarts != 0 || len(fc.urls) != 0 {
		t.Fatalf("hold let something through: reader %v, launches %d, restarts %d, urls %v", reopened, fc.launches, fc.restarts, fc.urls)
	}
	if s := status(t, n); s.Hold == nil || !s.Hold.Held {
		t.Fatalf("cursor.status hold: %+v", s.Hold)
	}
	if err := n.launchGate(); err == nil {
		t.Fatal("the launcher gate is open during the hold")
	}

	// a restarted node keeps the hold
	n.Close()
	n2, _ := newHoldNode(t, cfg, clock)
	n2.SetCursor(&fakeCursor{})
	if _, err := call(t, n2, "conversations.list", `{}`); code(err) != protocol.CodeUnavailable {
		t.Fatalf("list after a restart during the hold: %v", err)
	}

	// release ends it; the history opens again
	res, err = call(t, n2, actionCursorRelease, `{}`)
	if err != nil || res.(HoldStatus).Released == nil || !*res.(HoldStatus).Released {
		t.Fatalf("release: %+v %v", res, err)
	}
	if _, err := os.Stat(cfg.CursorHoldPath()); !os.IsNotExist(err) {
		t.Fatalf("hold file after release: %v", err)
	}
	if _, err := call(t, n2, "conversations.list", `{}`); err != nil {
		t.Fatalf("list after release: %v", err)
	}
	res, err = call(t, n2, actionCursorRelease, `{}`)
	if err != nil || *res.(HoldStatus).Released {
		t.Fatalf("second release: %+v %v", res, err)
	}

	// a hold ends by itself when its time is up
	if _, err := call(t, n2, actionCursorHold, `{"for":"1m"}`); err != nil {
		t.Fatal(err)
	}
	clock.add(61 * time.Second)
	n2.syncCursorHold()
	if _, err := os.Stat(cfg.CursorHoldPath()); !os.IsNotExist(err) {
		t.Fatalf("hold file after expiry: %v", err)
	}
	if _, err := call(t, n2, "conversations.list", `{}`); err != nil {
		t.Fatalf("list after expiry: %v", err)
	}
	if !strings.Contains(logs.String(), `"msg":"cursor held"`) {
		t.Fatalf("log:\n%s", logs)
	}
}

func TestCursorHoldArguments(t *testing.T) {
	n, _ := newTestNode(t)
	for _, args := range []string{`{"for":"30s"}`, `{"for":"7h"}`, `{"for":"soon"}`, `{"reason":"DB maintenance"}`, `{"reason":"x\ny"}`, `{"for":45}`} {
		if _, err := call(t, n, actionCursorHold, args); code(err) != protocol.CodeBadRequest {
			t.Fatalf("%s: %v", args, err)
		}
	}
	res, err := call(t, n, actionCursorHold, `{}`)
	if err != nil {
		t.Fatal(err)
	}
	if st := res.(HoldStatus); st.Reason != cursorhold.DefaultReason || st.Until.Sub(*st.Since) != cursorhold.DefaultFor {
		t.Fatalf("defaults: %+v", st)
	}
	// local only: a device cannot hold or release
	for _, action := range []string{actionCursorHold, actionCursorRelease} {
		if r, ok := n.routes[action]; !ok || !r.localOnly {
			t.Fatalf("%s is not local only", action)
		}
		if _, err := n.Do(context.Background(), Caller{Remote: true}, action, json.RawMessage(`{}`)); code(err) != protocol.CodeUnauthorized {
			t.Fatalf("%s from a device: %v", action, err)
		}
	}
}

// TestCursorHoldFromFile: a hold the CLI wrote while the node was not
// answering takes effect on the next tick; removing the file ends it.
func TestCursorHoldFromFile(t *testing.T) {
	cfg := testConfig(t)
	writeStateDB(t, cfg.Cursor.StateDB, conv1)
	clock := &holdClock{t: time.Date(2026, 11, 26, 3, 30, 0, 0, time.UTC)}
	n, _ := newHoldNode(t, cfg, clock)
	if _, err := call(t, n, "conversations.list", `{}`); err != nil {
		t.Fatal(err)
	}
	h, _ := cursorhold.New(clock.now(), time.Hour, "db-maintenance")
	if err := cursorhold.Write(cfg.CursorHoldPath(), h); err != nil {
		t.Fatal(err)
	}
	n.syncCursorHold()
	n.mu.Lock()
	closed := n.reader == nil
	n.mu.Unlock()
	if _, err := call(t, n, "conversations.list", `{}`); !closed || code(err) != protocol.CodeUnavailable {
		t.Fatalf("hold from the file: reader closed %v, list %v", closed, err)
	}
	if err := cursorhold.Remove(cfg.CursorHoldPath()); err != nil {
		t.Fatal(err)
	}
	n.syncCursorHold()
	if _, err := call(t, n, "conversations.list", `{}`); err != nil {
		t.Fatalf("after the file went: %v", err)
	}
}

// TestWatchDoesNotLaunchDuringAHold: with cursor.watch on, a Cursor that
// quit during a hold stays down until the hold ends.
func TestWatchDoesNotLaunchDuringAHold(t *testing.T) {
	cfg := testConfig(t)
	cfg.Cursor.Watch = true
	n, err := New(cfg, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	fc := &fakeCursor{}
	n.SetCursor(fc)
	n.cursorPoll = 10 * time.Millisecond
	n.launchBackoff = time.Millisecond
	if _, err := call(t, n, actionCursorHold, `{"for":"10m"}`); err != nil {
		t.Fatal(err)
	}
	if err := n.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	fc.mu.Lock()
	launches := fc.launches
	fc.mu.Unlock()
	if launches != 0 {
		t.Fatalf("launched %d times during the hold", launches)
	}
	if _, err := call(t, n, actionCursorRelease, `{}`); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, func() bool {
		fc.mu.Lock()
		defer fc.mu.Unlock()
		return fc.launches == 1
	})
}

// TestHistoryReopensAReplacedFile: a database swapped for another file (a
// cleanup that writes a slim copy and renames it into place) gets a new
// reader; one that went away is not read.
func TestHistoryReopensAReplacedFile(t *testing.T) {
	cfg := testConfig(t)
	writeStateDB(t, cfg.Cursor.StateDB, conv1)
	n, logs := newHoldNode(t, cfg, &holdClock{t: time.Now()})
	first, err := n.history()
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := n.history(); again != first {
		t.Fatal("the same file got a new reader")
	}
	slim := cfg.Cursor.StateDB + ".slim"
	writeStateDB(t, slim, "22222222-2222-4222-8222-222222222222")
	if err := os.Rename(slim, cfg.Cursor.StateDB); err != nil {
		t.Fatal(err)
	}
	second, err := n.history()
	if err != nil || second == first {
		t.Fatalf("replaced file: %v, same reader %v", err, second == first)
	}
	list, err := second.List(context.Background(), db.ListOptions{})
	if err != nil || len(list) != 1 || list[0].ID != "22222222-2222-4222-8222-222222222222" {
		t.Fatalf("list of the new file: %+v %v", list, err)
	}
	if !strings.Contains(logs.String(), `"msg":"history file changed; reopening"`) {
		t.Fatalf("log:\n%s", logs)
	}
	if err := os.Remove(cfg.Cursor.StateDB); err != nil {
		t.Fatal(err)
	}
	if _, err := n.history(); code(err) != protocol.CodeUnavailable {
		t.Fatalf("missing file: %v", err)
	}
	n.mu.Lock()
	gone := n.reader == nil
	n.mu.Unlock()
	if !gone {
		t.Fatal("the reader of a removed file stays open")
	}
}
