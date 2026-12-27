package codex

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Miks221/tether-public/internal/procgroup"
)

// A new conversation cannot start in the desktop app from outside: its IPC
// has no request for it, and an empty thread/start is not written to disk
// until a first turn runs. Tether runs one turn per app-server, including
// resumed conversations on newer desktops without a follower IPC router.

// maxLine bounds one app-server message (item notifications carry command
// output).
const maxLine = 64 << 20

// FirstTurnLimit is the longest a managed turn may run unattended.
const FirstTurnLimit = 6 * time.Hour

// ErrNoCLI: no codex CLI to run a new conversation's first turn.
var ErrNoCLI = errors.New("codex: no codex CLI found (set [codex] executable in node.toml)")

// FirstTurn owns one turn in tether's app-server, new or resumed.
type FirstTurn struct {
	ID string

	cmd    *exec.Cmd
	group  *procgroup.Group
	stdin  io.WriteCloser
	cancel context.CancelFunc
	done   chan struct{}

	wmu        sync.Mutex
	mu         sync.Mutex
	seq        int
	pending    map[int]chan rpcReply
	turn       string
	policy     executionPolicy
	settings   ModelSettings
	shared     bool
	ended      bool
	completion []json.RawMessage
	err        error
	refused    int // approval requests answered with a refusal
	decide     func(context.Context, string, string, json.RawMessage) (any, error)
	wait       context.Context
	cancelWait context.CancelFunc
	requests   map[string]context.CancelFunc
	started    chan struct{}
}

