package loginsync

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/config"
)

type countingApp struct {
	reads atomic.Int64
	fail  bool
}

func (s *countingApp) ReadDesktop(context.Context) (credentials, error) {
	s.reads.Add(1)
	if s.fail {
		return credentials{}, errStore
	}
	return credentials{}, nil
}
func (s *countingApp) ReadCLI(context.Context) (credentials, error) {
	s.reads.Add(1)
	return credentials{}, nil
}
func (s *countingApp) WriteCLI(context.Context, credentials, func(credentials) bool) error {
	panic("unexpected write")
}
func TestLoopDisabledAndCancellation(t *testing.T) {
	c := config.Default()
	m := New(c, nil)
	store := &countingApp{}
	for i := range m.apps {
		m.apps[i].store = store
	}
	m.Run(context.Background())
	m.Sync(context.Background(), Options{})
	if store.reads.Load() != 0 {
		t.Fatal("disabled sync read stores")
	}
	c.LoginSync.Kiro.Enabled = true
	m = New(c, nil)
	for i := range m.apps {
		m.apps[i].store = store
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); m.runEvery(ctx, time.Millisecond) }()
	deadline := time.Now().Add(time.Second)
	for store.reads.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("loop did not exit")
	}
	if store.reads.Load() < 2 {
		t.Fatal("loop did not repeat")
	}
	before := store.reads.Load()
	time.Sleep(5 * time.Millisecond)
	if store.reads.Load() != before {
		t.Fatal("read after cancellation")
	}
}
func TestErrorLogThrottle(t *testing.T) {
	c, _ := fixture(t, "cursor")
	var logs bytes.Buffer
	m := New(c, slog.New(slog.NewTextHandler(&logs, nil)))
	now := testNow
	m.now = func() time.Time { return now }
	s := &countingApp{fail: true}
	m.apps[0].store = s
	m.Sync(context.Background(), Options{App: "cursor"})
	m.Sync(context.Background(), Options{App: "cursor"})
	if strings.Count(logs.String(), "login_sync") != 1 {
		t.Fatal("repeated error logged")
	}
	now = now.Add(10 * time.Minute)
	m.Sync(context.Background(), Options{App: "cursor"})
	if strings.Count(logs.String(), "login_sync") != 2 {
		t.Fatal("error was not logged after interval")
	}
}
