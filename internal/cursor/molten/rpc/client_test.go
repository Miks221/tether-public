package rpc_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/molten/rpc"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc/rpctest"
)

func newClient(t *testing.T, d *rpctest.Daemon) *rpc.Client {
	t.Helper()
	cfg := d.Config()
	cfg.Logger = slog.New(slog.DiscardHandler)
	c, err := rpc.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// The client speaks HTTP/2 on one connection. A follow that stays open
// must not hold ListSessions, SendMessage, Interrupt, Respond or
// WatchSessionInteractions past their own deadlines.
func TestFollowLeavesRoomForOtherCalls(t *testing.T) {
	d := rpctest.New(t, nil)
	c := newClient(t, d)
	if err := c.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}
	if d.Connections() != 1 {
		t.Fatalf("connections %d", d.Connections())
	}
	d.On(rpc.AttachSession(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Hold: true, Frames: []any{
			map[string]any{"update": map[string]any{"delta": map[string]any{"text": "live"}}},
		}}
	})
	fctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan struct{})
	var once sync.Once
	errc := make(chan error, 1)
	go func() {
		errc <- c.Follow(fctx, "sess-1", func(ev rpc.TextEvent) bool {
			if ev.Text != "" {
				once.Do(func() { close(ready) })
			}
			return true
		})
	}()
	select {
	case <-ready:
	case err := <-errc:
		t.Fatalf("follow ended: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("follow did not deliver")
	}
	calls := []struct {
		name string
		m    rpc.Method
		req  any
	}{
		{"list", rpc.ListSessions(), map[string]any{}},
		{"send", rpc.SendMessage(), map[string]string{"sid": "sess-1"}},
		{"interrupt", rpc.InterruptTurn(), rpc.InterruptRequest{SessionID: "sess-1", TurnID: "turn-1"}},
		{"respond", rpc.RespondToInteraction(), map[string]string{"sid": "sess-1"}},
		{"watch", rpc.WatchSessionInteractions(), map[string]string{"sid": "sess-1"}},
	}
	for _, call := range calls {
		cctx, stop := context.WithTimeout(context.Background(), 2*time.Second)
		err := c.Call(cctx, call.m, call.req, nil)
		stop()
		if err != nil {
			t.Fatalf("%s while a follow is open: %v", call.name, err)
		}
	}
	if d.Connections() != 1 {
		t.Fatalf("connections %d, want the one HTTP/2 connection", d.Connections())
	}
	cancel()
	select {
	case <-errc:
	case <-time.After(5 * time.Second):
		t.Fatal("follow did not stop")
	}
}

func TestConnectEnvelope(t *testing.T) {
	d := rpctest.New(t, nil)
	c := newClient(t, d)
	ctx := context.Background()

	d.On(rpc.ListSessions(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Body: map[string]any{"sessions": []string{"a"}}}
	})
	var list struct{ Sessions []string }
	if err := c.Call(ctx, rpc.ListSessions(), map[string]any{"all": true}, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Sessions) != 1 || list.Sessions[0] != "a" {
		t.Fatalf("decoded %+v", list)
	}
	got := d.CallsTo(rpc.ListSessions())[0]
	if got.ContentType != "application/json" || got.Protocol != "1" || string(got.Raw) != `{"all":true}` {
		t.Fatalf("unary request %q %q %s", got.ContentType, got.Protocol, got.Raw)
	}

	d.On(rpc.WatchSessionInteractions(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Frames: []any{map[string]any{"snapshot": map[string]any{"n": 1}}, map[string]any{"state": 2}}}
	})
	var snap json.RawMessage
	if err := c.Call(ctx, rpc.WatchSessionInteractions(), map[string]string{"sid": "x"}, &snap); err != nil {
		t.Fatal(err)
	}
	if string(snap) != `{"snapshot":{"n":1}}` {
		t.Fatalf("snapshot %s", snap)
	}
	sc := d.CallsTo(rpc.WatchSessionInteractions())[0]
	if sc.ContentType != "application/connect+json" || !bytes.Equal(sc.Raw, rpctest.Envelope(0, []byte(`{"sid":"x"}`))) {
		t.Fatalf("stream request %q %x", sc.ContentType, sc.Raw)
	}

	d.On(rpc.WatchSessionInteractions(), func(rpctest.Call) rpctest.Reply { return rpctest.Reply{Code: "not_found"} })
	var de *rpc.Error
	if err := c.Call(ctx, rpc.WatchSessionInteractions(), map[string]string{}, &snap); !errors.As(err, &de) || de.Code != "not_found" {
		t.Fatalf("end-stream error = %v", err)
	}
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return rpctest.Reply{Code: "failed_precondition"} })
	if err := c.Call(ctx, rpc.SendMessage(), map[string]string{}, nil); !errors.As(err, &de) || de.Code != "failed_precondition" || de.Status != 400 {
		t.Fatalf("unary error = %v", err)
	}
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Code: "Not A Code\nInjected", Status: 500}
	})
	if err := c.Call(ctx, rpc.SendMessage(), map[string]string{}, nil); !errors.As(err, &de) || de.Code != "unknown" {
		t.Fatalf("odd code kept: %v", err)
	}
}