type rpcMessage struct {
	ID     *json.RawMessage `json:"id,omitempty"`
	Method string           `json:"method,omitempty"`
	Params json.RawMessage  `json:"params,omitempty"`
	Result json.RawMessage  `json:"result,omitempty"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

type rpcReply struct {
	result json.RawMessage
	err    error
}

// TurnOptions picks the model and reasoning effort of a turn; an empty
// field keeps what the conversation has, for a new one what the owner's
// config.toml says.
type TurnOptions struct {
	RetryTurn    string
	FailedAt     time.Time
	StillCurrent func() bool
	Execution    string
	Model        string
	Effort       string
	Images       []string // local picture files sent with the text
	NoQueue      bool     // time-sensitive origin messages must start now or not at all
	// Decide answers an approval or question from the app-server. Nil declines
	// at once. It may block until ctx ends; a non-nil error leaves the
	// request unanswered (the turn ended, or it was settled somewhere else).
	Decide func(ctx context.Context, threadID, method string, params json.RawMessage) (any, error)
}

// TurnInput is a turn's input items: the text, then each picture as a
// local image, the way the desktop app's composer sends what it holds.
func TurnInput(text string, images []string) []any {
	input := []any{map[string]any{"type": "text", "text": text, "text_elements": []any{}}}
	for _, p := range images {
		input = append(input, map[string]any{"type": "localImage", "path": p})
	}
	return input
}

// StartFirstTurn starts the app-server, creates a conversation in cwd and
// sends text as its first turn. created gets the conversation's id before
// the turn is sent. It returns once the turn has started; Done closes when
// it has ended and the app-server, with everything it started, has exited.
// The app-server lives at most until life ends.
func StartFirstTurn(life context.Context, p Paths, cwd, text string, opt TurnOptions, created func(id string)) (*FirstTurn, error) {
	f, run, err := startAppServer(life, p, cwd, FirstTurnLimit)
	if err != nil {
		return nil, err
	}
	if err := f.begin(run, cwd, text, opt, created, Thread{}); err != nil {
		f.stop(err)
		<-f.done
		return nil, err
	}
	return f, nil
}

// startAppServer runs the app-server in dir, its replies read by the
// returned FirstTurn, which has no conversation until begin. It lives at
// most until life ends or limit has passed (the returned context).
func startAppServer(life context.Context, p Paths, dir string, limit time.Duration) (*FirstTurn, context.Context, error) {
	if turn, run, err := startShared(life, p, limit); !errors.Is(err, ErrNoShared) {
		return turn, run, err
	}
	if p.Executable == "" {
		return nil, nil, ErrNoCLI
	}
	run, cancel := context.WithTimeout(life, limit)
	cmd := exec.CommandContext(run, p.Executable, "app-server")
	cmd.Dir = dir
	if p.Home != "" {
		home, err := filepath.Abs(p.Home)
		if err != nil {
			cancel()
			return nil, nil, fmt.Errorf("codex: resolve home: %w", err)
		}
		cmd.Env = append(cmd.Environ(), "CODEX_HOME="+home)
	}
	group := procgroup.New(cmd)
	cmd.Cancel = func() error { group.Kill(); return nil }
	cmd.WaitDelay = 10 * time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, nil, err
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, nil, fmt.Errorf("codex: start app-server: %w", err)
	}
	if err := group.Attach(cmd); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		cancel()
		return nil, nil, fmt.Errorf("codex: start app-server: %w", err)
	}
	wait, cancelWait := context.WithCancel(context.Background())
	f := &FirstTurn{cmd: cmd, group: group, stdin: stdin, cancel: cancel, cancelWait: cancelWait, wait: wait, done: make(chan struct{}), pending: map[int]chan rpcReply{}}
	f.requests = make(map[string]context.CancelFunc)
	f.started = make(chan struct{})
	go f.serve(stdout)
	return f, run, nil
}

// initialize is the handshake an app-server takes before anything else.
func (f *FirstTurn) initialize(ctx context.Context, experimental bool) error {
	params := map[string]any{"clientInfo": map[string]string{"name": "tether", "title": "tether", "version": "1"}}
	if experimental {
		params["capabilities"] = map[string]bool{"experimentalApi": true}
	}
	if _, err := f.call(ctx, "initialize", params); err != nil {
		return err
	}
	return f.send(map[string]any{"method": "initialized"})
}

// Model is one model the app-server offers.
type Model struct {
	ID            string   // the slug thread settings and turn/start take
	Display       string   // one line, cut short
	Efforts       []string // the reasoning efforts it supports
	DefaultEffort string
	Hidden        bool // left out of the desktop app's picker
}

const (
	modelListLimit  = time.Minute // a model list's app-server lives no longer
	modelListPage   = 100
	modelListPages  = 4
	maxListedModels = 200
	maxModelEfforts = 8
	maxModelName    = 100
)

// ListModels asks an app-server of tether's own for the models Codex
// offers, hidden ones included, and ends it. It runs in an empty folder of
// its own, so no project's files or settings come into it.
func ListModels(ctx context.Context, p Paths) ([]Model, error) {
	if p.Executable == "" {
		return nil, ErrNoCLI
	}
	dir, err := os.MkdirTemp("", "tether-codex-models-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	f, run, err := startAppServer(ctx, p, dir, modelListLimit)
	if err != nil {
		return nil, err
	}
	defer func() {
		f.Kill()
		<-f.done // the folder can go once nothing runs in it
	}()
	if err := f.initialize(run, false); err != nil {
		return nil, err
	}
	var out []Model
	cursor := ""
	for range modelListPages {
		params := map[string]any{"cursor": nil, "includeHidden": true, "limit": modelListPage}
		if cursor != "" {
			params["cursor"] = cursor
		}
		res, err := f.call(run, "model/list", params)
		if err != nil {
			return nil, err
		}
		var page struct {
			Data       []json.RawMessage `json:"data"`
			NextCursor string            `json:"nextCursor"`
		}
		if json.Unmarshal(res, &page) != nil {
			return nil, errors.New("codex: app-server: unexpected model/list answer")
		}
		for _, raw := range page.Data {
			if m, ok := parseModel(raw); ok && len(out) < maxListedModels {
				out = append(out, m)
			}
		}
		if len(out) == maxListedModels || page.NextCursor == "" || page.NextCursor == cursor {
			break
		}
		cursor = page.NextCursor
	}
	return out, nil
}

func parseModel(raw json.RawMessage) (Model, bool) {
	var w struct {
		Model                     string            `json:"model"`
		DisplayName               string            `json:"displayName"`
		SupportedReasoningEfforts []json.RawMessage `json:"supportedReasoningEfforts"`
		DefaultReasoningEffort    string            `json:"defaultReasoningEffort"`
		Hidden                    bool              `json:"hidden"`
	}
	if json.Unmarshal(raw, &w) != nil || w.Model == "" {
		return Model{}, false
	}
	m := Model{ID: w.Model, DefaultEffort: w.DefaultReasoningEffort, Hidden: w.Hidden}
	m.Display, _ = clip(oneLine(w.DisplayName), maxModelName)
	for _, e := range w.SupportedReasoningEfforts {
		if len(m.Efforts) == maxModelEfforts {
			break
		}
		var o struct {
			ReasoningEffort string `json:"reasoningEffort"`
		}
		effort := ""
		if json.Unmarshal(e, &effort) != nil && json.Unmarshal(e, &o) == nil {
			effort = o.ReasoningEffort
		}
		if effort != "" {
			m.Efforts = append(m.Efforts, effort)
		}
	}
	return m, true
}

func (f *FirstTurn) begin(ctx context.Context, cwd, text string, opt TurnOptions, created func(string), existing Thread) error {
	policy, err := executionFor(opt.Execution)
	if err != nil {
		return err
	}
	f.mu.Lock()
	f.decide = opt.Decide
	f.policy = policy
	f.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if err := f.initialize(ctx, existing.ID != ""); err != nil {
		return err
	}
	if opt.RetryTurn != "" {
		if existing.ID == "" || text != "" || len(opt.Images) != 0 || opt.StillCurrent == nil || !opt.StillCurrent() {
			return ErrRetryChanged
		}
		if err := f.checkRetryQueue(ctx, existing.ID); err != nil {
			return err
		}
	}
	params := map[string]any{"cwd": cwd}
	method := "thread/start"
	if existing.ID != "" {
		method = "thread/resume"
		params["threadId"] = existing.ID
		params["excludeTurns"] = true
		params["runtimeWorkspaceRoots"] = []string{cwd}
	}
	policy.applyThread(params, opt.Decide != nil)
	if opt.Model != "" {
		params["model"] = opt.Model
	}
	res, err := f.call(ctx, method, params)
	if err != nil {
		var rpc *serverError
		if existing.ID != "" && errors.As(err, &rpc) && rpc.code == -32600 && rpc.message == "thread "+existing.ID+" already has an active writer" {
			return ErrActiveWriter
		}
		return choiceError(err, opt)
	}
	var started threadReply
	if json.Unmarshal(res, &started) != nil || !ValidID(started.Thread.ID) {
		return fmt.Errorf("codex: app-server: %s gave no thread id", method)
	}
	if existing.ID != "" && (!started.matches(existing, cwd) || !policy.matches(started)) {
		if opt.RetryTurn != "" {
			return ErrRetryChanged
		}
		return errors.New("codex: app-server: unexpected resumed thread or policy")
	}
	if existing.ID == "" && !policy.matches(started) {
		return errors.New("codex: app-server: unexpected new thread policy")
	}
	f.mu.Lock()
	f.ID = started.Thread.ID
	f.mu.Unlock()
	if created != nil {
		created(started.Thread.ID)
	}
	turnParams := map[string]any{
		"threadId":          started.Thread.ID,
		"input":             TurnInput(text, opt.Images),
		"approvalPolicy":    policy.approval,
		"approvalsReviewer": policy.reviewer,
		"sandboxPolicy":     policy.sandbox(),
	}
	if existing.ID != "" && text == "" {
		turnParams["input"] = []any{}
		turnParams["turnTrigger"] = "resume_interrupted_task"
	}
	// the app-server keeps a turn's model and effort for the turns after it,
	// so the conversation goes on with them in the desktop app
	if opt.Model != "" {
		turnParams["model"] = opt.Model
	}
	if opt.Effort != "" {
		turnParams["effort"] = opt.Effort
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if opt.RetryTurn != "" {
		if len(started.Thread.Status.Flags) != 0 {
			return ErrRetryChanged
		}
		if err := f.checkRetryTurn(ctx, existing.ID, opt.RetryTurn, opt.FailedAt); err != nil {
			return err
		}
		if err := f.checkRetryQueue(ctx, existing.ID); err != nil {
			return err
		}
		if !opt.StillCurrent() || ctx.Err() != nil {
			return ErrRetryChanged
		}
	}
	res, err = f.call(ctx, "turn/start", turnParams)
	if err != nil {
		return choiceError(dispatchError(err), opt)
	}
	var turn struct {
		Turn struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"turn"`
	}
	if json.Unmarshal(res, &turn) != nil || strings.TrimSpace(turn.Turn.ID) == "" ||
		(turn.Turn.Status != "" && turn.Turn.Status != "inProgress" && turn.Turn.Status != "completed") {
		return ErrUnconfirmed
	}
	f.mu.Lock()
	f.turn = turn.Turn.ID
	f.settings = ModelSettings{Model: started.Model, Effort: started.Effort}
	if opt.Model != "" {
		f.settings.Model = opt.Model
	}
	if opt.Effort != "" {
		f.settings.Effort = opt.Effort
	}
	close(f.started)
	completion := f.completion
	f.completion = nil
	f.mu.Unlock()
	for _, event := range completion {
		f.completed(event)
	}
	return nil
}

