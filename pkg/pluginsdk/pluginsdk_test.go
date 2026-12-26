package pluginsdk

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"
	"time"
)

func TestResultHelpers(t *testing.T) {
	msg, err := json.Marshal(Message("hello"))
	if err != nil || string(msg) != `{"message":"hello"}` {
		t.Fatalf("message: %s %v", msg, err)
	}
	fields, err := json.Marshal(Fields("hello", map[string]any{"n": 1}))
	if err != nil || !bytes.Contains(fields, []byte(`"message":"hello"`)) || !bytes.Contains(fields, []byte(`"n":1`)) {
		t.Fatalf("fields: %s %v", fields, err)
	}
	table, err := json.Marshal(Table([]string{"name"}, []map[string]any{{"name": "a"}}))
	if err != nil || !bytes.Contains(table, []byte(`"columns":["name"]`)) || !bytes.Contains(table, []byte(`"rows":[`)) {
		t.Fatalf("table: %s %v", table, err)
	}
}

func TestRunIORoundTrip(t *testing.T) {
	p := New()
	ready := make(chan struct{})
	p.AfterInitialize(func(context.Context) { close(ready) })
	p.Handle("b", func(context.Context, Call) (any, error) {
		return Message("b"), nil
	})
	p.Handle("echo", func(context.Context, Call) (any, error) {
		return nil, errors.New("stale handler")
	})
	p.Handle("echo", echoAll)
	var saw []TransformFile
	p.Transform("route", func(_ context.Context, files []TransformFile) error {
		saw = files
		return nil
	})

	peer, errc := startPlugin(t, p)
	peer.send(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{
			"protocol": 1, "plugin": "demo", "state_dir": "state",
			"os": "windows", "host_version": "test", "permissions": []string{"cursor.info"},
		},
	})
	hello := peer.recv()
	result, _ := hello["result"].(map[string]any)
	if result["protocol"] != float64(1) {
		t.Fatalf("handshake protocol: %v", hello["result"])
	}
	actions, _ := result["actions"].([]any)
	if len(actions) != 2 || actions[0] != "b" || actions[1] != "echo" {
		t.Fatalf("handshake actions: %v", actions)
	}
	select {
	case <-ready:
	case <-time.After(time.Second):
		t.Fatal("AfterInitialize did not run")
	}

	if _, err := peer.w.Write([]byte("\n")); err != nil {
		t.Fatal(err)
	}
	peer.send(map[string]any{
		"jsonrpc": "2.0", "id": 7, "method": "invoke",
		"params": map[string]any{
			"action": "echo",
			"args":   map[string]any{"text": "hi", "n": 2},
			"caller": map[string]any{"remote": true, "device": "phone"},
		},
	})
	done := peer.serveUntil(7)
	if done["error"] != nil {
		t.Fatalf("invoke error: %v", done["error"])
	}
	body, _ := done["result"].(map[string]any)
	if body["message"] != "echo" {
		t.Fatalf("invoke result: %v", body["message"])
	}

	peer.send(map[string]any{
		"jsonrpc": "2.0", "id": 8, "method": "invoke",
		"params": map[string]any{"action": "missing", "args": map[string]any{}, "caller": map[string]any{}},
	})
	unknown := peer.recv()
	if errText(unknown) != "unknown action" {
		t.Fatalf("unknown action: %v", unknown["error"])
	}

	peer.send(map[string]any{
		"jsonrpc": "2.0", "id": 9, "method": "patch.transform",
		"params": map[string]any{
			"unit":  "route",
			"files": []map[string]string{{"path": "a.js", "in": "in.js", "out": "out.js"}},
		},
	})
	transformed := peer.recv()
	ok, _ := transformed["result"].(map[string]any)
	if ok["ok"] != true || len(saw) != 1 || saw[0].Path != "a.js" || saw[0].In != "in.js" {
		t.Fatalf("transform: %v files=%v", transformed["result"], saw)
	}

	peer.send(map[string]any{
		"jsonrpc": "2.0", "id": 10, "method": "nope", "params": map[string]any{},
	})
	missing := peer.recv()
	if errText(missing) != "method not found" {
		t.Fatalf("method: %v", missing["error"])
	}

	peer.send(map[string]any{"jsonrpc": "2.0", "id": 11, "method": "shutdown", "params": map[string]any{}})
	shut := peer.recv()
	if _, isMap := shut["result"].(map[string]any); !isMap || shut["error"] != nil {
		t.Fatalf("shutdown: %v", shut)
	}
	select {
	case err := <-errc:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RunIO did not return after shutdown")
	}
}

