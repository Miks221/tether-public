package node

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/kiro"
	"github.com/Miks221/tether-public/internal/kiro/kirotest"
)

// kiroFailedTurn appends a turn that Kiro ended on the error it showed.
func kiroFailedTurn(t *testing.T, home, turn, errType, message string) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(home, "sessions", "d596dd5e455b1d69", kiroSess, "messages.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	lines := `{"id":"` + turn + `-s","timestamp":"2026-10-23T00:00:02.000Z","payload":{"type":"turn_start","turnId":"` + turn + `"}}` + "\n"
	if errType != "" {
		lines += `{"id":"` + turn + `-e","timestamp":"2026-10-23T00:00:03.000Z","payload":{"type":"session_metadata","key":"displayError","value":{"message":"` + message + `","errorType":"` + errType + `"}}}` + "\n"
	}
	stop := "error"
	if errType == "" {
		stop = "end_turn"
	}
	lines += `{"id":"` + turn + `-x","timestamp":"2026-10-23T00:00:04.000Z","payload":{"type":"turn_end","stopReason":"` + stop + `","turnId":"` + turn + `"}}` + "\n"
	if _, err := f.WriteString(lines); err != nil {
		t.Fatal(err)
	}
}

func TestKiroAutoContinueAfterNetworkError(t *testing.T) {
	settle, backoff := kiroAutoSettle, kiroAutoBackoff
	kiroAutoSettle = 10 * time.Millisecond
	kiroAutoBackoff = func(int) time.Duration { return 10 * time.Millisecond }
	// restored after the node (whose cleanup runs first) has stopped its goroutines
	t.Cleanup(func() { kiroAutoSettle, kiroAutoBackoff = settle, backoff })
	ws := t.TempDir()
	home := kiroTestHome(t, ws)
	n, logs := startKiroNode(t, home)
	n.cfg.Policy.NetworkResumeLimit = 2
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
	busyThenIdle := func() {
		srv.Notify("_kiro/sessions/changed", map[string]any{"upserted": []map[string]any{{"sessionId": kiroSess, "status": "in_progress"}}, "deleted": []string{}})
		kiroWait(t, "busy", func() bool { return kiro.Busy(n.kiro.status(kiroSess)) })
		srv.Notify("_kiro/sessions/changed", map[string]any{"upserted": []map[string]any{{"sessionId": kiroSess, "status": "idle"}}, "deleted": []string{}})
	}
	// a turn that failed on the network: 继续 goes out (after the backoff)
	kiroFailedTurn(t, home, "t1", "ConnectionResetError", "Your connection was interrupted. Please try again in a moment.")
	busyThenIdle()
	kiroWait(t, "the first 继续", func() bool { return prompts.Load() == 1 })
	// the same failed turn reported again is not continued twice
	busyThenIdle()
	time.Sleep(200 * time.Millisecond)
	// a quota error is left alone
	kiroFailedTurn(t, home, "t2", "Error", "You have reached your usage limit for this month.")
	busyThenIdle()
	time.Sleep(200 * time.Millisecond)
	if prompts.Load() != 1 {
		t.Fatalf("继续 sent %d times", prompts.Load())
	}
	// a second network failure in a row: 继续 again (limit 2) ...
	kiroFailedTurn(t, home, "t3", "Error", "Client network socket disconnected before secure TLS connection was established")
	busyThenIdle()
	kiroWait(t, "the second 继续", func() bool { return prompts.Load() == 2 })
	// ... a third one is past the limit
	kiroFailedTurn(t, home, "t4", "ClientNetworkError", "socket hang up")
	busyThenIdle()
	time.Sleep(200 * time.Millisecond)
	if prompts.Load() != 2 {
		t.Fatalf("继续 past the limit: %d", prompts.Load())
	}
	// a turn that ended normally starts the count again
	kiroFailedTurn(t, home, "t5", "", "")
	busyThenIdle()
	time.Sleep(100 * time.Millisecond)
	kiroFailedTurn(t, home, "t6", "ConnectionResetError", "Your connection was interrupted.")
	busyThenIdle()
	kiroWait(t, "继续 after a good turn", func() bool { return prompts.Load() == 3 })
	if strings.Contains(logs.String(), "usage limit") || strings.Contains(logs.String(), "interrupted") {
		t.Fatal("the error text reached the log")
	}
}