// Done closes when the first turn has ended and the app-server has exited.
func (f *FirstTurn) Done() <-chan struct{} { return f.done }

// Result is how many approval requests were refused and why the turn ended
// (nil: it completed); valid once Done is closed.
func (f *FirstTurn) Result() (refused int, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.refused, f.err
}

func (f *FirstTurn) TurnID() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.turn
}

func (f *FirstTurn) Steer(ctx context.Context, text string, opt TurnOptions) (string, error) {
	policy, err := executionFor(opt.Execution)
	if err != nil {
		return "", err
	}
	f.mu.Lock()
	thread, turn, activePolicy, settings := f.ID, f.turn, f.policy, f.settings
	f.mu.Unlock()
	if !settings.permits(opt) || policy != activePolicy || thread == "" || turn == "" {
		return "", ErrSteerOptions
	}
	return f.sendSteer(ctx, thread, turn, text, opt.Images)
}

func (f *FirstTurn) sendSteer(ctx context.Context, thread, turn, text string, images []string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	result, err := f.call(ctx, "turn/steer", map[string]any{
		"threadId": thread, "expectedTurnId": turn, "input": TurnInput(text, images), "clientUserMessageId": newID(),
	})
	if err != nil {
		return "", dispatchError(err)
	}
	var receipt struct {
		TurnID string `json:"turnId"`
	}
	if json.Unmarshal(result, &receipt) != nil || receipt.TurnID != turn {
		return "", ErrUnconfirmed
	}
	return turn, nil
}