func echoAll(ctx context.Context, c Call) (any, error) {
	if !c.Remote || c.Device != "phone" {
		return nil, errors.New("caller")
	}
	if c.Args["text"] != "hi" || c.Args["n"] != float64(2) {
		return nil, errors.New("args")
	}
	if err := c.Host.Log(ctx, "info", "hello", map[string]any{"n": 1}); err != nil {
		return nil, err
	}
	if err := c.Host.Emit(ctx, "tick", map[string]any{"n": 2}); err != nil {
		return nil, err
	}
	info, err := c.Host.CursorInfo(ctx)
	if err != nil {
		return nil, err
	}
	if info.Version != "9.9.9" || info.Account == nil || info.Account.Sub != "sub" {
		return nil, errors.New("info")
	}
	targets, err := c.Host.SessionApply(ctx, Session{
		AccessToken: "fixture-access", RefreshToken: "fixture-refresh",
		Email: "person@example.com", Targets: []string{"desktop"},
	})
	if err != nil {
		return nil, err
	}
	if len(targets) != 1 || targets[0].Target != "desktop" || targets[0].Action != "written" {
		return nil, errors.New("targets")
	}
	if _, err := c.Host.PatchSet(ctx, "route", true); err != nil {
		return nil, err
	}
	st, err := c.Host.PatchStatus(ctx)
	if err != nil || st.Units == nil {
		return nil, errors.New("status")
	}
	return Fields("echo", map[string]any{"text": c.Args["text"], "version": info.Version}), nil
}

func TestRunIORejects(t *testing.T) {
	t.Run("protocol", func(t *testing.T) {
		peer, errc := startPlugin(t, New())
		peer.send(map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "initialize",
			"params": map[string]any{"protocol": 2},
		})
		msg := peer.recv()
		if errText(msg) != "unsupported protocol" {
			t.Fatalf("protocol: %v", msg["error"])
		}
		if err := waitErr(errc); err == nil || err.Error() != "unsupported protocol" {
			t.Fatalf("RunIO: %v", err)
		}
	})

	t.Run("panic", func(t *testing.T) {
		p := New()
		p.Handle("boom", func(context.Context, Call) (any, error) {
			panic("boom")
		})
		peer, _ := startPlugin(t, p)
		peer.initialize()
		peer.send(map[string]any{
			"jsonrpc": "2.0", "id": 2, "method": "invoke",
			"params": map[string]any{"action": "boom", "args": map[string]any{}, "caller": map[string]any{}},
		})
		msg := peer.recv()
		if errText(msg) != "plugin panic" {
			t.Fatalf("panic: %v", msg["error"])
		}
	})

	t.Run("host error", func(t *testing.T) {
		p := New()
		p.Handle("ask", func(ctx context.Context, c Call) (any, error) {
			_, err := c.Host.PatchSet(ctx, "route", false)
			return nil, err
		})
		peer, _ := startPlugin(t, p)
		peer.initialize()
		peer.send(map[string]any{
			"jsonrpc": "2.0", "id": 2, "method": "invoke",
			"params": map[string]any{"action": "ask", "args": map[string]any{}, "caller": map[string]any{}},
		})
		req := peer.recv()
		if req["method"] != "cursor.patch.set" {
			t.Fatalf("host call: %v", req["method"])
		}
		peer.send(map[string]any{
			"jsonrpc": "2.0", "id": req["id"],
			"error": map[string]any{"code": -32002, "message": "patch units are not available yet"},
		})
		msg := peer.recv()
		if errText(msg) != "patch units are not available yet" {
			t.Fatalf("host error: %v", msg["error"])
		}
	})

	t.Run("line too long", func(t *testing.T) {
		peer, errc := startPlugin(t, New())
		// The reader stops once a full buffer pushes the line past the cap,
		// so the write runs aside and is unblocked when the pipe closes.
		go func() {
			_, _ = peer.w.Write(bytes.Repeat([]byte("a"), maxLine+(64<<10)))
		}()
		if err := waitErr(errc); err == nil || err.Error() != "line too long" {
			t.Fatalf("RunIO: %v", err)
		}
	})

	t.Run("eof", func(t *testing.T) {
		peer, errc := startPlugin(t, New())
		if err := peer.w.Close(); err != nil {
			t.Fatal(err)
		}
		if err := waitErr(errc); err != nil {
			t.Fatal(err)
		}
	})
}

