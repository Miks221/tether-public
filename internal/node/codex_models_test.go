package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/codex"
	"github.com/Miks221/tether-public/internal/protocol"
)

// fakeCodexIPC is the desktop app's router with every conversation loaded
// in a window; calls records what was asked of it, in order.
type fakeCodexIPC struct {
	mu       sync.Mutex
	calls    []string
	settings error // UpdateThreadSettings' answer
	read     codex.ModelSettings
	readErr  error
}

func (f *fakeCodexIPC) record(format string, a ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fmt.Sprintf(format, a...))
}

// took returns the calls so far and forgets them.
func (f *fakeCodexIPC) took() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	calls := f.calls
	f.calls = nil
	return calls
}

func (f *fakeCodexIPC) Owner(_ context.Context, id string) error {
	f.record("owner %s", id)
	return nil
}

func (f *fakeCodexIPC) UpdateThreadSettings(_ context.Context, id, model, effort string) error {
	f.record("settings %s model=%s effort=%s", id, model, effort)
	return f.settings
}

func (f *fakeCodexIPC) ReadModelSettings(_ context.Context, id string) (codex.ModelSettings, error) {
	f.record("read %s", id)
	return f.read, f.readErr
}

func (f *fakeCodexIPC) StartTurn(_ context.Context, t codex.Thread, text string, images []string, _ time.Time) (string, error) {
	if len(images) > 0 {
		f.record("turn %s %s pictures=%d", t.ID, text, len(images))
		for _, p := range images {
			f.record("picture %s", filepath.Ext(p))
		}
		return "turn-7", nil
	}
	f.record("turn %s %s", t.ID, text)
	return "turn-7", nil
}

func (f *fakeCodexIPC) ContinueTurn(_ context.Context, t codex.Thread) (string, error) {
	f.record("continue %s", t.ID)
	return "turn-8", nil
}

func (f *fakeCodexIPC) Interrupt(_ context.Context, id, _ string) error {
	f.record("interrupt %s", id)
	return nil
}

func (f *fakeCodexIPC) Close() error { return nil }

// fakeCodexDesktop puts f where the desktop app's router would be; with f
// nil the app is not running. Nothing may be opened in the app.
func fakeCodexDesktop(t *testing.T, f *fakeCodexIPC) {
	t.Helper()
	restoreDial, restoreOpen := dialCodexIPC, codex.OpenThread
	dialCodexIPC = func(context.Context, codex.Paths) (codexIPC, error) {
		if f == nil {
			return nil, codex.ErrNoDesktop
		}
		return f, nil
	}
	codex.OpenThread = func(string) error {
		t.Error("something was opened in the Codex app")
		return errors.New("not in tests")
	}
	t.Cleanup(func() { dialCodexIPC, codex.OpenThread = restoreDial, restoreOpen })
}

// fakeCodexList stands in for Codex's model list and counts its reads.
type fakeCodexList struct {
	mu    sync.Mutex
	list  []codex.Model
	err   error
	reads int
}

func (f *fakeCodexList) set(list []codex.Model, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.list, f.err = list, err
}

func (f *fakeCodexList) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
}

func fakeCodexModels(t *testing.T, f *fakeCodexList) {
	t.Helper()
	restore := listCodexModels
	listCodexModels = func(context.Context, codex.Paths) ([]codex.Model, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.reads++
		return f.list, f.err
	}
	t.Cleanup(func() { listCodexModels = restore })
}

type codexTestClock struct {
	mu   sync.Mutex
	skip time.Duration
}

func (c *codexTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Now().Add(c.skip)
}

func (c *codexTestClock) Skip(d time.Duration) {
	c.mu.Lock()
	c.skip += d
	c.mu.Unlock()
}

