package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/launch"
	"github.com/Miks221/tether-public/internal/node"
)

// fakeCursor stands in for the Cursor process so no CLI test can reach the
// real one (a prompt deeplink would otherwise go to the installed Cursor).
type fakeCursor struct {
	mu      sync.Mutex
	running bool
	opened  []string
	urls    []string
}

func (f *fakeCursor) Find() (launch.Process, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return launch.Process{PID: 4242}, f.running, nil
}
func (f *fakeCursor) Launch(context.Context, ...string) (launch.Process, error) {
	return launch.Process{PID: 4242}, nil
}
func (f *fakeCursor) Restart(context.Context) (launch.Process, error) {
	return launch.Process{PID: 4243}, nil
}
func (f *fakeCursor) Open(_ context.Context, p string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.opened = append(f.opened, p)
	return nil
}
func (f *fakeCursor) OpenURL(_ context.Context, u string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.urls = append(f.urls, u)
	return nil
}
func (f *fakeCursor) Version() string { return "3.23.12" }
func (f *fakeCursor) DebugPort() int  { return 0 }

// startCLINode runs a node in this process and returns a client config
// pointing at the port it bound.
func startCLINode(t *testing.T, edit ...func(*config.Node)) (*node.Node, *fakeCursor, string) {
	t.Helper()
	cfgPath, _ := writeTestConfig(t, "127.0.0.1:0")
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range edit {
		e(&cfg)
	}
	n, err := node.New(cfg, node.Options{Version: "test", Logger: slog.New(slog.NewJSONHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	fc := &fakeCursor{running: true}
	n.SetCursor(fc)
	if err := n.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Close)
	client := filepath.Join(t.TempDir(), "client.toml")
	body := fmt.Sprintf("[listen]\nlocal = %q\n\n[paths]\nconfig = %q\nstate = %q\n", n.LocalAddr().String(), cfg.Paths.Config, cfg.Paths.State)
	if err := os.WriteFile(client, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return n, fc, client
}

func tether(t *testing.T, stdin string, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(args, strings.NewReader(stdin), &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestCLIStatus(t *testing.T) {
	_, _, cfg := startCLINode(t)
	code, out, errOut := tether(t, "", "status", "--config", cfg)
	if code != 0 || !strings.Contains(out, "running, pid 4242, version 3.23.12") || !strings.Contains(out, "not connected") {
		t.Fatalf("exit %d\n%s%s", code, out, errOut)
	}
	if strings.Contains(out, "relay") {
		t.Fatalf("a node without [relay] shows a relay:\n%s", out)
	}
	code, out, _ = tether(t, "", "status", "--config", cfg, "--json")
	var st map[string]any
	if code != 0 || json.Unmarshal([]byte(out), &st) != nil || st["running"] != true {
		t.Fatalf("--json: %d %s", code, out)
	}
}

func TestStatusShowsTheRelay(t *testing.T) {
	for st, want := range map[relayStatus]string{
		{Configured: true, Connected: true}:                                     "connected",
		{Configured: true, LastError: "closed by the relay: 4401 node-unknown"}: "not connected: closed by the relay: 4401 node-unknown",
		{Configured: true}: "not connected",
	} {
		if got := st.String(); got != want {
			t.Errorf("%+v: %q, want %q", st, got, want)
		}
	}
}

// Spec: 别的对话新建对话 — `tether new --workspace <path> --prompt <text>`
// opens a chat with the prompt and answers ok.
func TestCLINewOpensAChatWithThePrompt(t *testing.T) {
	_, fc, cfg := startCLINode(t)
	ws := t.TempDir()
	code, out, errOut := tether(t, "", "new", "--config", cfg, "--workspace", ws, "--prompt", "draft the README")
	if code != 0 || !strings.HasPrefix(out, "ok") {
		t.Fatalf("exit %d\n%s%s", code, out, errOut)
	}
	fc.mu.Lock()
	defer fc.mu.Unlock()
	if len(fc.opened) != 0 {
		t.Fatalf("a folder never gets a window of its own: %v", fc.opened)
	}
	if len(fc.urls) != 1 || !strings.HasPrefix(fc.urls[0], "cursor://anysphere.cursor-deeplink/prompt?") || !strings.Contains(fc.urls[0], "draft") || !strings.Contains(fc.urls[0], "workspace="+url.QueryEscape(filepath.Base(ws))) {
		t.Fatalf("deeplink %v", fc.urls)
	}
	if code, _, errOut := tether(t, "", "new", "--config", cfg); code != 2 || !strings.Contains(errOut, "required") {
		t.Fatalf("new without a prompt: %d %s", code, errOut)
	}
}

func TestCLISendQueueAndContinue(t *testing.T) {
	n, _, cfg := startCLINode(t)
	if _, err := n.Hook(context.Background(), "afterAgentThought", json.RawMessage(`{"conversation_id":"c1","generation_id":"g1","text":"t"}`)); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := tether(t, "", "send", "--config", cfg, "--conversation", "c1", "first", "message")
	if code != 0 || !strings.Contains(out, "queued at position 1") {
		t.Fatalf("send while generating: %d %s%s", code, out, errOut)
	}
	if code, out, _ = tether(t, "second message from stdin\n", "send", "--config", cfg, "--conversation", "c1", "-"); code != 0 || !strings.Contains(out, "position 2") {
		t.Fatalf("stdin send: %d %s", code, out)
	}
	code, out, _ = tether(t, "", "queue", "list", "--config", cfg, "--conversation", "c1", "--json")
	var listed struct {
		Items []struct {
			ItemID  string `json:"item_id"`
			Preview string `json:"preview"`
		} `json:"items"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &listed) != nil || len(listed.Items) != 2 || listed.Items[1].Preview != "second message from stdin" {
		t.Fatalf("queue list: %d %s", code, out)
	}
	items := listed.Items
	if code, _, errOut = tether(t, "", "queue", "edit", "--config", cfg, "--conversation", "c1", "--item", items[0].ItemID, "first message edited"); code != 0 {
		t.Fatalf("edit: %s", errOut)
	}
	if code, _, errOut = tether(t, "second message edited from stdin\n", "queue", "edit", "--config", cfg, "--conversation", "c1", "--item", items[1].ItemID, "-"); code != 0 {
		t.Fatalf("stdin edit: %s", errOut)
	}
	if got := n.Queue.List("c1"); len(got) != 2 || got[0].Text != "first message edited" || got[1].Text != "second message edited from stdin" {
		t.Fatalf("after edit %+v", got)
	}
	if code, _, errOut = tether(t, "", "queue", "move", "--config", cfg, "--conversation", "c1", "--item", items[1].ItemID, "--position", "1"); code != 0 {
		t.Fatalf("move: %s", errOut)
	}
	code, out, _ = tether(t, "", "queue", "list", "--config", cfg, "--conversation", "c1")
	if code != 0 || !regexp.MustCompile(`(?m)^1\s+`+items[1].ItemID+`\s`).MatchString(out) {
		t.Fatalf("after move:\n%s", out)
	}
	if code, _, _ = tether(t, "", "queue", "cancel", "--config", cfg, "--conversation", "c1", "--item", items[0].ItemID); code != 0 {
		t.Fatal("cancel")
	}
	if code, out, _ = tether(t, "", "continue", "--config", cfg, "--conversation", "c1"); code != 0 || !strings.Contains(out, "queued at position 2") {
		t.Fatalf("continue while generating: %d %s", code, out)
	}
	if got := n.Queue.List("c1"); len(got) != 2 || got[1].Text != "继续" {
		t.Fatalf("queue %+v", got)
	}
	// usage errors and node refusals
	for _, args := range [][]string{
		{"send", "--config", cfg, "--conversation", "c1"},
		{"queue", "move", "--config", cfg, "--conversation", "c1", "--item", "x"},
		{"queue", "edit", "--config", cfg, "--conversation", "c1", "--item", "x"},
		{"queue", "list", "--config", cfg},
		{"queue", "frobnicate"},
	} {
		if code, _, _ := tether(t, "", args...); code != 2 {
			t.Fatalf("%v: exit %d, want usage error 2", args, code)
		}
	}
	code, _, errOut = tether(t, "", "queue", "cancel", "--config", cfg, "--conversation", "c1", "--item", "no-such-item")
	if code != 1 || !strings.Contains(errOut, "bad_request") {
		t.Fatalf("unknown item: %d %s", code, errOut)
	}
}

func TestCLIModelsNeedsTheBridge(t *testing.T) {
	_, _, cfg := startCLINode(t)
	for _, args := range [][]string{
		{"models", "--config", cfg},
		{"models", "--config", cfg, "--conversation", "c1", "--set", "gpt-5"},
	} {
		if code, _, errOut := tether(t, "", args...); code != 1 || !strings.Contains(errOut, "bridge not connected") {
			t.Fatalf("%v: %d %s", args, code, errOut)
		}
	}
	if code, _, errOut := tether(t, "", "models", "--config", cfg, "--set", "a b"); code != 1 || !strings.Contains(errOut, "bad_request") {
		t.Fatalf("malformed model: %d %s", code, errOut)
	}
	if code, _, _ := tether(t, "", "models", "--config", cfg, "extra"); code != 2 {
		t.Fatalf("extra argument: exit %d, want 2", code)
	}
}

func TestCLIWindowToolsNeedTheBridge(t *testing.T) {
	_, _, cfg := startCLINode(t)
	for _, verb := range []string{"reload", "inspect"} {
		if code, _, errOut := tether(t, "", "cursor", verb, "--config", cfg); code != 1 || !strings.Contains(errOut, "bridge not connected") {
			t.Fatalf("cursor %s: %d %s", verb, code, errOut)
		}
		if code, _, _ := tether(t, "", "cursor", verb, "--config", cfg, "extra"); code != 2 {
			t.Fatalf("cursor %s extra: exit %d, want 2", verb, code)
		}
	}
}

func TestCLIPairIssuesACode(t *testing.T) {
	_, _, cfg := startCLINode(t)
	code, out, errOut := tether(t, "", "pair", "--config", cfg)
	if code != 0 || !regexp.MustCompile(`pairing code [0-9]{8} \(single use, valid until`).MatchString(out) {
		t.Fatalf("exit %d\n%s%s", code, out, errOut)
	}
	if !strings.Contains(out, "listen.tailnet is not set") {
		t.Fatalf("pair must say the node is not reachable yet:\n%s", out)
	}
}

func TestCLICursorEffort(t *testing.T) {
	var mu sync.Mutex
	var got modelCall
	result := `{"sent":true,"conversation":"c-new"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/local/rpc" || r.Header.Get("Authorization") != "Bearer "+testToken {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		mu.Lock()
		got = modelCall{}
		_ = json.NewDecoder(r.Body).Decode(&got)
		body := result
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":` + body + `}`))
	}))
	defer srv.Close()
	cfg, state := writeTestConfig(t, strings.TrimPrefix(srv.URL, "http://"))
	writeToken(t, state, testToken)
	runVerb := func(args ...string) (modelCall, int, string, string) {
		t.Helper()
		mu.Lock()
		got = modelCall{}
		mu.Unlock()
		var out, errOut bytes.Buffer
		code := run(append([]string{args[0], "--config", cfg}, args[1:]...), strings.NewReader(""), &out, &errOut)
		mu.Lock()
		defer mu.Unlock()
		return got, code, out.String(), errOut.String()
	}
	got, code, out, errOut := runVerb("send", "--conversation", "c1", "--model", "grok-synth", "--effort", "xhigh", "go", "on")
	want := modelCall{Action: "conversation.send", Args: map[string]any{"id": "c1", "text": "go on", "model": "grok-synth", "effort": "xhigh"}}
	if code != 0 || !reflect.DeepEqual(got, want) || !strings.Contains(out, "sent") {
		t.Fatalf("send: exit %d %+v\n%s%s", code, got, out, errOut)
	}
	if _, code, _, errOut = runVerb("send", "--conversation", "c1", "--effort", "high", "go"); code != 2 || !strings.Contains(errOut, "--effort needs --model") {
		t.Fatalf("effort without a model: exit %d %s", code, errOut)
	}
	got, code, _, errOut = runVerb("continue", "--conversation", "c1", "--model", "grok-synth", "--effort", "low")
	want = modelCall{Action: "agent.continue", Args: map[string]any{"id": "c1", "model": "grok-synth", "effort": "low"}}
	if code != 0 || !reflect.DeepEqual(got, want) {
		t.Fatalf("continue: exit %d %+v %s", code, got, errOut)
	}
	got, code, _, errOut = runVerb("new", "--prompt", "start", "--model", "grok-synth", "--effort", "medium")
	want = modelCall{Action: "conversation.new", Args: map[string]any{"prompt": "start", "model": "grok-synth", "effort": "medium"}}
	if code != 0 || !reflect.DeepEqual(got, want) {
		t.Fatalf("new: exit %d %+v %s", code, got, errOut)
	}
	got, code, _, errOut = runVerb("models", "--conversation", "c1", "--set", "grok-synth", "--effort", "high")
	want = modelCall{Action: "cursor.model.select", Args: map[string]any{"id": "c1", "model_id": "grok-synth", "effort": "high"}}
	if code != 0 || !reflect.DeepEqual(got, want) {
		t.Fatalf("models --set: exit %d %+v %s", code, got, errOut)
	}
	if _, code, _, errOut = runVerb("models", "--effort", "high"); code != 2 || !strings.Contains(errOut, "--effort needs --set") {
		t.Fatalf("effort without --set: exit %d %s", code, errOut)
	}
	mu.Lock()
	result = `{"conversation":"c1","current":{"model_id":"grok-synth","effort":"low","max_mode":false},"models":[` +
		`{"id":"grok-synth","display":"Grok Synth","efforts":["low","high"],"default_effort":"high"}]}`
	mu.Unlock()
	_, code, out, errOut = runVerb("models", "--conversation", "c1")
	if code != 0 || !strings.Contains(out, "low high*") || !strings.Contains(out, "effort low") {
		t.Fatalf("models list: exit %d\n%s%s", code, out, errOut)
	}
}

func TestCLIWhenNodeIsDown(t *testing.T) {
	cfg, _ := writeTestConfig(t, freeAddr(t))
	for _, args := range [][]string{{"status"}, {"list"}, {"send", "--conversation", "c1", "hi"}, {"pair"}} {
		// --config right after the verb: after send's text it would be text
		code, _, errOut := tether(t, "", append([]string{args[0], "--config", cfg}, args[1:]...)...)
		if code != 1 || !strings.Contains(errOut, "node is not running") {
			t.Fatalf("%v: %d %s", args, code, errOut)
		}
	}
	_, state := writeTestConfig(t, freeAddr(t))
	writeToken(t, state, testToken) // token left behind, nothing listening
	cfg2 := filepath.Join(filepath.Dir(state), "node.toml")
	if code, _, errOut := tether(t, "", "status", "--config", cfg2); code != 1 || !strings.Contains(errOut, "node is not running") {
		t.Fatalf("stale token: %d %s", code, errOut)
	}
}

func TestCLIUsage(t *testing.T) {
	_, _, cfg := startCLINode(t)
	code, out, errOut := tether(t, "", "usage", "--config", cfg)
	if code != 0 {
		t.Fatalf("exit %d\n%s%s", code, out, errOut)
	}
	for _, word := range []string{"cursor", "kiro", "antigravity", "codex", "dsh", "not-logged-in", "unavailable", "disabled"} {
		if !strings.Contains(out, word) {
			t.Fatalf("missing %s\n%s", word, out)
		}
	}
	code, out, errOut = tether(t, "", "usage", "--config", cfg, "--json")
	var arr []map[string]any
	if code != 0 || json.Unmarshal([]byte(out), &arr) != nil || len(arr) != 5 {
		t.Fatalf("json %d %s%s", code, out, errOut)
	}
	code, out, errOut = tether(t, "", "usage", "cursor", "--config", cfg, "--json")
	var one map[string]any
	if code != 0 || json.Unmarshal([]byte(out), &one) != nil || one["app"] != "cursor" {
		t.Fatalf("one %d %s%s", code, out, errOut)
	}
	code, _, errOut = tether(t, "", "usage", "--config", cfg, "--node", "http://127.0.0.1:1")
	if code == 0 || strings.Contains(errOut, "not accepted") {
		t.Fatalf("remote flag: %d %s", code, errOut)
	}
}

// byNameCaps is capability.ByNameOnly as the help and the answers name them.
func byNameCaps() []string {
	var out []string
	for _, a := range capability.ByNameOnly {
		out = append(out, string(a))
	}
	return out
}

func hasAll(s string, words ...string) bool {
	for _, w := range words {
		if !strings.Contains(s, w) {
			return false
		}
	}
	return true
}

// Every help text that says what "*" means names the two exceptions, and
// granting "*" (to a device or the account) says they still need a name.
func TestGrantStarHintsByName(t *testing.T) {
	_, _, cfg := startCLINode(t)
	if code, out, _ := tether(t, "", "help"); code != 0 || !hasAll(out, byNameCaps()...) {
		t.Fatalf("tether help: %d\n%s", code, out)
	}
	if code, _, errOut := tether(t, "", "devices"); code != 2 || !hasAll(errOut, byNameCaps()...) {
		t.Fatalf("devices usage: %d\n%s", code, errOut)
	}
	if code, _, errOut := tether(t, "", "grants", "frobnicate"); code != 2 || !hasAll(errOut, byNameCaps()...) {
		t.Fatalf("grants usage: %d\n%s", code, errOut)
	}
	code, out, _ := tether(t, "", "capabilities", "--config", cfg)
	if code != 0 || !strings.Contains(out, `the grant "*" stands for every action`) || !hasAll(out, byNameCaps()...) || !strings.Contains(out, "by name only") {
		t.Fatalf("capabilities: %d\n%s", code, out)
	}

	phone, _ := addDevice(t, cfg, "test phone", capability.DefaultSet())
	code, out, errOut := tether(t, "", "devices", "grant", phone.ID(), "*", "--config", cfg)
	if code != 0 || !strings.Contains(out, "now has every action") || !hasAll(out, byNameCaps()...) || !strings.Contains(out, "by name") {
		t.Fatalf("devices grant *: %d %s%s", code, out, errOut)
	}
	code, out, errOut = tether(t, "", "grants", "grant", "*", "--config", cfg)
	if code != 0 || !hasAll(out, byNameCaps()...) || !strings.Contains(out, "by name") {
		t.Fatalf("grants grant *: %d %s%s", code, out, errOut)
	}
}

// The help and the hints are made from capability.ByNameOnly, not written
// out: an entry added to the table shows up in every one of them.
func TestHelpFollowsByNameOnly(t *testing.T) {
	saved := capability.ByNameOnly
	t.Cleanup(func() { capability.ByNameOnly = saved })
	capability.ByNameOnly = append(append([]capability.Action{}, saved...), "cursor.test.byname")
	_, _, cfg := startCLINode(t)
	phone, _ := addDevice(t, cfg, "test phone", capability.DefaultSet())
	for _, args := range [][]string{
		{"help"},
		{"devices"},
		{"grants", "frobnicate"},
		{"capabilities", "--config", cfg},
		{"devices", "grant", phone.ID(), "*", "--config", cfg},
		{"grants", "grant", "*", "--config", cfg},
	} {
		_, out, errOut := tether(t, "", args...)
		for _, a := range capability.ByNameOnly {
			if !strings.Contains(out+errOut, string(a)) {
				t.Fatalf("%v does not name %s:\n%s%s", args, a, out, errOut)
			}
		}
	}
}

// grants show and devices list put the by-name actions on their own,
// apart from "*" and the other grants.
func TestGrantsShowListsByName(t *testing.T) {
	first, second := string(capability.ByNameOnly[0]), string(capability.ByNameOnly[1])
	_, _, cfg := startCLINode(t)
	code, out, errOut := tether(t, "", "grants", "grant", first, "--config", cfg)
	if code != 0 {
		t.Fatalf("grants grant: %d %s%s", code, out, errOut)
	}
	code, out, errOut = tether(t, "", "grants", "show", "--config", cfg)
	var main, named string
	for _, line := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(line, "account grants:"):
			main = line
		case strings.HasPrefix(line, "granted by name:"):
			named = line
		}
	}
	if code != 0 || !strings.Contains(main, "every action") || strings.Contains(main, first) ||
		!strings.Contains(named, first) || strings.Contains(named, second) {
		t.Fatalf("grants show: %d\n%s%s", code, out, errOut)
	}

	star, _ := addDevice(t, cfg, "test star", capability.Set{capability.Any: true, capability.Action(second): true})
	plain, _ := addDevice(t, cfg, "test plain", capability.Set{capability.ConversationsList: true, capability.Action(first): true})
	code, out, errOut = tether(t, "", "devices", "list", "--config", cfg)
	if code != 0 {
		t.Fatalf("devices list: %d %s%s", code, out, errOut)
	}
	for _, line := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(line, star.ID()):
			if !strings.Contains(line, "every action (*)") || !strings.Contains(line, "by name: "+second) {
				t.Fatalf("device with * and a name:\n%s", out)
			}
		case strings.HasPrefix(line, plain.ID()):
			if !strings.Contains(line, "conversations.list") || strings.Contains(line, ","+first) || !strings.Contains(line, "by name: "+first) {
				t.Fatalf("device with a list and a name:\n%s", out)
			}
		}
	}
}

// tether devices inherit says which by-name actions the device keeps, and
// which it holds because the account grants name them (a denial it had is
// gone with the move).
func TestInheritEchoListsByName(t *testing.T) {
	_, _, cfg := startCLINode(t)
	grants := capability.DefaultSet()
	for _, a := range capability.ByNameOnly {
		grants[a] = true
	}
	phone, devices := addDevice(t, cfg, "test phone", grants)
	code, out, errOut := tether(t, "", "devices", "inherit", phone.ID(), "--config", cfg)
	if code != 0 || !strings.Contains(out, "holds the account grants") || !strings.Contains(out, "kept by name") || !hasAll(out, byNameCaps()...) ||
		strings.Contains(out, "through the account") {
		t.Fatalf("inherit: %d %s%s", code, out, errOut)
	}
	raw, _ := os.ReadFile(devices)
	for _, a := range capability.ByNameOnly {
		if !strings.Contains(string(raw), `"`+string(a)+`"`) {
			t.Fatalf("devices.json after inherit:\n%s", raw)
		}
	}
	// nothing to keep, nothing named by the account: no such lines
	other, _ := addDevice(t, cfg, "test other", capability.DefaultSet())
	if code, out, errOut = tether(t, "", "devices", "inherit", other.ID(), "--config", cfg); code != 0 || strings.Contains(out, "kept by name") || strings.Contains(out, "through the account") {
		t.Fatalf("inherit without names: %d %s%s", code, out, errOut)
	}
	// the account names one: a device that keeps the other says it holds that one through the account
	first, second := string(capability.ByNameOnly[0]), string(capability.ByNameOnly[1])
	if code, out, errOut = tether(t, "", "grants", "grant", first, "--config", cfg); code != 0 {
		t.Fatalf("grants grant: %d %s%s", code, out, errOut)
	}
	third, _ := addDevice(t, cfg, "test third", capability.Set{capability.ConversationsList: true, capability.Action(second): true})
	code, out, errOut = tether(t, "", "devices", "inherit", third.ID(), "--config", cfg)
	var kept, via string
	for _, line := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(line, "kept by name"):
			kept = line
		case strings.Contains(line, "through the account"):
			via = line
		}
	}
	if code != 0 || !strings.Contains(kept, second) || strings.Contains(kept, first) || !strings.Contains(via, first) || strings.Contains(via, second) {
		t.Fatalf("inherit with the account naming one: %d %s%s", code, out, errOut)
	}
}

