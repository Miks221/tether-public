package node

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/codex"
)

type steeringTurn struct {
	fakeFirstTurn
	calls   int
	options codex.TurnOptions
	err     error
}

func TestCodexSteerGuestPolicy(t *testing.T) {
	server, _ := newQueueNode(t, codexQueueConfig(t, codexTestHome(t)))
	server.execution.modes = map[string]string{hostCodex: "full"}
	active := &steeringTurn{fakeFirstTurn: fakeFirstTurn{id: codexIdle, done: make(chan struct{})}}
	server.codex.firsts[codexIdle] = active
	t.Cleanup(func() { delete(server.codex.firsts, codexIdle) })
	_, handled, err := server.codexSteer(t.Context(), Caller{Share: "guest"}, codexIdle, "synthetic input", codex.TurnOptions{Execution: "full"})
	if err != nil || !handled || active.options.Execution != "standard" {
		t.Fatal("guest policy was not enforced", err)
	}
	locked, _, err := server.lineUp(t.Context(), codexIdle)
	if err != nil {
		t.Fatal(err)
	}
	defer locked()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	_, handled, err = server.codexSteer(ctx, Caller{}, codexIdle, "blocked during handback", codex.TurnOptions{})
	if err == nil || !handled || active.calls != 1 {
		t.Fatal("steer bypassed the delivery/handback lock")
	}
}

