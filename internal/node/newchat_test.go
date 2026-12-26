package node

import (
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/protocol"
)

func TestConversationNewDispatchesAPromptDeeplink(t *testing.T) {
	n, logs := newTestNode(t)
	fc := &fakeCursor{running: true, pid: 7}
	n.SetCursor(fc)
	n.newChatDelay = 0
	ws := filepath.Join(t.TempDir(), "proj-a")
	if err := os.MkdirAll(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	res, err := call(t, n, "conversation.new", `{"workspace":`+jsonString(ws)+`,"prompt":"写一个 README & 测试"}`)
	if err != nil {
		t.Fatal(err)
	}
	if m := res.(map[string]any); m["opened"] != true {
		t.Fatalf("result %v", res)
	}
	if len(fc.opened) != 0 {
		t.Fatalf("a folder never gets a window of its own: %v", fc.opened)
	}
	if len(fc.urls) != 1 {
		t.Fatalf("deeplinks: %v", fc.urls)
	}
	u, _ := url.Parse(fc.urls[0])
	if u.Host != "anysphere.cursor-deeplink" || u.Path != "/prompt" || u.Query().Get("text") != "写一个 README & 测试" || u.Query().Get("workspace") != "proj-a" {
		t.Fatalf("deeplink %s", fc.urls[0])
	}
	if strings.Contains(logs.String(), "README") {
		t.Fatal("prompt text leaked into the log")
	}
}

func TestConversationNewWithoutWorkspaceAndColdCursor(t *testing.T) {
	n, _ := newTestNode(t)
	fc := &fakeCursor{}
	n.SetCursor(fc)
	n.newChatDelay = 0
	if _, err := call(t, n, "conversation.new", `{"prompt":"hello"}`); err != nil {
		t.Fatal(err)
	}
	if fc.launches != 1 || len(fc.opened) != 0 || len(fc.urls) != 1 || strings.Contains(fc.urls[0], "workspace=") {
		t.Fatalf("cold start: launches %d opened %v urls %v", fc.launches, fc.opened, fc.urls)
	}
}

// Once the window has pressed New Agent, a prompt that did not go out is
// reported as unavailable and no deeplink follows: Cursor's confirmation
// dialog would land on top of the half-made chat. A window that did not act
// (no New Agent button: not-found) still leaves it to the deeplink.
func TestConversationNewAfterTheBridgeActed(t *testing.T) {
	n, logs := startBridgeNodeLogs(t)
	fc := &fakeCursor{running: true}
	n.SetCursor(fc)
	n.newChatDelay = 0
	ws := t.TempDir()
	fb, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{Workspace: workspaceURIPath(ws), WindowID: 1})
	if err != nil {
		t.Fatal(err)
	}
	fb.send(BridgeState{Active: "c1", InputReady: true, Focused: true})
	waitFor(t, time.Second, func() bool { return n.br.Connected() })
	answer := func(reason string) {
		fb.mu.Lock()
		fb.reply = func(string, json.RawMessage) (any, string) { return nil, reason }
		fb.mu.Unlock()
	}
	args := `{"workspace":` + jsonString(ws) + `,"prompt":"draft the README"}`
	for _, reason := range []string{"failed: send did not take", "failed: no new composer appeared", "failed: not-found"} {
		answer(reason)
		res, err := call(t, n, "conversation.new", args)
		var pe *protocol.Error
		if !errors.As(err, &pe) || pe.Code != protocol.CodeUnavailable || !strings.Contains(pe.Message, "prompt was not sent") {
			t.Fatalf("%s: %v %v, want unavailable saying the prompt was not sent", reason, res, err)
		}
		if len(fc.urls) != 0 || len(fc.opened) != 0 {
			t.Fatalf("%s: the deeplink must not follow: opened %v, urls %v", reason, fc.opened, fc.urls)
		}
	}
	if got := strings.Count(logs.String(), "prompt not sent"); got != 3 || strings.Contains(logs.String(), "README") {
		t.Fatalf("want 3 warnings without the prompt text, got %d: %s", got, logs.String())
	}
	// a window that is reloading answers busy: no deeplink into it either
	answer("busy")
	if _, err := call(t, n, "conversation.new", args); code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "reloading") || len(fc.urls) != 0 {
		t.Fatalf("busy: %v, urls %v; want unavailable and no deeplink", err, fc.urls)
	}
	// a draft in front holding text: the deeplink would land on it too
	answer("draft")
	if _, err := call(t, n, "conversation.new", args); code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "unsent draft") || len(fc.urls) != 0 {
		t.Fatalf("draft: %v, urls %v; want unavailable and no deeplink", err, fc.urls)
	}
	// Cursor still making another new agent: a deeplink would land on it
	answer("creating")
	if _, err := call(t, n, "conversation.new", args); code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "still making a new agent") || len(fc.urls) != 0 {
		t.Fatalf("creating: %v, urls %v; want unavailable and no deeplink", err, fc.urls)
	}
	answer("not-found")
	res, err := call(t, n, "conversation.new", args)
	if err != nil || res.(map[string]any)["needs_confirmation"] != true || len(fc.urls) != 1 {
		t.Fatalf("not-found: %v %v %v, want the deeplink fallback", res, err, fc.urls)
	}
	if ops := fb.opList(); len(ops) != 7 {
		t.Fatalf("window ops %v, want one new_chat per request", ops)
	}
}

func TestConversationNewRejects(t *testing.T) {
	n, _ := newTestNode(t)
	fc := &fakeCursor{running: true}
	n.SetCursor(fc)
	file := filepath.Join(t.TempDir(), "team.code-workspace")
	if err := os.WriteFile(file, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		`{"prompt":"x","workspace":` + jsonString(file) + `}`,
		`{"prompt":""}`,
		`{"prompt":"   "}`,
		`{"prompt":"` + strings.Repeat("a", 10001) + `"}`,
		`{"prompt":"x","workspace":"relative/path"}`,
		`{"prompt":"x","workspace":"\\\\host\\share"}`,
	} {
		if _, err := call(t, n, "conversation.new", bad); code(err) != protocol.CodeBadRequest {
			t.Fatalf("%.60s: %v", bad, err)
		}
	}
	if len(fc.urls) != 0 || len(fc.opened) != 0 {
		t.Fatal("rejected requests must not reach Cursor")
	}
}

func TestWorkspaceName(t *testing.T) {
	for in, want := range map[string]string{
		filepath.Join("C:", "w", "proj-a"):                            "proj-a",
		filepath.Join("C:", "w", "proj-a") + string(os.PathSeparator): "proj-a",
		filepath.Join("C:", "w", "team.code-workspace"):               "team",
	} {
		if got := workspaceName(in); got != want {
			t.Fatalf("%q: %q want %q", in, got, want)
		}
	}
}
