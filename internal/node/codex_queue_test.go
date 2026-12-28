package node

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/codex"
)

func nativeQueueNode(t *testing.T) *Node {
	t.Helper()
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
	return server
}

func TestCodexFollowUpModes(t *testing.T) {
	server := nativeQueueNode(t)
	steers, adds := 0, 0
	previous := steerSharedCodex
	t.Cleanup(func() { steerSharedCodex = previous })
	steerSharedCodex = func(_ context.Context, _ codex.Paths, thread codex.Thread, turn, text string, options codex.TurnOptions) (string, error) {
		steers++
		if thread.ID != codexBusy || turn != "t9" {
			t.Fatal("wrong turn")
		}
		return turn, nil
	}
	var fail error
	server.codex.nativeQueue = func(_ context.Context, _ codex.Paths, thread codex.Thread, req codex.QueueRequest) (codex.QueueResult, error) {
		if thread.ID != codexBusy {
			t.Fatal("wrong queue")
		}
		if req.Action == "add" {
			adds++
			return codex.QueueResult{SubmissionID: codexNew}, fail
		}
		return codex.QueueResult{}, nil
	}
	send := func(mode string) (json.RawMessage, error) {
		return doCodex(t, server, "codex.conversation.send", map[string]any{"id": codexBusy, "text": "follow up", "send_mode": mode, "immediate": true})
	}
	for _, test := range []struct {
		pref, mode string
		queued     bool
	}{
		{"steer", "queue", true}, {"queue", "follow", true}, {"queue", "steer", false}, {"steer", "follow", false},
	} {
		if err := os.WriteFile(filepath.Join(server.codex.paths.Home, "config.toml"), []byte("desktop.followUpQueueMode = '"+test.pref+"'"), 0600); err != nil {
			t.Fatal(err)
		}
		beforeAdd, beforeSteer := adds, steers
		raw, err := send(test.mode)
		if err != nil || server.Queue.Len(codexBusy) != 0 || strings.Contains(string(raw), `"codex_queue":true`) != test.queued || (adds-beforeAdd)+(steers-beforeSteer) != 1 || (adds > beforeAdd) != test.queued {
			t.Fatalf("%+v: %s %v", test, raw, err)
		}
	}
	if _, err := send("unknown"); err == nil {
		t.Fatal("invalid send mode")
	}
	for _, fail = range []error{codex.ErrUnconfirmed, errors.New("bad peer")} {
		if _, err := send("queue"); err == nil || server.Queue.Len(codexBusy) != 0 {
			t.Fatal("uncertain or unsafe queue duplicated")
		}
	}
	fail = codex.ErrNoShared
	raw, err := send("queue")
	wantQueued(t, raw, err, 1)
	if steers != 2 {
		t.Fatal("queue interrupted the active turn")
	}
}

func TestCodexNativeQueue(t *testing.T) {
	server := nativeQueueNode(t)
	var calls []codex.QueueRequest
	server.codex.nativeQueue = func(_ context.Context, _ codex.Paths, thread codex.Thread, req codex.QueueRequest) (codex.QueueResult, error) {
		if thread.ID != codexBusy {
			t.Fatal("wrong queue")
		}
		calls = append(calls, req)
		return codex.QueueResult{Rows: []codex.QueueRow{{ID: codexNew, Text: "native input", Editable: true}}}, nil
	}
	id := "codex_" + codexNew
	args := map[string]any{"id": codexBusy, "with_codex": true, "with_cursor": true, "item_id": id}
	raw, err := doCodex(t, server, "queue.list", args)
	if err != nil || !strings.Contains(string(raw), id) || strings.Contains(string(raw), `"text":`) {
		t.Fatal(string(raw), err)
	}
	args["full_item"] = id
	raw, err = doCodex(t, server, "queue.list", args)
	if err != nil || !strings.Contains(string(raw), `"text":"native input"`) {
		t.Fatal(string(raw), err)
	}
	delete(args, "full_item")
	args["text"] = "updated"
	args["expected_text"] = "native input"
	args["position"] = 1
	for _, action := range []string{"edit", "move", "cancel"} {
		if _, err := doCodex(t, server, "queue."+action, args); err != nil {
			t.Fatal(action, err)
		}
		last := calls[len(calls)-1]
		if last.Action != action || last.ID != codexNew {
			t.Fatal("not routed to Codex", action)
		}
	}
	before := len(calls)
	body, _ := json.Marshal(args)
	for _, caller := range []Caller{{Remote: true, Device: "unknown"}, {Share: "guest"}} {
		if _, err := server.queueList(t.Context(), caller, body); err == nil {
			t.Fatal("unauthorized read")
		}
		if _, err := server.queueCancel(t.Context(), caller, body); err == nil {
			t.Fatal("unauthorized cancellation")
		}
	}
	if len(calls) != before {
		t.Fatal("unauthorized queue access")
	}
}

func TestCodexNativePending(t *testing.T) {
	server := nativeQueueNode(t)
	thread := codex.Thread{ID: codexBusy}
	server.codex.nativeQueue = func(context.Context, codex.Paths, codex.Thread, codex.QueueRequest) (codex.QueueResult, error) {
		return codex.QueueResult{}, codex.ErrNoShared
	}
	server.codex.markNativePending(thread.ID, true)
	if pending, err := server.codexQueued(t.Context(), thread); !pending || err != nil {
		t.Fatal("lost native queue during disconnect", err)
	}
	server.codex.nativeQueue = func(context.Context, codex.Paths, codex.Thread, codex.QueueRequest) (codex.QueueResult, error) {
		return codex.QueueResult{}, nil
	}
	if pending, err := server.codexQueued(t.Context(), thread); pending || err != nil || server.codex.hasNativePending(thread.ID) {
		t.Fatal("empty queue did not release delivery", err)
	}
}

func TestCodexNativeReadDuringSend(t *testing.T) {
	server := nativeQueueNode(t)
	done, _, err := server.lineUp(t.Context(), codexBusy)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	server.codex.nativeQueue = func(context.Context, codex.Paths, codex.Thread, codex.QueueRequest) (codex.QueueResult, error) {
		t.Fatal("queue snapshot raced a delivery")
		return codex.QueueResult{}, nil
	}
	server.codex.markNativePending(codexBusy, true)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := server.codexQueueList(ctx, Caller{}, codexBusy, ""); err == nil || !server.codex.hasNativePending(codexBusy) {
		t.Fatal("stale empty snapshot cleared queued state")
	}
}