func newCodexClockNode(t *testing.T, clock *codexTestClock, disabled bool) *Node {
	t.Helper()
	cfg := testConfig(t)
	cfg.Codex.Home = codexTestHome(t)
	cfg.Codex.Executable = filepath.Join(t.TempDir(), "no-codex")
	cfg.Codex.Disabled = disabled
	n, err := New(cfg, Options{Version: "test", Now: clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Close)
	return n
}

// TestCodexSendModelAndEffort: a model or effort is set on the conversation
// by the window that has it loaded, before the turn starts there; when that
// fails, nothing is sent.
func TestCodexSendModelAndEffort(t *testing.T) {
	n := newCodexNode(t, codexTestHome(t))
	app := &fakeCodexIPC{}
	fakeCodexDesktop(t, app)
	send := func(args map[string]any) (json.RawMessage, error) {
		args["id"], args["text"] = codexIdle, "next"
		return doCodex(t, n, "codex.conversation.send", args)
	}

	_, err := send(map[string]any{"model": "GPT 6; rm"})
	wantCode(t, err, protocol.CodeBadRequest, "model must")
	_, err = send(map[string]any{"model": strings.Repeat("a", 65)})
	wantCode(t, err, protocol.CodeBadRequest, "model must")
	_, err = send(map[string]any{"effort": "max!"})
	wantCode(t, err, protocol.CodeBadRequest, "effort is")
	if calls := app.took(); len(calls) != 0 {
		t.Fatalf("a refused send reached the app: %q", calls)
	}

	res, err := send(map[string]any{"model": "gpt-6-astra", "effort": "high"})
	if err != nil || !strings.Contains(string(res), `"turn_id":"turn-7"`) {
		t.Fatalf("send: %s %v", res, err)
	}
	want := []string{"owner " + codexIdle, "settings " + codexIdle + " model=gpt-6-astra effort=high", "turn " + codexIdle + " next"}
	if calls := app.took(); !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls %q, want %q", calls, want)
	}
	if _, err := send(map[string]any{"effort": "low"}); err != nil {
		t.Fatal(err)
	}
	if calls := app.took(); len(calls) != 3 || calls[1] != "settings "+codexIdle+" model= effort=low" {
		t.Fatalf("effort alone: %q", calls)
	}
	if _, err := send(map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if calls := app.took(); len(calls) != 2 || strings.HasPrefix(calls[1], "settings") {
		t.Fatalf("neither: %q", calls)
	}

	for _, refusal := range []error{
		&codex.RequestError{Method: "thread-follower-update-thread-settings", Reason: "not applied"},
		codex.ErrNoOwner,
		context.DeadlineExceeded,
	} {
		app.settings = refusal
		_, err := send(map[string]any{"model": "gpt-6-astra"})
		wantCode(t, err, protocol.CodeUnavailable, "nothing was sent")
		if calls := app.took(); len(calls) != 2 || !strings.HasPrefix(calls[1], "settings") {
			t.Fatalf("after %v: %q", refusal, calls)
		}
	}
}

func TestCodexContinue(t *testing.T) {
	home := codexTestHome(t)
	n := newCodexNode(t, home)
	app := &fakeCodexIPC{}
	fakeCodexDesktop(t, app)
	cont := func(id string, extra map[string]any) (json.RawMessage, error) {
		args := map[string]any{"id": id}
		for k, v := range extra {
			args[k] = v
		}
		return doCodex(t, n, "codex.conversation.continue", args)
	}
	resumable := func(id string) bool {
		res, err := doCodex(t, n, "codex.conversation.read", map[string]any{"id": id})
		if err != nil {
			t.Fatal(err)
		}
		return strings.Contains(string(res), `"resumable":true`)
	}

	if resumable(codexIdle) {
		t.Fatal("a completed turn reads resumable")
	}
	_, err := cont(codexIdle, nil)
	wantCode(t, err, protocol.CodeBadRequest, "did not stop midway")
	_, err = cont(codexBusy, nil)
	wantCode(t, err, protocol.CodeUnavailable, "nothing was sent")
	_, err = cont(codexIdle, map[string]any{"effort": "max!"})
	wantCode(t, err, protocol.CodeBadRequest, "effort is")
	if calls := app.took(); len(calls) != 0 {
		t.Fatalf("a refused continue reached the app: %q", calls)
	}

	f, err := os.OpenFile(filepath.Join(home, "sessions", "idle.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString(codexEvent("task_started", `,"turn_id":"t2"`) + "\n" + codexEvent("turn_aborted", `,"turn_id":"t2"`) + "\n")
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !resumable(codexIdle) {
		t.Fatal("an aborted turn does not read resumable")
	}
	res, err := cont(codexIdle, map[string]any{"effort": "high"})
	if err != nil || !strings.Contains(string(res), `"continued":true`) || !strings.Contains(string(res), `"turn_id":"turn-8"`) {
		t.Fatalf("continue: %s %v", res, err)
	}
	want := []string{"owner " + codexIdle, "settings " + codexIdle + " model= effort=high", "continue " + codexIdle}
	if calls := app.took(); !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls %q, want %q", calls, want)
	}
}

func TestCodexModels(t *testing.T) {
	clock := &codexTestClock{}
	n := newCodexClockNode(t, clock, false)
	app := &fakeCodexIPC{read: codex.ModelSettings{Model: "gpt-6-astra", Effort: "xhigh"}}
	fakeCodexDesktop(t, app)
	found := []codex.Model{
		{ID: "gpt-6-astra", Display: "GPT-6 Astra", Efforts: []string{"low", "high", "max", "high"}, DefaultEffort: "high"},
		{ID: "Bad Model", Display: "refused"},
		{ID: "gpt-6-astra", Display: "listed twice"},
		{ID: "gpt-old", DefaultEffort: "ultra", Hidden: true},
	}
	for i := range 300 {
		found = append(found, codex.Model{ID: fmt.Sprintf("m-%03d", i), Display: "M", Efforts: []string{"medium"}})
	}
	list := &fakeCodexList{list: found}
	fakeCodexModels(t, list)
	type result struct {
		Models  []codexModel      `json:"models"`
		Current map[string]string `json:"current"`
	}
	models := func(args map[string]any) (result, string) {
		t.Helper()
		res, err := doCodex(t, n, "codex.models", args)
		if err != nil {
			t.Fatal(err)
		}
		var out result
		if err := json.Unmarshal(res, &out); err != nil {
			t.Fatal(err)
		}
		return out, string(res)
	}

	out, raw := models(map[string]any{})
	if len(out.Models) != codexMaxModels || out.Models[2].ID != "m-000" || strings.Contains(raw, `"current"`) {
		t.Fatalf("%d models, third %+v, %.200s", len(out.Models), out.Models[2], raw)
	}
	if !strings.HasPrefix(raw, `{"models":[{"id":"gpt-6-astra","display":"GPT-6 Astra","efforts":["low","high","max"],"default_effort":"high"},`+
		`{"id":"gpt-old","display":"gpt-old","efforts":[],"default_effort":"","hidden":true},`) {
		t.Fatalf("models %.300s", raw)
	}
	if calls := app.took(); len(calls) != 0 {
		t.Fatalf("the app was asked without a conversation: %q", calls)
	}

	out, _ = models(map[string]any{"id": codexIdle})
	if !reflect.DeepEqual(out.Current, map[string]string{"model_id": "gpt-6-astra", "effort": "xhigh"}) || list.count() != 1 {
		t.Fatalf("current %v after %d reads", out.Current, list.count())
	}
	if calls := app.took(); !reflect.DeepEqual(calls, []string{"read " + codexIdle}) {
		t.Fatalf("calls %q", calls)
	}
	clock.Skip(codexModelsFor + time.Second)
	models(map[string]any{})
	if list.count() != 2 {
		t.Fatalf("%d reads once the list is old", list.count())
	}

	// current stays out, and the call succeeds, when no window answers for it
	app.readErr = codex.ErrNoOwner
	if out, raw = models(map[string]any{"id": codexIdle}); out.Current != nil || len(out.Models) == 0 {
		t.Fatalf("no window: %.200s", raw)
	}
	app.read, app.readErr = codex.ModelSettings{Model: "Bad Model", Effort: "max"}, nil
	if out, raw = models(map[string]any{"id": codexIdle}); out.Current != nil {
		t.Fatalf("bad settings: %.200s", raw)
	}
	fakeCodexDesktop(t, nil)
	if out, raw = models(map[string]any{"id": codexIdle}); out.Current != nil || len(out.Models) == 0 {
		t.Fatalf("no app: %.200s", raw)
	}
	_, err := doCodex(t, n, "codex.models", map[string]any{"id": "nope"})
	wantCode(t, err, protocol.CodeBadRequest, "invalid")
}

func TestCodexModelsUnavailable(t *testing.T) {
	clock := &codexTestClock{}
	n := newCodexClockNode(t, clock, false)
	fakeCodexDesktop(t, nil)
	list := &fakeCodexList{err: codex.ErrNoCLI}
	fakeCodexModels(t, list)

	for range 2 {
		_, err := doCodex(t, n, "codex.models", map[string]any{})
		wantCode(t, err, protocol.CodeUnavailable, "no codex CLI")
	}
	if list.count() != 1 {
		t.Fatalf("%d reads right after a failure", list.count())
	}
	list.set([]codex.Model{{ID: "gpt-6-astra"}}, nil)
	clock.Skip(codexModelsRetry + time.Second)
	if res, err := doCodex(t, n, "codex.models", map[string]any{}); err != nil || !strings.Contains(string(res), `"id":"gpt-6-astra","display":"gpt-6-astra"`) {
		t.Fatalf("after the retry: %s %v", res, err)
	}
	// once it is old, a failed read leaves the list before it in place
	list.set(nil, errors.New("codex: app-server exited during model/list"))
	clock.Skip(codexModelsFor + time.Second)
	for range 2 {
		if res, err := doCodex(t, n, "codex.models", map[string]any{}); err != nil || !strings.Contains(string(res), "gpt-6-astra") {
			t.Fatalf("stale list: %s %v", res, err)
		}
	}
	if list.count() != 3 {
		t.Fatalf("%d reads", list.count())
	}

	off := newCodexClockNode(t, clock, true)
	_, err := doCodex(t, off, "codex.models", map[string]any{})
	wantCode(t, err, protocol.CodeUnsupported, "disabled")
}

// TestCodexModelsReadOnce: callers share one read, which goes on when the
// caller that started it gives up.
func TestCodexModelsReadOnce(t *testing.T) {
	n := newCodexNode(t, codexTestHome(t))
	release := make(chan struct{})
	var reads atomic.Int32
	restore := listCodexModels
	listCodexModels = func(ctx context.Context, _ codex.Paths) ([]codex.Model, error) {
		reads.Add(1)
		select {
		case <-release:
			return []codex.Model{{ID: "gpt-6-astra"}}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	t.Cleanup(func() { listCodexModels = restore })

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := n.Do(ctx, Caller{}, "codex.models", json.RawMessage(`{}`))
	wantCode(t, err, protocol.CodeUnavailable, "in time")
	results := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := doCodex(t, n, "codex.models", map[string]any{})
			results <- err
		}()
	}
	close(release)
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if reads.Load() != 1 {
		t.Fatalf("%d reads", reads.Load())
	}
}