func TestListTextShowsTruncation(t *testing.T) {
	raw := json.RawMessage(`{"conversations":[{"id":"c1","title":"Kept","workspace":"/work/glass","updated_at":20000,"status":"none"}],"truncated":true}`)
	var buf bytes.Buffer
	printListText(&buf, raw)
	out := buf.String()
	if strings.Contains(out, "no conversations") || !strings.Contains(out, "c1") || !strings.Contains(out, "Kept") || !strings.Contains(out, "stopped before the old library was fully read") {
		t.Fatalf("truncated text:\n%s", out)
	}
	buf.Reset()
	printAnswer(&buf, raw, true, printListText)
	if strings.Contains(buf.String(), "no conversations") || strings.Contains(buf.String(), "stopped before the old library was fully read") || !strings.Contains(buf.String(), `"truncated": true`) {
		t.Fatalf("--json:\n%s", buf.String())
	}
	buf.Reset()
	printListText(&buf, json.RawMessage(`[{"id":"c1","title":"Kept","updated_at":20000,"status":"none"}]`))
	if strings.Contains(buf.String(), "no conversations") || strings.Contains(buf.String(), "stopped before") || !strings.Contains(buf.String(), "c1") {
		t.Fatalf("bare array:\n%s", buf.String())
	}
	buf.Reset()
	printListText(&buf, json.RawMessage(`[]`))
	if buf.String() != "no conversations\n" {
		t.Fatalf("empty: %q", buf.String())
	}
}