func TestKiroAutoContinueGivesWayToANewTurn(t *testing.T) {
	settle, backoff := kiroAutoSettle, kiroAutoBackoff
	kiroAutoSettle = 10 * time.Millisecond
	kiroAutoBackoff = func(int) time.Duration { return 400 * time.Millisecond }
	t.Cleanup(func() { kiroAutoSettle, kiroAutoBackoff = settle, backoff })
	ws := t.TempDir()
	home := kiroTestHome(t, ws)
	n, _ := startKiroNode(t, home)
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
	kiroFailedTurn(t, home, "t1", "ClientNetworkError", "A network error occurred.")
	srv.Notify("_kiro/sessions/changed", map[string]any{"upserted": []map[string]any{{"sessionId": kiroSess, "status": "in_progress"}}, "deleted": []string{}})
	kiroWait(t, "busy", func() bool { return kiro.Busy(n.kiro.status(kiroSess)) })
	srv.Notify("_kiro/sessions/changed", map[string]any{"upserted": []map[string]any{{"sessionId": kiroSess, "status": "idle"}}, "deleted": []string{}})
	// the owner goes on in Kiro while the node waits out the backoff
	time.Sleep(100 * time.Millisecond)
	f, err := os.OpenFile(filepath.Join(home, "sessions", "d596dd5e455b1d69", kiroSess, "messages.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(`{"id":"t2-s","timestamp":"2026-10-23T00:00:05.000Z","payload":{"type":"turn_start","turnId":"t2"}}` + "\n")
	f.Close()
	time.Sleep(600 * time.Millisecond)
	if prompts.Load() != 0 {
		t.Fatal("继续 sent over a turn the owner started")
	}
}

func TestKiroTurnErrorRetryable(t *testing.T) {
	yes := []kiro.TurnError{
		{Type: "ConnectionResetError"}, {Type: "ClientNetworkError"}, {Type: "ModelThrottleError"},
		{Type: "Error", Message: "Something went wrong: [Error] Failed to establish a socket connection to proxies: PROXY 127.0.0.1:7890"},
		{Type: "Error", Message: "Client network socket disconnected before secure TLS connection was established"},
		{Type: "ERR_SSL_BAD_DECRYPT", Message: "Something went wrong: [Error] 1:error:1e000065:Cipher functions:OPENSSL_internal:BAD_DECRYPT"},
		{Type: "USER_ENVIRONMENT_ERROR", Message: "Something went wrong: [USER_ENVIRONMENT_ERROR] AuthService client: Network related issue: timeout of 30000ms exceeded"},
		{Type: "Error", Message: "read ECONNRESET"}, {Type: "Error", Message: "connect ETIMEDOUT 1.2.3.4:443"},
		{Type: "Error", Message: "socket hang up"}, {Type: "Error", Message: "TypeError: fetch failed"},
	}
	no := []kiro.TurnError{
		{Type: "InvalidModelError", Message: "The selected model is not available. Please try again."},
		{Type: "ImageValidationError", Message: "At least one of the image dimensions exceed max allowed size"},
		{Type: "Error", Message: "You have reached your usage limit; try again next month"},
		{Type: "Error", Message: "Your billing information needs attention; the network is fine"},
		{Type: "Error", Message: "Something went wrong. Please try again."},
		{Type: "Error", Message: "Something unexpected"}, {},
	}
	for _, e := range yes {
		if !e.Retryable() {
			t.Errorf("%+v should be continued", e)
		}
	}
	for _, e := range no {
		if e.Retryable() {
			t.Errorf("%+v should not", e)
		}
	}
}
