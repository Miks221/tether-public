package node

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/codex"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/queue"
)

func TestCodexManagedQueueAndReservation(t *testing.T) {
	home := codexTestHome(t)
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(home, "state_5.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("UPDATE threads SET cwd = ?", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	fakeCodexDesktop(t, nil)
	n, _ := newQueueNode(t, codexQueueConfig(t, home))
	n.codex.canResume = func() bool { return true }
	restore := resumeCodexTurn
	t.Cleanup(func() { resumeCodexTurn = restore })
	calls := 0
	resumeCodexTurn = func(ctx, life context.Context, p codex.Paths, thread codex.Thread, cwd, text string, opt codex.TurnOptions) (*codex.FirstTurn, codex.Delivery, error) {
		calls++
		if _, reserved := n.codexFirst(thread.ID); !reserved {
			t.Fatal("missing reservation")
		}
		n.codexTick(ctx)
		if n.codex.gen[thread.ID] {
			t.Fatal("reservation counted as generating")
		}
		switch text {
		case "bad":
			return nil, codex.Delivery{}, codex.ErrModelRefused
		case "native":
			return nil, codex.Delivery{SubmissionID: codexNew}, nil
		case "override":
			return nil, codex.Delivery{}, codex.ErrActiveWriter
		default:
			t.Fatalf("unexpected delivery %q", text)
			return nil, codex.Delivery{}, nil
		}
	}
	send := func(text, model string) (json.RawMessage, error) {
		return doCodex(t, n, "codex.conversation.send", map[string]string{"id": codexIdle, "text": text, "model": model})
	}
	_, err = send("bad", "a/model")
	if err == nil || deliveryFailure(err, queue.Item{Model: "a/model"}) != "model_refused" {
		t.Fatal(err)
	}
	_, err = doCodex(t, n, "codex.conversation.send", map[string]any{"id": codexIdle, "text": "override", "model": "b/model", "immediate": true})
	wantCode(t, err, "unavailable", "live input requires a shared desktop")
	if n.Queue.Len(codexIdle) != 0 || calls != 2 {
		t.Fatal("late writer conflict retried or queued")
	}
	res, err := send("native", "")
	if err != nil || !strings.Contains(string(res), `"codex_queue":true`) || strings.Contains(string(res), `"sent":true`) || !n.hq.awaitingTurn(codexIdle, n.now()) {
		t.Fatalf("native %s %v", res, err)
	}
	if n.codex.gen[codexIdle] || n.codex.tracked(codexIdle) || n.codex.slots != 0 {
		t.Fatal("turn left behind")
	}
	res, err = send("later", "b/model")
	wantQueued(t, res, err, 1)
	if calls != 3 {
		t.Fatal("overtook native submission")
	}
	if got := n.Queue.List(codexIdle); len(got) != 1 || got[0].Model != "b/model" {
		t.Fatalf("%+v", got)
	}
	n.hq.turnSeen(codexIdle)
	if err = n.codexQueueDeliver(t.Context(), codexIdle, queue.Item{ID: "it", Text: "override", Model: "b/model"}); !errors.Is(err, errHostBusy) {
		t.Fatal(err)
	}
	if n.codex.gen[codexIdle] || n.codex.slots != 0 {
		t.Fatal("writer conflict started a turn")
	}
}

func TestCodexManagedUncertain(t *testing.T) {
	n := newCodexNode(t, codexTestHome(t))
	for _, err := range []error{io.EOF, context.Canceled, context.DeadlineExceeded, codex.ErrUnconfirmed} {
		if deliveryFailure(n.codexIPCError("send", codexIdle, err, true), queue.Item{}) != "uncertain" {
			t.Fatal(err)
		}
		if deliveryFailure(n.codexIPCError("owner", codexIdle, err, false), queue.Item{}) != "other" {
			t.Fatal(err)
		}
	}
	if deliveryFailure(n.codexIPCError("send", codexIdle, &codex.RequestError{Reason: "busy"}, true), queue.Item{}) != "other" {
		t.Fatal("explicit rejection not retryable")
	}
}

func TestCodexThirdPartyCurrent(t *testing.T) {
	for _, s := range []string{"provider/alpha-1.2", "org/pool/model_name", "normal"} {
		if checkCodexModel(s, "ultra") != nil || checkCodexModel(s, "max") != nil {
			t.Fatal(s)
		}
	}
	for _, s := range []string{"a//b", "a/../b", "a/./b", "a/b/c/d", "a b/c", "/a", "a/", "a/--arg", `a\b`, strings.Repeat("a", 65) + "/b"} {
		if checkCodexModel(s, "") == nil {
			t.Fatal(s)
		}
	}
	home := codexTestHome(t)
	fakeCodexDesktop(t, nil)
	n := newCodexNode(t, home)
	codexAppend(t, home, "idle.jsonl", codexIdle, `{"type":"turn_context","payload":{"model":"a/alpha","effort":"high"}}`, `{"type":"turn_context","payload":{"model":"b/alpha","effort":"ultra"}}`)
	if cur := n.codexCurrentModel(t.Context(), codexIdle); cur["model_id"] != "b/alpha" || cur["effort"] != "ultra" {
		t.Fatal(cur)
	}
}

const codexFormFixture = `{"threadId":"` + codexIdle + `","turnId":"turn","itemId":"tool","isBlocking":false,"questions":[{"id":"theme","header":"UI","question":"Which?","options":[{"label":"Blue","description":"dark"},{"label":"White","description":"light"}]},{"id":"name","question":"Name?","options":null}]}`

func TestCodexQuestionDelivery(t *testing.T) {
	n := newCodexNode(t, codexTestHome(t))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	out := make(chan string, 1)
	go func() {
		r, err := n.codexDecide(ctx, codexIdle, codex.RequestUserInput, json.RawMessage(codexFormFixture))
		if err != nil {
			out <- err.Error()
			return
		}
		b, _ := json.Marshal(r)
		out <- string(b)
	}()
	waitCodexAsking(t, n, codexIdle)
	card := n.codex.asksFor(codexIdle)[0]
	if card.Kind != "question" || len(card.Questions) != 2 || card.Questions[0].Other || !card.Questions[1].Other || card.Questions[0].Options[1].Label != "White — light" {
		t.Fatalf("%+v", card)
	}
	brief, ok := n.askBrief(hostCodex, codexIdle, card.ToolCallID)
	if !ok || brief.form != AnswerCodex || brief.questions[0].other || !brief.questions[1].other {
		t.Fatalf("%+v", brief)
	}
	answer := func(id, option string, a []codexFormAnswer) (json.RawMessage, error) {
		return doCodex(t, n, "codex.interaction.respond", map[string]any{"id": id, "tool_call_id": card.ToolCallID, "answers": a, "option_id": option})
	}
	good := []codexFormAnswer{{IDs: []string{"2"}}, {Text: " sample "}}
	for _, bad := range [][]codexFormAnswer{nil, good[:1], {{Text: "White"}, good[1]}, {{IDs: []string{"3"}}, good[1]}, {{IDs: []string{"1", "2"}}, good[1]}, {{IDs: []string{"1"}, Text: "conflict"}, good[1]}, {good[0], {Text: strings.Repeat("x", maxAskAnswer+1)}}} {
		_, err := answer(codexIdle, "", bad)
		wantCode(t, err, protocol.CodeBadRequest, "question")
	}
	_, err := answer(codexIdle, "accept", good)
	wantCode(t, err, protocol.CodeBadRequest, "question")
	if res, err := answer(codexBusy, "", good); err != nil || !strings.Contains(string(res), `"answered":false`) {
		t.Fatalf("wrong thread %s %v", res, err)
	}
	if res, err := answer(codexIdle, "", good); err != nil || !strings.Contains(string(res), `"answered":true`) {
		t.Fatalf("valid %s %v", res, err)
	}
	select {
	case got := <-out:
		if got != `{"answers":{"name":{"answers":["sample"]},"theme":{"answers":["White"]}}}` {
			t.Fatal(got)
		}
	case <-time.After(time.Second):
		t.Fatal("no answer")
	}
	if res, err := answer(codexIdle, "", good); err != nil || !strings.Contains(string(res), `"answered":false`) {
		t.Fatalf("duplicate %s %v", res, err)
	}
	again, ok := codexQuestionCard(codexIdle, json.RawMessage(codexFormFixture))
	if !ok || again.ToolCallID == card.ToolCallID {
		t.Fatal("stale response can target next question")
	}
}

func TestCodexQuestionInvalidAndExpired(t *testing.T) {
	n := newCodexNode(t, codexTestHome(t))
	for _, s := range []string{
		strings.Replace(codexFormFixture, `"id":"name"`, `"id":"name","isSecret":true`, 1),
		strings.Replace(codexFormFixture, `"id":"name"`, `"id":"theme"`, 1),
		strings.Replace(codexFormFixture, codexIdle, codexBusy, 1),
		strings.Replace(codexFormFixture, "Which?", strings.Repeat("x", maxAskForm+1), 1),
	} {
		if _, ok := codexQuestionCard(codexIdle, json.RawMessage(s)); ok {
			t.Fatal("invalid form exposed")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	p := newCodexPending(codexIdle, codex.RequestUserInput, nil, codexAskCard{})
	p.ctx = ctx
	if p.settleWith("answer", map[string]any{}) {
		t.Fatal("expired answer accepted")
	}
	approval := newCodexPending(codexIdle, "item/commandExecution/requestApproval", nil, codexAskCard{ToolCallID: "permission", Kind: "permission", Options: []codexAskOpt{codexOptOnce}})
	if !n.codex.addAsk(approval) {
		t.Fatal("duplicate")
	}
	defer n.codex.dropAsk(approval)
	_, err := doCodex(t, n, "codex.interaction.respond", map[string]any{"id": codexIdle, "tool_call_id": "permission", "option_id": "accept", "answers": []codexFormAnswer{{Text: "x"}}})
	wantCode(t, err, protocol.CodeBadRequest, "approval")
}