func TestUnaryLimits(t *testing.T) {
	d := rpctest.New(t, nil)
	c := newClient(t, d)
	ctx := context.Background()
	if r, w, retry := c.Timeouts(); r != 5*time.Second || w != 15*time.Second || retry != 60*time.Second {
		t.Fatalf("timeouts %v %v %v, want 5s 15s 60s", r, w, retry)
	}

	big := map[string]string{"text": strings.Repeat("a", 256<<10)}
	if err := c.Call(ctx, rpc.SendMessage(), big, nil); !errors.Is(err, rpc.ErrTooLarge) || errors.Is(err, rpc.ErrAnswerTooLarge) {
		t.Fatalf("oversized request = %v", err)
	}
	if n := len(d.CallsTo(rpc.SendMessage())); n != 0 {
		t.Fatalf("oversized request sent %d times", n)
	}
	fits := map[string]string{"text": strings.Repeat("a", 255<<10)}
	if err := c.Call(ctx, rpc.SendMessage(), fits, nil); err != nil {
		t.Fatalf("request under the limit: %v", err)
	}

	huge := append(append([]byte(`{"x":"`), bytes.Repeat([]byte("b"), 32<<20)...), '"', '}')
	d.On(rpc.ListSessions(), func(rpctest.Call) rpctest.Reply { return rpctest.Reply{Body: huge} })
	var out map[string]any
	if err := c.Call(ctx, rpc.ListSessions(), struct{}{}, &out); !errors.Is(err, rpc.ErrAnswerTooLarge) || !errors.Is(err, rpc.ErrTooLarge) || !strings.HasSuffix(err.Error(), " answer") {
		t.Fatalf("oversized answer = %v", err)
	}

	c.SetTimeouts(150*time.Millisecond, 600*time.Millisecond, time.Minute)
	slow := func(rpctest.Call) rpctest.Reply { return rpctest.Reply{Delay: 350 * time.Millisecond} }
	d.On(rpc.ListSessions(), slow)
	d.On(rpc.SendMessage(), slow)
	if err := c.Call(ctx, rpc.ListSessions(), struct{}{}, nil); err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("slow read = %v, want a deadline", err)
	}
	if err := c.Call(ctx, rpc.SendMessage(), struct{}{}, nil); err != nil {
		t.Fatalf("slow write within the write timeout: %v", err)
	}
}

func TestClientDialsOnlyDaemon(t *testing.T) {
	var elsewhere atomic.Int32
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			elsewhere.Add(1)
			conn.Close()
		}
	}()
	other := "http://" + ln.Addr().String()
	t.Setenv("HTTP_PROXY", other)
	t.Setenv("HTTPS_PROXY", other)
	t.Setenv("ALL_PROXY", other)
	t.Setenv("NO_PROXY", "")

	d := rpctest.New(t, nil)
	c := newClient(t, d)
	d.On(rpc.ListSessions(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Status: http.StatusTemporaryRedirect, Location: other + "/x"}
	})
	var de *rpc.Error
	if err := c.Call(context.Background(), rpc.ListSessions(), struct{}{}, nil); !errors.As(err, &de) || de.Status != http.StatusTemporaryRedirect {
		t.Fatalf("redirect = %v, want it reported, not followed", err)
	}
	if err := c.Call(context.Background(), rpc.SendMessage(), struct{}{}, nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if n := elsewhere.Load(); n != 0 {
		t.Fatalf("%d connections went somewhere other than the daemon", n)
	}
	if d.Conns() != 1 {
		t.Fatalf("daemon connections = %d, want 1", d.Conns())
	}
}

