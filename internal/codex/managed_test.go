package codex

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCodexManagedVersion(t *testing.T) {
	for v, want := range map[string]bool{
		"codex-cli 0.179.0-alpha.5.1": true, "codex-cli 1.0.0": true,
		"codex-cli 0.178.9": false, "0.179.0": false, "codex-cli 0.179.0 extra": false,
	} {
		if writerAware(v) != want {
			t.Errorf("unexpected version decision for %q", v)
		}
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	versions := map[string]string{}
	add := func(name, v string) string {
		path := filepath.Join(root, name, "Contents/Resources/codex-cli/CodexCLI.app/Contents/MacOS/codex")
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
		versions[path] = v
		return path
	}
	newer := add("ChatGPT 26.1215.app", "codex-cli 0.179.0-alpha.5.1")
	add("ChatGPT.app", "codex-cli 0.169.1")
	add("Codex 26.1216.app", "") // not verified
	add("ChatGPT Copy.app", "codex-cli 2.0.0")
	if got := macBundleCLI(root, func(path string) string { return versions[path] }); got != newer {
		t.Fatal(got)
	}
	if Discover(root, "custom").Executable != "custom" {
		t.Fatal("configured CLI ignored")
	}
}

func fakeManaged(out *json.Encoder, id json.RawMessage, method string, params json.RawMessage, mode string) {
	var p struct {
		Thread string   `json:"threadId"`
		Cwd    string   `json:"cwd"`
		Roots  []string `json:"runtimeWorkspaceRoots"`
		Client string   `json:"clientUserMessageId"`
		Input  []struct {
			Text string `json:"text"`
		} `json:"input"`
	}
	_ = json.Unmarshal(params, &p)
	deny := func(reason string) {
		out.Encode(map[string]any{"id": id, "error": map[string]any{"code": -32600, "message": reason}})
	}
	if p.Thread != idB {
		deny("wrong thread")
		return
	}
	if method == "thread/queue/add" {
		if !strings.HasPrefix(mode, "writer") || len(p.Input) != 1 || p.Input[0].Text != "hello" || p.Client == "" {
			deny("unexpected queue")
			return
		}
		if mode == "writer-bad" {
			p.Client = "wrong"
		}
		out.Encode(map[string]any{"id": id, "result": map[string]any{"queuedSubmission": map[string]string{"id": idC, "clientUserMessageId": p.Client}}})
		return
	}
	if strings.HasPrefix(mode, "writer") {
		deny("thread " + idB + " already has an active writer")
		return
	}
	if len(p.Roots) != 1 || p.Roots[0] != p.Cwd || p.Cwd == "" {
		deny("workspace")
		return
	}
	if mode == "wrong" {
		p.Thread = idC
	}
	if mode == "root" {
		p.Roots = append(p.Roots, filepath.Dir(p.Cwd))
	}
	path := filepath.Join(os.Getenv("CODEX_HOME"), "rollout")
	if mode == "path" {
		path = p.Cwd
	}
	out.Encode(map[string]any{"id": id, "result": map[string]any{
		"thread": map[string]any{"id": p.Thread, "path": path, "status": map[string]string{"type": "idle"}},
		"cwd":    p.Cwd, "runtimeWorkspaceRoots": p.Roots, "approvalPolicy": "on-request", "approvalsReviewer": "user",
		"sandbox": map[string]any{"type": "workspaceWrite", "networkAccess": mode == "network", "writableRoots": []string{}},
	}})
}

func TestCodexManagedResume(t *testing.T) {
	cwd, home := t.TempDir(), t.TempDir()
	thread := Thread{ID: idB, Cwd: cwd, Rollout: filepath.Join(home, "rollout")}
	if err := os.WriteFile(thread.Rollout, nil, 0600); err != nil {
		t.Fatal(err)
	}
	run := func(mode, text string, opt TurnOptions) (*FirstTurn, Delivery, error) {
		p := fakeCLI(t, mode)
		p.Home = home
		t.Setenv("TETHER_FAKE_WANT_MODEL", opt.Model)
		t.Setenv("TETHER_FAKE_WANT_EFFORT", opt.Effort)
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		return ResumeTurn(ctx, t.Context(), p, thread, cwd, text, opt)
	}
	opt := TurnOptions{Model: "provider/alpha", Effort: "max"}
	f, d, err := run("resume", "hello", opt)
	if err != nil || f == nil || f.ThreadID() != idB || d.TurnID != "t1" || d.SubmissionID != "" {
		t.Fatalf("resume %+v %v", d, err)
	}
	waitDone(t, f)
	if _, err = f.Result(); err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"wrong", "root", "path", "network"} {
		if f, d, err := run(m, "hello", opt); f != nil || d != (Delivery{}) || err == nil || !strings.Contains(err.Error(), "unexpected resumed") {
			t.Fatalf("%s %+v %v", m, d, err)
		}
	}
	for _, m := range []string{"empty", "lost", "writer-bad"} {
		if f, d, err := run(m, "hello", TurnOptions{}); f != nil || d != (Delivery{}) || !errors.Is(err, ErrUnconfirmed) {
			t.Fatalf("%s %+v %v", m, d, err)
		}
	}
	if _, _, err := run("refused", "hello", opt); !errors.Is(err, ErrModelRefused) {
		t.Fatal(err)
	}
	if f, d, err := run("writer", "hello", TurnOptions{}); f != nil || d != (Delivery{SubmissionID: idC}) || err != nil {
		t.Fatalf("writer %+v %v", d, err)
	}
	for _, o := range []TurnOptions{opt, {Effort: "high"}, {Images: []string{"file"}}, {NoQueue: true}, {}} {
		text := "hello"
		if o.Model == "" && o.Effort == "" && len(o.Images) == 0 && !o.NoQueue {
			text = ""
		}
		if _, d, err := run("writer", text, o); d != (Delivery{}) || !errors.Is(err, ErrActiveWriter) {
			t.Fatalf("writer %+v %v", d, err)
		}
	}
}

func TestCodexManagedResolved(t *testing.T) {
	wait, cancel := context.WithCancel(t.Context())
	defer cancel()
	entered, done := make(chan struct{}), make(chan struct{})
	f := &FirstTurn{ID: idB, turn: "t1", started: make(chan struct{}), wait: wait, requests: map[string]context.CancelFunc{},
		decide: func(ctx context.Context, _, _ string, _ json.RawMessage) (any, error) {
			close(entered)
			<-ctx.Done()
			close(done)
			return nil, ctx.Err()
		}}
	close(f.started)
	f.answer(json.RawMessage(`3`), RequestUserInput, json.RawMessage(`{"threadId":"`+idB+`","turnId":"t1"}`))
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("question not forwarded")
	}
	f.resolved(json.RawMessage(`{"threadId":"` + idC + `","requestId":3}`))
	select {
	case <-done:
		t.Fatal("wrong thread settled question")
	default:
	}
	f.resolved(json.RawMessage(`{"threadId":"` + idB + `","requestId":3}`))
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("question still active")
	}
}

func TestCodexIPCUnexpectedStart(t *testing.T) {
	for _, s := range []string{`{}`, `{"result":{"turn":{"id":" "}}}`, `null`} {
		if _, err := startedTurn(json.RawMessage(s)); !errors.Is(err, ErrUnconfirmed) {
			t.Fatal(err)
		}
	}
}
