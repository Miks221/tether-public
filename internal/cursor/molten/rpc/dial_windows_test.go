package rpc_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/molten/rpc"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc/rpctest"
)

// The other-user, low-integrity, restricted and app-container servers of
// the spec cannot be started from a test; winpeer's token check covers
// them and omen's live run covers the pipe end to end.
func TestPipeServerChecks(t *testing.T) {
	ctx := context.Background()
	d := rpctest.New(t, nil)
	c := newClient(t, d)
	if err := c.Call(ctx, rpc.ListSessions(), struct{}{}, nil); err != nil {
		t.Fatalf("own pipe refused: %v", err)
	}

	t.Run("server is not the recorded process", func(t *testing.T) {
		d := rpctest.New(t, nil)
		d.SetInfo(func(in *rpctest.Info) { in.PID = os.Getppid() })
		c := newClient(t, d)
		if err := c.Call(ctx, rpc.ListSessions(), struct{}{}, nil); !errors.Is(err, rpc.ErrPeer) {
			t.Fatalf("call = %v, want ErrPeer", err)
		}
		if n := len(d.Calls()); n != 0 {
			t.Fatalf("%d requests sent", n)
		}
	})
	t.Run("record start far off", func(t *testing.T) {
		d := rpctest.New(t, nil)
		d.SetInfo(func(in *rpctest.Info) { in.Start = in.Start.Add(time.Hour) })
		c := newClient(t, d)
		if err := c.Call(ctx, rpc.ListSessions(), struct{}{}, nil); !errors.Is(err, rpc.ErrPeer) {
			t.Fatalf("call = %v, want ErrPeer", err)
		}
	})
	t.Run("pipe name without the prefix", func(t *testing.T) {
		d := rpctest.New(t, nil)
		cfg := d.Config()
		cfg.Pipe = `\\.\pipe\other-` + cfg.Pipe[len(`\\.\pipe\`)+len(cfg.Profile.PipePrefix):]
		c, err := rpc.New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if err := c.Call(ctx, rpc.ListSessions(), struct{}{}, nil); !errors.Is(err, rpc.ErrNotAllowed) {
			t.Fatalf("call = %v, want ErrNotAllowed", err)
		}
	})
	t.Run("remote pipe", func(t *testing.T) {
		d := rpctest.New(t, nil)
		cfg := d.Config()
		cfg.Pipe = `\\host\pipe\` + cfg.Profile.PipePrefix + "x"
		c, err := rpc.New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if err := c.Call(ctx, rpc.ListSessions(), struct{}{}, nil); !errors.Is(err, rpc.ErrNotAllowed) {
			t.Fatalf("call = %v, want ErrNotAllowed", err)
		}
	})
	t.Run("pipe gone", func(t *testing.T) {
		d := rpctest.New(t, nil)
		c := newClient(t, d)
		if err := c.Endpoint(ctx); err != nil {
			t.Fatal(err)
		}
		d.Stop()
		if err := c.Endpoint(ctx); !errors.Is(err, rpc.ErrUnavailable) {
			t.Fatalf("endpoint = %v, want ErrUnavailable", err)
		}
	})
	t.Run("nobody listening", func(t *testing.T) {
		d := rpctest.New(t, nil)
		d.Stop()
		c := newClient(t, d)
		if err := c.Call(ctx, rpc.ListSessions(), struct{}{}, nil); !errors.Is(err, rpc.ErrUnavailable) {
			t.Fatalf("call = %v, want ErrUnavailable", err)
		}
	})
}

func TestPipeConnDeadlines(t *testing.T) {
	d := rpctest.New(t, nil)
	c := newClient(t, d)
	conn, err := c.DialPipe(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	start := time.Now()
	_, err = conn.Read(make([]byte, 1))
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("read past the deadline = %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("deadline did not cut the read short")
	}
	done := make(chan error, 1)
	conn.SetReadDeadline(time.Time{})
	go func() { _, err := conn.Read(make([]byte, 1)); done <- err }()
	time.Sleep(50 * time.Millisecond)
	conn.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not end a pending read")
	}
}