func TestSingleConnNoPool(t *testing.T) {
	d := rpctest.New(t, nil)
	d.On(rpc.ListSessions(), func(rpctest.Call) rpctest.Reply { return rpctest.Reply{Delay: 20 * time.Millisecond} })
	c := newClient(t, d)
	var wg sync.WaitGroup
	errs := make(chan error, 32)
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- c.Call(context.Background(), rpc.ListSessions(), struct{}{}, nil)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 5; i++ {
		if err := c.Call(context.Background(), rpc.ListSessions(), struct{}{}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if d.Conns() != 1 {
		t.Fatalf("connections = %d, want 1", d.Conns())
	}
	if n := len(d.CallsTo(rpc.GetDaemonInfo())); n != 1 {
		t.Fatalf("handshakes = %d, want 1", n)
	}
}

func TestClientLogsNoBody(t *testing.T) {
	const reqSecret, respSecret, errSecret = "REQ-SECRET-7f3a", "RESP-SECRET-91bc", "ERR-SECRET-c044"
	d := rpctest.New(t, nil)
	var buf bytes.Buffer
	var mu sync.Mutex
	cfg := d.Config()
	cfg.Logger = slog.New(slog.NewTextHandler(&lockedWriter{w: &buf, mu: &mu}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	c, err := rpc.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx := rpc.WithSession(context.Background(), "sess-1")
	d.On(rpc.ListSessions(), func(rpctest.Call) rpctest.Reply { return rpctest.Reply{Body: map[string]string{"title": respSecret}} })
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Code: "invalid_argument", Message: errSecret}
	})
	d.On(rpc.WatchSessionInteractions(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Code: "internal", Message: errSecret}
	})
	var out map[string]string
	var errs []error
	errs = append(errs, c.Call(ctx, rpc.ListSessions(), map[string]string{"text": reqSecret}, &out))
	errs = append(errs, c.Call(ctx, rpc.SendMessage(), map[string]string{"text": reqSecret}, nil))
	errs = append(errs, c.Call(ctx, rpc.WatchSessionInteractions(), map[string]string{"text": reqSecret}, &out))
	errs = append(errs, c.Call(ctx, rpc.ListSessions(), map[string]string{"text": reqSecret}, &struct{ Title int }{}))
	if errs[0] != nil || out["title"] != respSecret {
		t.Fatalf("list: %v %v", errs[0], out)
	}
	for i, err := range errs[1:] {
		if err == nil {
			t.Fatalf("call %d did not fail", i+1)
		}
		for _, s := range []string{reqSecret, respSecret, errSecret} {
			if strings.Contains(err.Error(), s) {
				t.Fatalf("error %q carries a body", err)
			}
		}
	}
	mu.Lock()
	logs := buf.String()
	mu.Unlock()
	for _, s := range []string{reqSecret, respSecret, errSecret} {
		if strings.Contains(logs, s) {
			t.Fatalf("log carries a body:\n%s", logs)
		}
	}
	for _, want := range []string{"method=Sessions", "method=Post", "session=sess-1", "code=invalid_argument", "ms="} {
		if !strings.Contains(logs, want) {
			t.Fatalf("log lacks %q:\n%s", want, logs)
		}
	}
}

type lockedWriter struct {
	w  *bytes.Buffer
	mu *sync.Mutex
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func newLoggingClient(t *testing.T, d *rpctest.Daemon) (*rpc.Client, func() string) {
	t.Helper()
	var buf bytes.Buffer
	var mu sync.Mutex
	cfg := d.Config()
	cfg.Logger = slog.New(slog.NewTextHandler(&lockedWriter{w: &buf, mu: &mu}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	c, err := rpc.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c, func() string {
		mu.Lock()
		defer mu.Unlock()
		return buf.String()
	}
}

func learnProfile(t *testing.T) *rpc.Profile {
	t.Helper()
	p := rpctest.Profile()
	p.Attach.Event = "eventId"
	p.Attach.Cursor = "lastEventId"
	p.Attach.Started = "turnStarted"
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	return &p
}

// The short learn keeps the stream open after the snapshot's event id.
// The caller's timeout then closes it. That cancel is success: one debug
// line, status 200, and not a transport error.
func TestFollowLearnCancelAfterCursorIsQuiet(t *testing.T) {
	d := rpctest.New(t, learnProfile(t))
	c, logs := newLoggingClient(t, d)
	if err := c.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}
	d.On(rpc.AttachSession(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Hold: true, Frames: []any{
			map[string]any{"eventId": "41", "note": "state"},
		}}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := c.Follow(rpc.WithCursorLearn(ctx), "sess-1", func(rpc.TextEvent) bool { return true })
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	if elapsed < 200*time.Millisecond || elapsed > time.Second {
		t.Fatalf("learn returned in %s", elapsed)
	}
	if !c.HasEventCursor("sess-1") {
		t.Fatal("cursor not stored")
	}
	got := logs()
	if strings.Contains(got, "molten daemon call failed") || strings.Contains(got, "err=transport") || strings.Contains(got, "had no text") {
		t.Fatalf("learn logged a failure:\n%s", got)
	}
	if !strings.Contains(got, "method=Follow") || !strings.Contains(got, "status=200") {
		t.Fatalf("no ok line:\n%s", got)
	}
}

// A learn that times out before any event id is still a failed call.
func TestFollowLearnTimeoutWithoutCursorStillLogs(t *testing.T) {
	d := rpctest.New(t, nil)
	c, logs := newLoggingClient(t, d)
	if err := c.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}
	d.On(rpc.AttachSession(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Hold: true, Frames: []any{}}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	err := c.Follow(rpc.WithCursorLearn(ctx), "sess-1", func(rpc.TextEvent) bool { return true })
	if !errors.Is(err, rpc.ErrTransport) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err %v", err)
	}
	if c.HasEventCursor("sess-1") {
		t.Fatal("cursor from an empty learn")
	}
	got := logs()
	if !strings.Contains(got, "molten daemon call failed") || !strings.Contains(got, "err=transport") {
		t.Fatalf("log:\n%s", got)
	}
}

// A connection drop while the caller is still waiting is a transport failure,
// including on a learn that has not been cancelled.
func TestFollowTransportStillLogs(t *testing.T) {
	d := rpctest.New(t, nil)
	c, logs := newLoggingClient(t, d)
	if err := c.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}
	d.On(rpc.AttachSession(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Drop: true}
	})
	err := c.Follow(rpc.WithCursorLearn(context.Background()), "sess-1", func(rpc.TextEvent) bool { return true })
	if !errors.Is(err, rpc.ErrTransport) {
		t.Fatalf("err %v", err)
	}
	got := logs()
	if !strings.Contains(got, "molten daemon call failed") || !strings.Contains(got, "err=transport") {
		t.Fatalf("log:\n%s", got)
	}
}