func TestCodexSharedSendAndInterrupt(t *testing.T) {
	home := codexTestHome(t)
	pool, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(home, "state_5.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec("UPDATE threads SET cwd = ?", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	server, _ := newQueueNode(t, codexQueueConfig(t, home))
	restoreSteer, restoreInterrupt, restoreDial := steerSharedCodex, interruptSharedCodex, dialCodexIPC
	t.Cleanup(func() {
		steerSharedCodex, interruptSharedCodex, dialCodexIPC = restoreSteer, restoreInterrupt, restoreDial
	})
	server.execution.modes = map[string]string{hostCodex: "full"}
	steerSharedCodex = func(_ context.Context, _ codex.Paths, thread codex.Thread, turn, text string, options codex.TurnOptions) (string, error) {
		if thread.ID != codexBusy || turn != "t9" || options.Execution != "standard" {
			t.Error("shared live input lost its scope or guest policy")
		}
		return turn, nil
	}
	reader, err := server.codexReader()
	if err != nil {
		t.Fatal(err)
	}
	thread, err := reader.Thread(t.Context(), codexBusy)
	if err != nil {
		t.Fatal(err)
	}
	if _, handled, err := server.codexSharedSteer(t.Context(), Caller{Share: "guest"}, thread, "t9", "synthetic input", codex.TurnOptions{}); err != nil || !handled {
		t.Fatal("shared input not handled", err)
	}
	for _, failure := range []error{codex.ErrActiveWriter, codex.ErrNoShared, codex.ErrUnconfirmed, nil} {
		calls := 0
		steerSharedCodex = func(_ context.Context, _ codex.Paths, _ codex.Thread, turn, text string, options codex.TurnOptions) (string, error) {
			calls++
			if turn != "t9" || options.Execution != "full" {
				t.Error("wrong turn or policy")
			}
			return turn, failure
		}
		reply, err := doCodex(t, server, "codex.conversation.send", map[string]any{"id": codexBusy, "text": "synthetic addition", "immediate": true})
		if calls != 1 || server.Queue.Len(codexBusy) != 0 {
			t.Fatalf("immediate send silently queued or retried: %s %v", reply, err)
		}
		if failure == nil {
			if err != nil || !strings.Contains(string(reply), `"how":"steer"`) {
				t.Fatal("shared input did not steer", err)
			}
		} else if failure == codex.ErrUnconfirmed {
			wantCode(t, err, "unavailable", "may have gone out")
		} else {
			wantCode(t, err, "unavailable", "live input requires a shared desktop")
		}
	}
	for _, failure := range []error{nil, codex.ErrUnconfirmed, errors.New("unsafe endpoint")} {
		interrupts := 0
		dialCodexIPC = func(context.Context, codex.Paths) (codexIPC, error) { return nil, codex.ErrNoDesktop }
		interruptSharedCodex = func(_ context.Context, _ codex.Paths, id, turn string) error {
			interrupts++
			if id != codexBusy || turn != "t9" {
				t.Error("wrong shared interrupt target")
			}
			return failure
		}
		_, err := doCodex(t, server, "codex.conversation.interrupt", map[string]string{"id": codexBusy})
		if (err == nil) != (failure == nil) || interrupts != 1 {
			t.Fatal("shared interrupt retried or misreported", err)
		}
	}
	interruptSharedCodex = func(context.Context, codex.Paths, string, string) error {
		t.Error("unsafe IPC peer fell back to shared")
		return nil
	}
	dialCodexIPC = func(context.Context, codex.Paths) (codexIPC, error) { return nil, errors.New("unsafe peer") }
	if _, err := doCodex(t, server, "codex.conversation.interrupt", map[string]string{"id": codexBusy}); err == nil {
		t.Fatal("unsafe IPC accepted")
	}
}

func TestCodexImmediateDuringNativeStartup(t *testing.T) {
	home := codexTestHome(t)
	pool, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(home, "state_5.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec("UPDATE threads SET cwd = ?", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	server, _ := newQueueNode(t, codexQueueConfig(t, home))
	restore := steerSharedCodex
	t.Cleanup(func() { steerSharedCodex = restore })
	steerSharedCodex = func(_ context.Context, _ codex.Paths, _ codex.Thread, turn, text string, options codex.TurnOptions) (string, error) {
		return turn, nil
	}
	desktop := useFakeCodexIPC(t)
	if _, err := doCodex(t, server, "codex.conversation.send", map[string]any{"id": codexIdle, "text": "first", "immediate": true}); err != nil {
		t.Fatal(err)
	}
	if !server.hq.awaitingTurn(codexIdle, server.now()) {
		t.Fatal("IPC start did not reserve the turn")
	}
	type outcome struct {
		reply json.RawMessage
		err   error
	}
	result := make(chan outcome, 1)
	go func() {
		reply, err := doCodex(t, server, "codex.conversation.send", map[string]any{"id": codexIdle, "text": "synthetic addition", "immediate": true})
		result <- outcome{reply, err}
	}()
	time.Sleep(100 * time.Millisecond)
	codexAppend(t, home, "idle.jsonl", codexIdle, codexEvent("task_started", `,"turn_id":"arrived"`))
	got := <-result
	if got.err != nil || !strings.Contains(string(got.reply), `"turn_id":"arrived"`) || server.Queue.Len(codexIdle) != 0 || len(desktop.started()) != 1 {
		t.Fatal("late turn was not steered", string(got.reply), got.err)
	}
}

func (turn *steeringTurn) Steer(_ context.Context, _ string, options codex.TurnOptions) (string, error) {
	turn.calls++
	turn.options = options
	return turn.TurnID(), turn.err
}

func TestCodexImmediateManagedSend(t *testing.T) {
	for _, testcase := range []struct {
		name      string
		immediate bool
		failure   error
	}{
		{name: "live-input", immediate: true},
		{name: "explicit-queue"},
		{name: "settings-wait", immediate: true, failure: codex.ErrSteerOptions},
		{name: "uncertain", immediate: true, failure: codex.ErrUnconfirmed},
	} {
		t.Run(testcase.name, func(t *testing.T) {
			server, _ := newQueueNode(t, codexQueueConfig(t, codexTestHome(t)))
			active := &steeringTurn{fakeFirstTurn: fakeFirstTurn{id: codexIdle, done: make(chan struct{})}, err: testcase.failure}
			server.codex.mu.Lock()
			server.codex.firsts[codexIdle] = active
			server.codex.mu.Unlock()
			t.Cleanup(func() {
				server.codex.mu.Lock()
				delete(server.codex.firsts, codexIdle)
				server.codex.mu.Unlock()
			})
			reply, err := doCodex(t, server, "codex.conversation.send", map[string]any{"id": codexIdle, "text": "synthetic follow-up", "immediate": testcase.immediate})
			if testcase.failure == codex.ErrUnconfirmed {
				if err == nil || !strings.Contains(err.Error(), "may have gone out") || server.Queue.Len(codexIdle) != 0 || active.calls != 1 {
					t.Fatalf("uncertain delivery retried or queued: %s %v", reply, err)
				}
				return
			}
			if !testcase.immediate || testcase.failure == codex.ErrSteerOptions {
				wantQueued(t, reply, err, 1)
				return
			}
			var result struct {
				Sent bool   `json:"sent"`
				How  string `json:"how"`
			}
			if err != nil || json.Unmarshal(reply, &result) != nil || !result.Sent || result.How != "steer" || active.calls != 1 || server.Queue.Len(codexIdle) != 0 {
				t.Fatalf("live input was not sent: %s %v", reply, err)
			}
		})
	}
}