func startPlugin(t *testing.T, p *Plugin) (*peer, <-chan error) {
	t.Helper()
	pluginIn, testOut := io.Pipe()
	testIn, pluginOut := io.Pipe()
	errc := make(chan error, 1)
	go func() { errc <- p.RunIO(pluginIn, pluginOut) }()
	t.Cleanup(func() {
		_ = testOut.Close()
		_ = pluginIn.Close()
		_ = pluginOut.Close()
		_ = testIn.Close()
	})
	return &peer{t: t, w: testOut, r: bufio.NewReader(testIn)}, errc
}

type peer struct {
	t *testing.T
	w io.WriteCloser
	r *bufio.Reader
}

func (p *peer) send(v any) {
	p.t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		p.t.Fatal(err)
	}
	if _, err := p.w.Write(append(b, '\n')); err != nil {
		p.t.Fatal(err)
	}
}

func (p *peer) recv() map[string]any {
	p.t.Helper()
	type got struct {
		line []byte
		err  error
	}
	ch := make(chan got, 1)
	go func() {
		line, err := p.r.ReadBytes('\n')
		ch <- got{line, err}
	}()
	select {
	case g := <-ch:
		if g.err != nil {
			p.t.Fatal(g.err)
		}
		var msg map[string]any
		if err := json.Unmarshal(bytes.TrimSpace(g.line), &msg); err != nil {
			p.t.Fatalf("json: %v", err)
		}
		return msg
	case <-time.After(3 * time.Second):
		p.t.Fatal("no line from plugin")
	}
	return nil
}

func (p *peer) initialize() {
	p.t.Helper()
	p.send(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{"protocol": 1},
	})
	msg := p.recv()
	if msg["error"] != nil {
		p.t.Fatalf("initialize: %v", msg["error"])
	}
}

func (p *peer) serveUntil(id float64) map[string]any {
	p.t.Helper()
	for {
		msg := p.recv()
		if msg["method"] == nil {
			if msg["id"] == id {
				return msg
			}
			p.t.Fatalf("unexpected result id %v", msg["id"])
		}
		params, _ := msg["params"].(map[string]any)
		switch msg["method"] {
		case "log":
			if params["level"] != "info" || params["msg"] != "hello" {
				p.t.Fatal("log params mismatch")
			}
			p.send(map[string]any{"jsonrpc": "2.0", "id": msg["id"], "result": map[string]any{}})
		case "event.emit":
			if params["type"] != "tick" {
				p.t.Fatal("emit params mismatch")
			}
			p.send(map[string]any{"jsonrpc": "2.0", "id": msg["id"], "result": map[string]any{}})
		case "cursor.info":
			p.send(map[string]any{"jsonrpc": "2.0", "id": msg["id"], "result": map[string]any{
				"install_dir": `C:\cursor`, "version": "9.9.9", "running": false,
				"state_db": `C:\state.vscdb`,
				"account":  map[string]any{"sub": "sub", "email": "a@b.c"},
			}})
		case "cursor.session.apply":
			if params["access_token"] != "fixture-access" || params["refresh_token"] != "fixture-refresh" {
				p.t.Fatal("session params mismatch")
			}
			p.send(map[string]any{"jsonrpc": "2.0", "id": msg["id"], "result": map[string]any{
				"targets": []any{map[string]any{"target": "desktop", "action": "written"}},
			}})
		case "cursor.patch.set":
			if params["unit"] != "route" || params["enabled"] != true {
				p.t.Fatal("patch.set params mismatch")
			}
			p.send(map[string]any{"jsonrpc": "2.0", "id": msg["id"], "result": map[string]any{}})
		case "cursor.patch.status":
			p.send(map[string]any{"jsonrpc": "2.0", "id": msg["id"], "result": map[string]any{"units": []any{}}})
		default:
			p.t.Fatalf("unexpected method %v", msg["method"])
		}
	}
}

func errText(msg map[string]any) string {
	e, _ := msg["error"].(map[string]any)
	s, _ := e["message"].(string)
	return s
}

func waitErr(errc <-chan error) error {
	select {
	case err := <-errc:
		return err
	case <-time.After(3 * time.Second):
		return errors.New("timed out")
	}
}