func TestHandshakeMismatch(t *testing.T) {
	hello := func(d *rpctest.Daemon, change func(map[string]any)) func(rpctest.Call) rpctest.Reply {
		return func(rpctest.Call) rpctest.Reply {
			ans := map[string]any{"revision": "7", "procId": d.Info().PID, "loop": false}
			change(ans)
			return rpctest.Reply{Body: ans}
		}
	}
	cases := []struct {
		name  string
		setup func(d *rpctest.Daemon, cfg *rpc.Config)
		want  error
	}{
		{"revision", func(d *rpctest.Daemon, _ *rpc.Config) {
			d.On(rpc.GetDaemonInfo(), hello(d, func(a map[string]any) { a["revision"] = "8" }))
		}, rpc.ErrHandshake},
		{"pid", func(d *rpctest.Daemon, _ *rpc.Config) {
			d.On(rpc.GetDaemonInfo(), hello(d, func(a map[string]any) { a["procId"] = d.Info().PID + 1 }))
		}, rpc.ErrHandshake},
		{"local loop", func(d *rpctest.Daemon, _ *rpc.Config) {
			d.On(rpc.GetDaemonInfo(), hello(d, func(a map[string]any) { a["loop"] = true }))
		}, rpc.ErrHandshake},
		{"daemon refuses", func(d *rpctest.Daemon, _ *rpc.Config) {
			d.On(rpc.GetDaemonInfo(), func(rpctest.Call) rpctest.Reply { return rpctest.Reply{Code: "failed_precondition"} })
		}, rpc.ErrHandshake},
		{"cursor version", func(d *rpctest.Daemon, cfg *rpc.Config) { cfg.Version = "0.0.1-other" }, rpc.ErrVersion},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := rpctest.New(t, nil)
			cfg := d.Config()
			tc.setup(d, &cfg)
			c, err := rpc.New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			c.SetTimeouts(time.Second, time.Second, 200*time.Millisecond)
			ctx := context.Background()
			if err := c.Call(ctx, rpc.ListSessions(), struct{}{}, nil); !errors.Is(err, tc.want) {
				t.Fatalf("call = %v, want %v", err, tc.want)
			}
			if err := c.Ready(ctx); !errors.Is(err, tc.want) {
				t.Fatalf("ready = %v, want %v", err, tc.want)
			}
			if r := rpc.Reason(tc.want); r == "" {
				t.Fatal("no reason word")
			}
			if n := len(d.CallsTo(rpc.ListSessions())); n != 0 {
				t.Fatalf("business call sent after a failed handshake (%d)", n)
			}
			handshakes := len(d.CallsTo(rpc.GetDaemonInfo()))
			if tc.want == rpc.ErrHandshake && handshakes != 1 {
				t.Fatalf("handshakes within the retry delay = %d, want 1", handshakes)
			}
		})
	}

	t.Run("request and retry", func(t *testing.T) {
		d := rpctest.New(t, nil)
		d.On(rpc.GetDaemonInfo(), hello(d, func(a map[string]any) { a["revision"] = "8" }))
		c := newClient(t, d)
		c.SetTimeouts(time.Second, time.Second, 150*time.Millisecond)
		if err := c.Ready(context.Background()); !errors.Is(err, rpc.ErrHandshake) {
			t.Fatalf("ready = %v", err)
		}
		var req map[string]any
		json.Unmarshal(d.CallsTo(rpc.GetDaemonInfo())[0].Body, &req)
		keys := make([]string, 0, len(req))
		for k := range req {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if !reflect.DeepEqual(keys, []string{"wantLoop", "wantRevision"}) || req["wantRevision"] != "7" || req["wantLoop"] != false {
			t.Fatalf("handshake request %v", req)
		}
		d.On(rpc.GetDaemonInfo(), nil)
		time.Sleep(200 * time.Millisecond)
		if err := c.Call(context.Background(), rpc.ListSessions(), struct{}{}, nil); err != nil {
			t.Fatalf("after the retry delay: %v", err)
		}
		if info := c.DaemonInfo(); !strings.Contains(string(info), `"revision":"7"`) {
			t.Fatalf("daemon info %s", info)
		}
	})
}

