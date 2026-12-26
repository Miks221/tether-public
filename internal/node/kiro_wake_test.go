package node

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/kiro"
	"github.com/Miks221/tether-public/internal/kiro/kirotest"
)

// kiroBusyThenIdle has the window report kiroSess working, then idle.
func kiroBusyThenIdle(t *testing.T, n *Node, srv *kirotest.Server) {
	t.Helper()
	srv.Notify("_kiro/sessions/changed", map[string]any{"upserted": []map[string]any{{"sessionId": kiroSess, "status": "in_progress"}}, "deleted": []string{}})
	kiroWait(t, "busy", func() bool { return kiro.Busy(n.kiro.status(kiroSess)) })
	srv.Notify("_kiro/sessions/changed", map[string]any{"upserted": []map[string]any{{"sessionId": kiroSess, "status": "idle"}}, "deleted": []string{}})
}

// idleCounter counts the idle hook's calls for kiroSess.
func idleCounter(n *Node) *atomic.Int32 {
	var told atomic.Int32
	n.kiro.mu.Lock()
	n.kiro.idleHook = func(conv string) {
		if conv == kiroSess {
			told.Add(1)
		}
	}
	n.kiro.mu.Unlock()
	return &told
}

func TestKiroAutoPendingWithAutomaticContinueOff(t *testing.T) {
	ws := t.TempDir()
	home := kiroTestHome(t, ws)
	n, _ := startKiroNode(t, home)
	n.cfg.Policy.NetworkResumeLimit = 0
	told := idleCounter(n)
	srv := kirotest.Start(t, kiroToken)
	dialKiroBridge(t, n, []string{ws}, srv.Endpoint(1, ws))
	kiroWait(t, "the window connected", func() bool { return kiroConnected(n) == 1 })
	kiroBusyThenIdle(t, n, srv)
	kiroWait(t, "told once the check (off) is over", func() bool { return told.Load() == 1 })
	if n.kiro.autoPendingFor(kiroSess) {
		t.Fatal("automatic 继续 off must not hold the conversation")
	}
}

func TestKiroAutoPendingCountsEveryExit(t *testing.T) {
	settle, backoff := kiroAutoSettle, kiroAutoBackoff
	kiroAutoSettle = 150 * time.Millisecond
	kiroAutoBackoff = func(int) time.Duration { return 10 * time.Millisecond }
	t.Cleanup(func() { kiroAutoSettle, kiroAutoBackoff = settle, backoff })
	ws := t.TempDir()
	home := kiroTestHome(t, ws)
	n, _ := startKiroNode(t, home)
	n.cfg.Policy.NetworkResumeLimit = 2
	told := idleCounter(n)
	srv := kirotest.Start(t, kiroToken)
	var prompts atomic.Int32
	srv.Prompt = func(_, text string, _ <-chan struct{}) string {
		if text == kiroAutoText {
			prompts.Add(1)
		}
		return "end_turn"
	}
	dialKiroBridge(t, n, []string{ws}, srv.Endpoint(1, ws))
	kiroWait(t, "the window connected", func() bool { return kiroConnected(n) == 1 })
	// a turn that ended well: pending while the check settles, told after
	kiroFailedTurn(t, home, "t1", "", "")
	kiroBusyThenIdle(t, n, srv)
	kiroWait(t, "pending while the check settles", func() bool { return n.kiro.autoPendingFor(kiroSess) })
	kiroWait(t, "told after a good turn", func() bool { return told.Load() == 1 })
	if n.kiro.autoPendingFor(kiroSess) {
		t.Fatal("still pending after the check")
	}
	// a network failure: 继续 goes out, and the check is over afterwards
	kiroFailedTurn(t, home, "t2", "ConnectionResetError", "Your connection was interrupted.")
	kiroBusyThenIdle(t, n, srv)
	kiroWait(t, "继续 sent", func() bool { return prompts.Load() == 1 })
	kiroWait(t, "told after 继续", func() bool { return told.Load() >= 2 && !n.kiro.autoPendingFor(kiroSess) })
	// a quota error left alone is an exit too
	before := told.Load()
	kiroFailedTurn(t, home, "t3", "Error", "You have reached your usage limit for this month.")
	kiroBusyThenIdle(t, n, srv)
	kiroWait(t, "told after a turn left alone", func() bool { return told.Load() > before && !n.kiro.autoPendingFor(kiroSess) })
}

