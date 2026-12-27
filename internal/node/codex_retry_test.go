package node

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/codex"
)

func TestCodexRetryPlugin(t *testing.T) {
	clock := &codexTestClock{}
	home := codexTestHome(t)
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(home, "state_5.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("UPDATE threads SET cwd = ?", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	node, err := New(codexQueueConfig(t, home), Options{Version: "test", Now: clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	restore := resumeCodexTurn
	defer func() { node.Close(); resumeCodexTurn = restore }()
	node.codex.canResume = func() bool { return true }
	bin := buildFakePlugin(t)
	install := func(id string, permissions []string) {
		dir := stageFake(t, bin, id, "service", "30s", permissions, "")
		mustRaw(t, node, Caller{}, "plugin.install", map[string]any{"dir": dir})
		waitFor(t, underLoad, func() bool {
			return strings.Contains(mustRaw(t, node, Caller{}, "plugin.status", map[string]any{"id": id}), `"status":"running"`)
		})
	}
	install("unrelated", nil)
	if node.plugins.CodexRetryPolicy().Covers(clock.Now()) {
		t.Fatal("ungranted service")
	}
	install("retry", []string{"codex.retry"})
	var sent atomic.Int32
	var busy atomic.Bool
	var transient atomic.Bool
	resumeCodexTurn = func(_ context.Context, _ context.Context, _ codex.Paths, thread codex.Thread, _ string, text string, options codex.TurnOptions) (*codex.FirstTurn, codex.Delivery, error) {
		if options.StillCurrent == nil || !options.StillCurrent() || thread.ID != codexIdle || text != "" || options.RetryTurn == "" || !options.NoQueue || options.Execution != "read-only" {
			t.Error("wrong resume")
		}
		if busy.Swap(false) {
			return nil, codex.Delivery{}, codex.ErrActiveWriter
		}
		if transient.Swap(false) {
			return nil, codex.Delivery{}, context.DeadlineExceeded
		}
		sent.Add(1)
		if options.RetryTurn == "lost" {
			return nil, codex.Delivery{}, codex.ErrUnconfirmed
		}
		return nil, codex.Delivery{TurnID: "next-" + options.RetryTurn}, nil
	}
	fail := func(turn, message string) {
		clock.Skip(time.Second)
		end := fmt.Sprintf(`{"timestamp":"%s","type":"event_msg","payload":{"type":"task_complete","turn_id":"%s","error":{"message":"%s"}}}`, clock.Now().Format(time.RFC3339Nano), turn, message)
		codexAppend(t, home, "idle.jsonl", codexIdle, codexEvent("task_started", `,"turn_id":"`+turn+`"`), end)
		node.codexTick(t.Context())
		node.hq.runs.Wait()
	}
	advance := func(wait time.Duration) {
		clock.Skip(wait)
		node.codexTick(t.Context())
		node.hq.runs.Wait()
	}
	node.hq.delivered(codexIdle, node.hq.endMark(), clock.Now())
	node.codex.mu.Lock()
	node.codex.gen[codexIdle] = true
	node.codex.mu.Unlock()
	fail("first", "429 Retry-After: 70")
	advance(60 * time.Second)
	if sent.Load() != 0 {
		t.Fatal("ignored retry-after")
	}
	clock.Skip(12 * time.Second)
	for range 5 {
		node.runDueCodexRetries()
	}
	node.hq.runs.Wait()
	if sent.Load() != 1 {
		t.Fatalf("sent %d", sent.Load())
	}
	fail("next-first", "network error")
	advance(7 * time.Second)
	if sent.Load() != 1 {
		t.Fatal("backoff reset")
	}
	advance(4 * time.Second)
	if sent.Load() != 2 {
		t.Fatal("chain stalled")
	}
	advance(codexLookback + time.Minute)
	node.codex.mu.Lock()
	_, retained := node.codex.retries[codexIdle]
	node.codex.mu.Unlock()
	if retained {
		t.Fatal("completed retry retained plugin process")
	}
	fail("blocked", "insufficient_balance")
	advance(time.Minute)
	if !strings.Contains(invoked(t, node, "retry"), "codex.failure billing") || invoked(t, node, "unrelated") != "" {
		t.Fatal("private billing event")
	}
	fail("manual", "timeout")
	node.cancelCodexRetry(codexIdle)
	advance(10 * time.Second)
	fail("question", "timeout")
	node.codex.mu.Lock()
	node.codex.askN = map[string]int{codexIdle: 1}
	node.codex.mu.Unlock()
	advance(10 * time.Second)
	node.codex.mu.Lock()
	delete(node.codex.askN, codexIdle)
	node.codex.mu.Unlock()
	fail("moved", "timeout")
	codexAppend(t, home, "idle.jsonl", codexIdle, codexEvent("task_started", `,"turn_id":"changed"`))
	advance(10 * time.Second)
	codexAppend(t, home, "idle.jsonl", codexIdle, codexEvent("turn_aborted", `,"turn_id":"changed"`))
	advance(10 * time.Second)
	fail("input", "timeout")
	codexAppend(t, home, "idle.jsonl", codexIdle, codexEvent("user_message", ""))
	advance(10 * time.Second)
	if sent.Load() != 2 {
		t.Fatal("did not yield")
	}
	fail("writer", "timeout")
	busy.Store(true)
	advance(6 * time.Second)
	if sent.Load() != 2 {
		t.Fatal("took active writer")
	}
	transient.Store(true)
	advance(31 * time.Second)
	if sent.Load() != 2 {
		t.Fatal("retried during handshake failure")
	}
	advance(61 * time.Second)
	if sent.Load() != 3 {
		t.Fatal("did not recover from writer contention")
	}
	fail("lost", "timeout")
	advance(6 * time.Second)
	codexAppend(t, home, "idle.jsonl", codexIdle, codexEvent("token_count", ""))
	advance(time.Minute)
	if sent.Load() != 4 {
		t.Fatal("ambiguous receipt repeated")
	}
	fail("disabled", "timeout")
	mustRaw(t, node, Caller{}, "plugin.disable", map[string]any{"id": "retry"})
	advance(time.Minute)
	mustRaw(t, node, Caller{}, "plugin.enable", map[string]any{"id": "retry"})
	waitFor(t, underLoad, func() bool { return node.plugins.CodexRetryPolicy().Covers(clock.Now()) })
	codexAppend(t, home, "idle.jsonl", codexIdle, codexEvent("token_count", ""))
	advance(time.Minute)
	fail("queued", "timeout")
	if _, _, err := node.Queue.EnqueueAttached("", codexIdle, "queued", "local", "", "", "", nil, nil, clock.Now()); err != nil {
		t.Fatal(err)
	}
	advance(time.Minute)
	if sent.Load() != 4 {
		t.Fatal("retried with pending queue or after re-enable")
	}
	advance(codexLookback + time.Minute)
	node.codex.mu.Lock()
	defer node.codex.mu.Unlock()
	if len(node.codex.retries) > 0 {
		t.Fatal("stale policy references")
	}
}