func TestReconnectRechecksPeer(t *testing.T) {
	d := rpctest.New(t, nil)
	c := newClient(t, d)
	ctx := context.Background()
	if err := c.Call(ctx, rpc.ListSessions(), struct{}{}, nil); err != nil {
		t.Fatal(err)
	}
	pid := d.Info().PID
	d.SetInfo(func(in *rpctest.Info) { in.PID = os.Getppid() })
	d.Restart()
	before := len(d.CallsTo(rpc.ListSessions()))
	var err error
	for i := 0; i < 3; i++ {
		if err = c.Call(ctx, rpc.ListSessions(), struct{}{}, nil); errors.Is(err, rpc.ErrPeer) {
			break
		}
	}
	if !errors.Is(err, rpc.ErrPeer) {
		t.Fatalf("after a restart with another pid: %v, want ErrPeer", err)
	}
	if n := len(d.CallsTo(rpc.ListSessions())); n != before {
		t.Fatalf("calls sent to an unchecked daemon: %d", n-before)
	}
	d.SetInfo(func(in *rpctest.Info) { in.PID = pid })
	if err := c.Call(ctx, rpc.ListSessions(), struct{}{}, nil); err != nil {
		t.Fatalf("after the record is right again: %v", err)
	}
	if n := len(d.CallsTo(rpc.GetDaemonInfo())); n != 2 {
		t.Fatalf("handshakes = %d, want 2 (one per checked connection)", n)
	}

	// The same pid with another start time is another process: a reused
	// pid, or a record left from an earlier daemon.
	actual, err := rpc.ProcessStart(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	recorded := d.Info().Start
	tol := rpc.StartTolerance
	for _, start := range []time.Time{actual.Add(-30 * time.Second), actual.Add(tol + 10*time.Second)} {
		d.SetInfo(func(in *rpctest.Info) { in.Start = start })
		d.Restart()
		before := len(d.CallsTo(rpc.ListSessions()))
		for i := 0; i < 3; i++ {
			if err = c.Call(ctx, rpc.ListSessions(), struct{}{}, nil); errors.Is(err, rpc.ErrPeer) {
				break
			}
		}
		if !errors.Is(err, rpc.ErrPeer) {
			t.Fatalf("after a restart with the same pid and start %v (process %v): %v, want ErrPeer", start, actual, err)
		}
		if n := len(d.CallsTo(rpc.ListSessions())); n != before {
			t.Fatalf("calls sent to a daemon with the wrong start time: %d", n-before)
		}
		d.SetInfo(func(in *rpctest.Info) { in.Start = recorded })
		if err := c.Call(ctx, rpc.ListSessions(), struct{}{}, nil); err != nil {
			t.Fatalf("after the start time is right again: %v", err)
		}
	}
	if n := len(d.CallsTo(rpc.GetDaemonInfo())); n != 4 {
		t.Fatalf("handshakes = %d, want 4", n)
	}
}

// slowHello answers the handshake correctly after a delay.
func slowHello(d *rpctest.Daemon, delay time.Duration) func(rpctest.Call) rpctest.Reply {
	return func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Delay: delay, Body: map[string]any{"revision": "7", "procId": d.Info().PID, "loop": false}}
	}
}

// Connecting has its own time limits; a call's timeout starts once it has a
// checked connection.
func TestCallBudgetStartsAfterConnect(t *testing.T) {
	d := rpctest.New(t, nil)
	d.On(rpc.GetDaemonInfo(), slowHello(d, 300*time.Millisecond))
	c := newClient(t, d)
	c.SetTimeouts(150*time.Millisecond, 150*time.Millisecond, time.Minute)
	if err := c.Call(context.Background(), rpc.ListSessions(), struct{}{}, nil); err != nil {
		t.Fatalf("a quick call behind a slow handshake: %v", err)
	}
	d.On(rpc.ListSessions(), func(rpctest.Call) rpctest.Reply { return rpctest.Reply{Delay: 300 * time.Millisecond} })
	if err := c.Call(context.Background(), rpc.ListSessions(), struct{}{}, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a slow call = %v, want its own deadline", err)
	}
}