func TestKiroWakeIfIdle(t *testing.T) {
	ws := t.TempDir()
	home := kiroTestHome(t, ws)
	n, _ := startKiroNode(t, home)
	srv := kirotest.Start(t, kiroToken)
	var mu sync.Mutex
	var texts []string
	release := make(chan struct{})
	srv.Prompt = func(_, text string, _ <-chan struct{}) string {
		mu.Lock()
		texts = append(texts, text)
		mu.Unlock()
		<-release
		return "end_turn"
	}
	t.Cleanup(func() { close(release) })
	dialKiroBridge(t, n, []string{ws}, srv.Endpoint(1, ws))
	kiroWait(t, "the window connected", func() bool { return kiroConnected(n) == 1 })
	ctx := context.Background()
	// busy: not sent
	srv.Notify("_kiro/sessions/changed", map[string]any{"upserted": []map[string]any{{"sessionId": kiroSess, "status": "in_progress"}}, "deleted": []string{}})
	kiroWait(t, "busy", func() bool { return kiro.Busy(n.kiro.status(kiroSess)) })
	if sent, err := n.kiroWakeIfIdle(ctx, kiroSess, "wake"); sent || err != nil {
		t.Fatalf("a busy conversation was woken: %v %v", sent, err)
	}
	// waiting on the user: not sent either
	srv.Notify("_kiro/sessions/changed", map[string]any{"upserted": []map[string]any{{"sessionId": kiroSess, "status": "waiting_on_user"}}, "deleted": []string{}})
	kiroWait(t, "waiting", func() bool { return kiro.Waiting(n.kiro.status(kiroSess)) })
	if sent, err := n.kiroWakeIfIdle(ctx, kiroSess, "wake"); sent || err != nil {
		t.Fatalf("a conversation waiting on the user was woken: %v %v", sent, err)
	}
	// an automatic 继续 being decided: not sent
	srv.Notify("_kiro/sessions/changed", map[string]any{"upserted": []map[string]any{{"sessionId": kiroSess, "status": "idle"}}, "deleted": []string{}})
	kiroWait(t, "idle", func() bool { return n.kiro.status(kiroSess) == "idle" && !n.kiro.autoPendingFor(kiroSess) })
	n.kiro.mu.Lock()
	n.kiro.autoPending[kiroSess] = 1
	n.kiro.mu.Unlock()
	if sent, err := n.kiroWakeIfIdle(ctx, kiroSess, "wake"); sent || err != nil {
		t.Fatalf("woken while an automatic 继续 was decided: %v %v", sent, err)
	}
	n.kiro.mu.Lock()
	delete(n.kiro.autoPending, kiroSess)
	n.kiro.autoStreak[kiroSess] = 1 // an automatic 继续 count the wake must leave alone
	n.kiro.mu.Unlock()
	// idle: sent once; a second wake while that send is starting is refused
	if sent, err := n.kiroWakeIfIdle(ctx, kiroSess, "wake"); !sent || err != nil {
		t.Fatalf("an idle conversation was not woken: %v %v", sent, err)
	}
	if sent, _ := n.kiroWakeIfIdle(ctx, kiroSess, "wake"); sent {
		t.Fatal("woken twice while the first turn runs")
	}
	mu.Lock()
	got := append([]string(nil), texts...)
	mu.Unlock()
	if len(got) != 1 || got[0] != "wake" {
		t.Fatalf("prompts: %q", got)
	}
	n.kiro.mu.Lock()
	streak := n.kiro.autoStreak[kiroSess]
	n.kiro.mu.Unlock()
	if streak != 1 {
		t.Fatalf("a wake reset the automatic 继续 count: %d", streak)
	}
}