func (f *FirstTurn) Interrupt(ctx context.Context) error {
	turn := f.TurnID()
	if turn == "" {
		return errors.New("codex: the first turn has not started")
	}
	_, err := f.call(ctx, "turn/interrupt", map[string]string{"threadId": f.ThreadID(), "turnId": turn})
	if err == nil {
		f.cancelWait()
	}
	return err
}

// ThreadID is the new conversation's id.
func (f *FirstTurn) ThreadID() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ID
}

// Kill ends the app-server at once.
func (f *FirstTurn) Kill() { f.stop(errors.New("codex: stopped")) }

func (f *FirstTurn) stop(err error) {
	f.mu.Lock()
	if f.err == nil {
		f.err = err
	}
	f.mu.Unlock()
	f.cancelWait()
	f.stdin.Close()
	f.cancel()
}

func (f *FirstTurn) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	f.mu.Lock()
	f.seq++
	id := f.seq
	ch := make(chan rpcReply, 1)
	f.pending[id] = ch
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		delete(f.pending, id)
		f.mu.Unlock()
	}()
	if err := f.send(map[string]any{"id": id, "method": method, "params": params}); err != nil {
		return nil, err
	}
	select {
	case r := <-ch:
		return r.result, r.err
	case <-f.done:
		select {
		case r := <-ch:
			return r.result, r.err
		default:
		}
		return nil, fmt.Errorf("codex: app-server exited during %s", method)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (f *FirstTurn) send(m any) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	f.wmu.Lock()
	defer f.wmu.Unlock()
	_, err = f.stdin.Write(append(b, '\n'))
	return err
}