// A call waiting for another caller's connection attempt gives up when its
// own context ends, and sends nothing.
func TestConnWaitHonoursContext(t *testing.T) {
	d := rpctest.New(t, nil)
	d.On(rpc.GetDaemonInfo(), slowHello(d, time.Second))
	c := newClient(t, d)
	done := make(chan error, 1)
	go func() { done <- c.Ready(context.Background()) }()
	for deadline := time.Now().Add(2 * time.Second); len(d.CallsTo(rpc.GetDaemonInfo())) == 0; {
		if time.Now().After(deadline) {
			t.Fatal("the handshake never started")
		}
		time.Sleep(5 * time.Millisecond)
	}
	for name, call := range map[string]func(context.Context) error{
		"call":  func(ctx context.Context) error { return c.Call(ctx, rpc.ListSessions(), struct{}{}, nil) },
		"ready": c.Ready,
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		start := time.Now()
		err := call(ctx)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("%s = %v, want its context's deadline", name, err)
		}
		if took := time.Since(start); took > 500*time.Millisecond {
			t.Fatalf("%s waited %v for the other caller's handshake", name, took)
		}
	}
	if err := <-done; err != nil {
		t.Fatalf("the connecting caller: %v", err)
	}
	if n := len(d.CallsTo(rpc.ListSessions())); n != 0 {
		t.Fatalf("a call that gave up was sent (%d)", n)
	}
	if err := c.Call(context.Background(), rpc.ListSessions(), struct{}{}, nil); err != nil {
		t.Fatal(err)
	}
}

// An answer that is not JSON is refused before its body is read.
func TestUnaryContentTypeBeforeBody(t *testing.T) {
	d := rpctest.New(t, nil)
	c := newClient(t, d)
	huge := bytes.Repeat([]byte("b"), 32<<20+16)
	d.On(rpc.ListSessions(), func(rpctest.Call) rpctest.Reply { return rpctest.Reply{ContentType: "text/html", Body: huge} })
	err := c.Call(context.Background(), rpc.ListSessions(), struct{}{}, nil)
	if !errors.Is(err, rpc.ErrDecode) || errors.Is(err, rpc.ErrTooLarge) {
		t.Fatalf("oversized answer of the wrong type = %v, want ErrDecode", err)
	}
	d.On(rpc.ListSessions(), func(rpctest.Call) rpctest.Reply { return rpctest.Reply{ContentType: "text/plain"} })
	if err := c.Call(context.Background(), rpc.ListSessions(), struct{}{}, nil); !errors.Is(err, rpc.ErrDecode) {
		t.Fatalf("answer of the wrong type = %v, want ErrDecode", err)
	}
}

func TestSnapshotFrameTooLarge(t *testing.T) {
	d := rpctest.New(t, nil)
	c := newClient(t, d)
	ctx := context.Background()
	d.On(rpc.WatchSessionInteractions(), func(rpctest.Call) rpctest.Reply { return rpctest.Reply{FrameLen: 8<<20 + 1} })
	var snap json.RawMessage
	start := time.Now()
	if err := c.Call(ctx, rpc.WatchSessionInteractions(), struct{}{}, &snap); !errors.Is(err, rpc.ErrSnapshotTooLarge) {
		t.Fatalf("oversized frame = %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("oversized frame waited for the body")
	}
	d.On(rpc.WatchSessionInteractions(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Body: map[string]any{"snapshot": map[string]any{}}}
	})
	if err := c.Call(ctx, rpc.WatchSessionInteractions(), struct{}{}, &snap); err != nil {
		t.Fatalf("next snapshot: %v", err)
	}
	if d.Conns() != 1 {
		t.Fatalf("connections = %d, want 1", d.Conns())
	}
}

