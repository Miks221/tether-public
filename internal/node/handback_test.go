package node

import (
	"context"
	"testing"
	"time"
)

func TestCodexHandback(t *testing.T) {
	t.Run("pending approval", func(t *testing.T) {
		server := newCodexNode(t, codexTestHome(t))
		server.codex.canResume = func() bool { return true }
		rig := newCodexTurnRig(t, server)
		rig.start(codexAskA)
		waitCodexSlots(t, server, 0)
		turn := rig.turns[codexAskA]
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		defer delete(rig.turns, codexAskA)
		result := make(chan error, 1)
		go func() { _, err := server.codexHandback(ctx, codexAskA, turn.TurnID()); result <- err }()
		select {
		case response := <-rig.got:
			if response.err == nil {
				t.Error("answered approval during handback")
			}
		case <-ctx.Done():
			t.Error("pending approval not released")
		}
		close(turn.done)
		server.codex.runs.Wait()
		if err := <-result; err != nil {
			t.Fatal(err)
		}
	})
	server := newCodexNode(t, codexTestHome(t))
	turn := &fakeFirstTurn{id: codexNew, done: make(chan struct{})}
	server.codex.register(turn)
	defer server.codex.endFirst(codexNew)
	for _, value := range []string{"null", `""`, `"older"`, "false"} {
		if _, err := call(t, server, "codex.conversation.interrupt", `{"id":"`+codexNew+`","handoff_turn":`+value+`}`); err == nil || turn.stop != 0 {
			t.Fatal("invalid handback stopped turn", value)
		}
	}
	server.execution.modes = map[string]string{hostCodex: "full"}
	if server.codexExecution("guest") != "standard" || server.codexExecution("") != "full" {
		t.Fatal("wrong managed policy")
	}
	if _, err := server.hostEnqueue(hostCodex, codexNew, "queued", "", "", "test", "", nil, nil, false); err != nil {
		t.Fatal(err)
	}
	if _, err := server.codexHandback(context.Background(), codexNew, "stale"); err == nil || turn.stop != 0 {
		t.Fatal("stale handback interrupted a newer turn")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() { _, err := server.codexHandback(ctx, codexNew, turn.TurnID()); result <- err }()
	for {
		turn.mu.Lock()
		stopped := turn.stop == 1
		turn.mu.Unlock()
		if stopped {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("not interrupted")
		case <-time.After(time.Millisecond):
		}
	}
	select {
	case <-result:
		t.Fatal("reported release before exit")
	default:
	}
	if _, err := doCodex(t, server, "codex.conversation.send", map[string]string{"id": codexNew, "text": "during handback"}); err == nil {
		t.Fatal("concurrent send let the held queue go")
	}
	if !server.held(codexNew) || server.Queue.Len(codexNew) != 1 {
		t.Fatal("queue not held")
	}
	close(turn.done)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	server.hq.judgeMu.Lock()
	server.hostTurnEnded(hostCodex, codexNew, false)
	server.hq.judgeMu.Unlock()
	if !server.held(codexNew) || server.Queue.Len(codexNew) != 1 {
		t.Fatal("queue released on end")
	}
}