// serve reads the app-server until it exits: replies go to their callers,
// requests for a decision are routed, and turn/completed ends the turn.
func (f *FirstTurn) serve(stdout io.Reader) {
	defer func() {
		if f.cmd != nil {
			_ = f.cmd.Wait()
			f.group.Release()
		}
		f.cancelWait()
		f.cancel()
		close(f.done)
	}()
	br := bufio.NewReaderSize(stdout, 64<<10)
	for {
		line, err := readLine(br)
		f.mu.Lock()
		ended := f.ended
		f.mu.Unlock()
		if err != nil {
			if !ended {
				f.stop(errors.New("codex: app-server exited before the turn ended"))
			}
			return
		}
		var m rpcMessage
		if ended || json.Unmarshal(line, &m) != nil {
			continue // after the turn: drain until the app-server exits
		}
		switch {
		case m.ID != nil && m.Method != "":
			f.answer(*m.ID, m.Method, m.Params)
		case m.ID != nil:
			f.reply(*m.ID, m)
		case m.Method == "serverRequest/resolved":
			f.resolved(m.Params)
		case m.Method == "turn/completed":
			if f.completed(m.Params) {
				time.AfterFunc(15*time.Second, f.cancel)
			}
		}
	}
}

func (f *FirstTurn) reply(raw json.RawMessage, m rpcMessage) {
	var id int
	if json.Unmarshal(raw, &id) != nil {
		return
	}
	f.mu.Lock()
	ch := f.pending[id]
	f.mu.Unlock()
	if ch == nil {
		return
	}
	r := rpcReply{result: m.Result}
	if m.Error != nil {
		r.err = &serverError{code: m.Error.Code, message: m.Error.Message}
	}
	select {
	case ch <- r:
	default: // a second reply to one id must not stall the reader
	}
}