func TestInterruptRequestHasNoSessionTree(t *testing.T) {
	typ := reflect.TypeOf(rpc.InterruptRequest{})
	var fields []string
	for i := 0; i < typ.NumField(); i++ {
		fields = append(fields, typ.Field(i).Name)
	}
	if !reflect.DeepEqual(fields, []string{"SessionID", "TurnID"}) {
		t.Fatalf("InterruptRequest fields %v", fields)
	}
	d := rpctest.New(t, nil)
	c := newClient(t, d)
	ctx := context.Background()
	if err := c.Interrupt(ctx, rpc.InterruptRequest{SessionID: "s-1", TurnID: "t-1"}); err != nil {
		t.Fatal(err)
	}
	if err := c.Interrupt(ctx, rpc.InterruptRequest{SessionID: "s-1", TurnID: "t.1:a"}); err != nil {
		t.Fatal(err)
	}
	got := d.CallsTo(rpc.InterruptTurn())
	if len(got) != 2 {
		t.Fatalf("interrupts = %d", len(got))
	}
	var body map[string]any
	if err := json.Unmarshal(got[0].Body, &body); err != nil {
		t.Fatal(err)
	}
	if keys := sortedKeys(body); !reflect.DeepEqual(keys, []string{"sid", "tid", "who"}) {
		t.Fatalf("interrupt body keys %v, want exactly sid tid who", keys)
	}
	want := map[string]any{"sid": "s-1", "tid": "t-1", "who": rpctest.Profile().Interrupt.UserStop}
	if !reflect.DeepEqual(body, want) {
		t.Fatalf("interrupt body %v, want %v", body, want)
	}
	for _, s := range []string{"sessionTree", "Tree", "reason", "Reason"} {
		if strings.Contains(string(got[0].Body), s) {
			t.Fatalf("interrupt body carries %q: %s", s, got[0].Body)
		}
	}
	for _, bad := range []rpc.InterruptRequest{
		{SessionID: "s-1"},
		{TurnID: "t-1"},
		{SessionID: "s/1", TurnID: "t-1"},
		{SessionID: "s-1", TurnID: "t 1"},
	} {
		if err := c.Interrupt(ctx, bad); !errors.Is(err, rpc.ErrNotAllowed) {
			t.Fatalf("Interrupt(%+v) = %v, want ErrNotAllowed", bad, err)
		}
	}
	if n := len(d.CallsTo(rpc.InterruptTurn())); n != 2 {
		t.Fatalf("refused interrupts reached the daemon: %d", n-2)
	}
	var dotted map[string]any
	if err := json.Unmarshal(d.CallsTo(rpc.InterruptTurn())[1].Body, &dotted); err != nil {
		t.Fatal(err)
	}
	if dotted["tid"] != "t.1:a" {
		t.Fatalf("dotted turn body %v", dotted)
	}
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// realNames is the synthetic profile with the field and file names, the
// handshake values and the user-stop value seen on a real daemon.
func realNames() rpc.Profile {
	p := rpctest.Profile()
	p.Socket, p.InfoFile, p.PIDFile = "daemon.sock", "daemon.json", "molten-daemon.pid"
	p.Info = rpc.InfoFields{PID: "pid", Start: "startTime", Version: "cursorVersion"}
	p.Handshake = rpc.Handshake{
		RevisionField: "expectedApiSchemaRevision", LocalLoopField: "desiredLocalLoopEnabled",
		Revision: "1", LocalLoop: true,
		RespRevision: "apiSchemaRevision", RespPID: "processPid", RespLocalLoop: "localLoopEnabled",
	}
	p.Interrupt = rpc.InterruptFields{Session: "sessionId", Turn: "turnId", InitiatedBy: "initiatedBy", UserStop: "USER_STOP"}
	return p
}

// A daemon whose records are written the way the real one writes them
// passes the peer checks and the handshake, with no daemon to hand.
func TestHandshakeWithRealRecordFormat(t *testing.T) {
	for _, layout := range []string{"Mon Jan 2 15:04:05 2006", time.ANSIC} {
		t.Run(layout, func(t *testing.T) {
			p := realNames()
			d := rpctest.New(t, &p)
			pid := os.Getpid()
			actual, err := rpc.ProcessStart(pid)
			if err != nil {
				t.Fatal(err)
			}
			start := actual.UTC().Truncate(time.Second).Format(layout)
			info := fmt.Sprintf(`{"pid":%d,"startTime":%q,"built":true,"cursorVersion":%q,"commit":"0000000","buildDate":"Tue Dec 1 00:00:00 2026"}`,
				pid, start, rpctest.Version)
			if err := os.WriteFile(filepath.Join(d.Root, p.InfoFile), []byte(info), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(d.Root, p.PIDFile), []byte(fmt.Sprintf("%d %s", pid, start)), 0o600); err != nil {
				t.Fatal(err)
			}
			d.On(rpc.GetDaemonInfo(), func(rpctest.Call) rpctest.Reply {
				return rpctest.Reply{Body: map[string]any{
					"apiSchemaRevision": "1", "localLoopEnabled": true, "processPid": pid,
					"cursorVersion": rpctest.Version, "daemonVersion": "1.0.0",
				}}
			})
			d.On(rpc.ListSessions(), func(rpctest.Call) rpctest.Reply { return rpctest.Reply{Body: map[string]any{}} })
			c := newClient(t, d)
			ctx := context.Background()
			if err := c.Ready(ctx); err != nil {
				t.Fatalf("ready = %v", err)
			}
			var hello map[string]any
			json.Unmarshal(d.CallsTo(rpc.GetDaemonInfo())[0].Body, &hello)
			if !reflect.DeepEqual(hello, map[string]any{"expectedApiSchemaRevision": "1", "desiredLocalLoopEnabled": true}) {
				t.Fatalf("handshake request %v", hello)
			}

			// No sessions: the answer has no sessions field at all.
			var list struct {
				Sessions []json.RawMessage `json:"sessions"`
			}
			if err := c.Call(ctx, rpc.ListSessions(), struct{}{}, &list); err != nil {
				t.Fatalf("list = %v", err)
			}
			if len(list.Sessions) != 0 {
				t.Fatalf("sessions %v, want none", list.Sessions)
			}

			if err := c.Interrupt(ctx, rpc.InterruptRequest{SessionID: "s-1", TurnID: "t-1"}); err != nil {
				t.Fatal(err)
			}
			var body map[string]any
			json.Unmarshal(d.CallsTo(rpc.InterruptTurn())[0].Body, &body)
			if !reflect.DeepEqual(body, map[string]any{"sessionId": "s-1", "turnId": "t-1", "initiatedBy": "USER_STOP"}) {
				t.Fatalf("interrupt body %v", body)
			}
			if d.Conns() != 1 {
				t.Fatalf("connections = %d, want 1", d.Conns())
			}
		})
	}
}

// TestSendActionUserMessageOnly: SendAction goes out only as a user message
// with the profile's steered delivery. Any other action case, including a
// hand-built user message, is refused before the daemon sees it.
func TestSendActionUserMessageOnly(t *testing.T) {
	d := rpctest.New(t, nil)
	c := newClient(t, d)
	ctx := context.Background()
	if err := c.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	before := len(d.Calls())
	refused := []any{
		map[string]any{"act": map[string]any{"resumeAction": map[string]any{}}},
		map[string]any{"act": map[string]any{"cancelAction": map[string]any{}}},
		map[string]any{"act": map[string]any{"executePlanAction": map[string]any{}}},
		map[string]any{"act": map[string]any{"injectContextAction": map[string]any{"context": "x"}}},
		map[string]any{"act": map[string]any{"shellCommandAction": map[string]any{}}},
		map[string]any{"sid": "sess-1", "act": map[string]any{"userAct": map[string]any{"msg": map[string]any{"body": "hi", "mid": "m-1"}}}, "how": "STEERED_SYNTH"},
		rpc.InterruptRequest{SessionID: "sess-1", TurnID: "t-1"},
	}
	for _, body := range refused {
		if err := c.Call(ctx, rpc.SendAction(), body, nil); !errors.Is(err, rpc.ErrNotAllowed) {
			t.Fatalf("%#v: %v, want ErrNotAllowed", body, err)
		}
	}
	if got := len(d.Calls()); got != before {
		t.Fatalf("refused send-actions reached the daemon: %d new calls", got-before)
	}
	err := c.Call(ctx, rpc.SendAction(), rpc.SendActionRequest{
		SessionID: "sess-1", Text: "steer this", MessageID: "msg-1",
		ReplaceQueuedTurnID: "turn-q",
		RequestedModel:      map[string]any{"id": "grok-4.7", "max": false},
		OmitFiles:           true, HostHooks: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	calls := d.CallsTo(rpc.SendAction())
	if len(calls) != 1 {
		t.Fatalf("send-actions %d", len(calls))
	}
	var body map[string]any
	if err := json.Unmarshal(calls[0].Body, &body); err != nil {
		t.Fatal(err)
	}
	raw := string(calls[0].Body)
	for _, word := range []string{"resumeAction", "cancelAction", "executePlanAction", "injectContextAction", "shellCommandAction", "userMessageAction"} {
		if strings.Contains(raw, word) {
			t.Fatalf("body contains %s: %s", word, raw)
		}
	}
	act, _ := body["act"].(map[string]any)
	user, _ := act["userAct"].(map[string]any)
	msg, _ := user["msg"].(map[string]any)
	if len(act) != 1 || msg["body"] != "steer this" || msg["mid"] != "msg-1" {
		t.Fatalf("action %#v", act)
	}
	if body["sid"] != "sess-1" || body["how"] != "NOW_SYNTH" || body["replaceId"] != "turn-q" {
		t.Fatalf("body %#v", body)
	}
	opts, _ := body["opts"].(map[string]any)
	if len(opts) != 2 || opts["omitFiles"] != true || opts["hostHooks"] != true {
		t.Fatalf("options %#v", opts)
	}
	model, _ := body["model"].(map[string]any)
	if model["id"] != "grok-4.7" || model["max"] != false {
		t.Fatalf("model %#v", model)
	}
	if err := c.Call(ctx, rpc.SendAction(), rpc.SendActionRequest{
		SessionID: "sess-1", Text: "no replace", MessageID: "msg-2",
	}, nil); err != nil {
		t.Fatal(err)
	}
	var plain map[string]any
	if err := json.Unmarshal(d.CallsTo(rpc.SendAction())[1].Body, &plain); err != nil {
		t.Fatal(err)
	}
	if _, ok := plain["replaceId"]; ok || plain["how"] != "NOW_SYNTH" {
		t.Fatalf("plain body %#v", plain)
	}
}