// completed ends the first turn when the notification is about it.
func (f *FirstTurn) completed(params json.RawMessage) bool {
	var p struct {
		ThreadID string `json:"threadId"`
		Turn     struct {
			ID     string `json:"id"`
			Status string `json:"status"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		} `json:"turn"`
	}
	f.mu.Lock()
	id, turn := f.ID, f.turn
	f.mu.Unlock()
	if json.Unmarshal(params, &p) != nil || id == "" || (p.ThreadID != "" && p.ThreadID != id) || (turn != "" && p.Turn.ID != "" && p.Turn.ID != turn) {
		return false
	}
	if f.shared {
		if p.ThreadID != id || p.Turn.ID == "" || (p.Turn.Status != "completed" && p.Turn.Status != "interrupted" && p.Turn.Status != "failed") {
			return false
		}
		if turn == "" {
			f.mu.Lock()
			if f.turn == "" {
				if len(f.completion) < 8 {
					f.completion = append(f.completion, append(json.RawMessage(nil), params...))
				}
				f.mu.Unlock()
				return false
			}
			turn = f.turn
			f.mu.Unlock()
			if p.Turn.ID != turn {
				return false
			}
		}
	}
	var err error
	switch {
	case p.Turn.Error != nil:
		err = fmt.Errorf("codex: first turn failed: %s", p.Turn.Error.Message)
	case p.Turn.Status == "interrupted":
		err = ErrInterrupted
	case p.Turn.Status == "failed":
		err = errors.New("codex: turn failed")
	}
	f.mu.Lock()
	f.err = err
	f.ended = true
	f.mu.Unlock()
	f.cancelWait()  // an approval still waiting is not answered after the turn
	f.stdin.Close() // the app-server exits once its input ends
	return true
}

// refusals answer a decision when nobody is watching the turn. A Decide
// on the turn answers the same methods instead, and may take as long as
// the turn lasts.
var refusals = map[string]any{
	RequestUserInput:                        map[string]any{"answers": map[string]any{}},
	"item/commandExecution/requestApproval": map[string]any{"decision": "decline"},
	"item/fileChange/requestApproval":       map[string]any{"decision": "decline"},
	"item/permissions/requestApproval":      map[string]any{"permissions": map[string]any{}, "scope": "turn"},
	"mcpServer/elicitation/request":         map[string]any{"action": "decline", "content": nil, "_meta": nil},
	"execCommandApproval":                   map[string]any{"decision": "denied"},
	"applyPatchApproval":                    map[string]any{"decision": "denied"},
}

const RequestUserInput = "item/tool/requestUserInput"

func (f *FirstTurn) resolved(params json.RawMessage) {
	var p struct {
		Thread  string          `json:"threadId"`
		Request json.RawMessage `json:"requestId"`
	}
	if json.Unmarshal(params, &p) != nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if cancel := f.requests[string(p.Request)]; cancel != nil && p.Thread == f.ID {
		cancel()
	}
}

func (f *FirstTurn) answer(id json.RawMessage, method string, params json.RawMessage) {
	if f.shared {
		var scope struct {
			Thread string `json:"threadId"`
			Turn   string `json:"turnId"`
		}
		if json.Unmarshal(params, &scope) != nil || scope.Thread == "" || scope.Thread != f.ThreadID() || scope.Turn == "" {
			return
		}
		if turn := f.TurnID(); turn != "" && scope.Turn != turn {
			return
		}
	}
	_, supported := refusals[method]
	if !supported && !f.shared {
		_ = f.send(map[string]any{"id": id, "error": map[string]any{"code": -32601, "message": "not supported while tether runs this turn"}})
		return
	}
	idCopy := append(json.RawMessage(nil), id...)
	paramsCopy := append(json.RawMessage(nil), params...)
	f.mu.Lock()
	decide := f.decide
	thread := f.ID
	if (decide == nil || thread == "") && !f.shared {
		f.mu.Unlock()
		f.decline(idCopy, method)
		return
	}
	key := string(idCopy)
	if f.requests[key] != nil {
		f.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(f.wait)
	f.requests[key] = cancel
	f.mu.Unlock()
	// the reader must keep going: the answer comes back on this connection
	go func() {
		defer func() {
			cancel()
			f.mu.Lock()
			delete(f.requests, key)
			f.mu.Unlock()
		}()
		if f.shared || method == RequestUserInput {
			select {
			case <-f.started:
			case <-ctx.Done():
				return
			}
			var p struct {
				Thread string `json:"threadId"`
				Turn   string `json:"turnId"`
			}
			if json.Unmarshal(paramsCopy, &p) != nil || p.Thread != thread || p.Turn != f.TurnID() {
				if !f.shared {
					f.decline(idCopy, method)
				}
				return
			}
		}
		if ctx.Err() == nil {
			switch {
			case !supported:
				_ = f.send(map[string]any{"id": idCopy, "error": map[string]any{"code": -32601, "message": "not supported while tether runs this turn"}})
			case decide == nil:
				f.decline(idCopy, method)
			default:
				f.forward(ctx, decide, thread, idCopy, method, paramsCopy)
			}
		}
	}()
}

func (f *FirstTurn) decline(id json.RawMessage, method string) {
	f.mu.Lock()
	f.refused++
	f.mu.Unlock()
	_ = f.send(map[string]any{"id": id, "result": refusals[method]})
}

func (f *FirstTurn) forward(ctx context.Context, decide func(context.Context, string, string, json.RawMessage) (any, error), thread string, id json.RawMessage, method string, params json.RawMessage) {
	result, err := decide(ctx, thread, method, params)
	if err != nil || ctx.Err() != nil {
		return // the turn ended, or the request was settled somewhere else
	}
	if approvalDeclined(method, result) {
		f.mu.Lock()
		f.refused++
		f.mu.Unlock()
	}
	_ = f.send(map[string]any{"id": id, "result": result})
}

// approvalDeclined reports a result that refuses the request.
func approvalDeclined(method string, result any) bool {
	m, _ := result.(map[string]any)
	switch method {
	case "item/permissions/requestApproval":
		switch p := m["permissions"].(type) {
		case map[string]any:
			return len(p) == 0
		case json.RawMessage:
			s := strings.TrimSpace(string(p))
			return s == "" || s == "{}" || s == "null"
		default:
			return true
		}
	case "mcpServer/elicitation/request":
		return m["action"] == "decline" || m["action"] == "cancel"
	case "execCommandApproval", "applyPatchApproval":
		d, _ := m["decision"].(string)
		return d == "denied" || d == "abort"
	default:
		return m["decision"] == "decline" || m["decision"] == "cancel"
	}
}

func readLine(br *bufio.Reader) ([]byte, error) {
	var buf []byte
	for {
		chunk, err := br.ReadSlice('\n')
		if len(buf)+len(chunk) > maxLine {
			return nil, errors.New("codex: app-server message too long")
		}
		buf = append(buf, chunk...)
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return buf, err
	}
}
