package node

import (
	"bufio"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/dsh"
)

func TestDSHBridgeScript(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	if err := exec.Command(nodeBin, "-e", "process.exit(typeof WebSocket==='function'?0:1)").Run(); err != nil {
		t.Skip("node has no global WebSocket")
	}
	n, logs := startDSHNode(t, false)
	dir := t.TempDir()
	for _, name := range []string{"package.json", "index.js", "cordis.patch.yml"} {
		raw, err := os.ReadFile(filepath.Join("..", "dsh", "bridge", name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	key := filepath.Join(dir, "bridge.key")
	if err := os.WriteFile(key, []byte(bridgeKeyHex+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The node test writes its own key. Point the bundle at that file.
	key = n.cfg.DSHBridgeKeyPath()
	conf, _ := json.MarshalIndent(map[string]string{
		"url":     "ws://" + n.LocalAddr().String() + "/dsh-bridge",
		"keyFile": key,
	}, "", "  ")
	if err := os.WriteFile(filepath.Join(dir, "tether.json"), append(conf, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	fixture, err := filepath.Abs(filepath.Join("..", "dsh", "testdata", "session.json"))
	if err != nil {
		t.Fatal(err)
	}
	harness, err := filepath.Abs(filepath.Join("..", "dsh", "testdata", "bridge_harness.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(nodeBin, harness, "serve", dir, fixture)
	cmd.Env = append(os.Environ(), "DSH_PROFILE=desktop", "DSH_HOME="+home, "TETHER_DSH_REQUIRE_MODEL=1")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = &syncBuffer{}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_, _ = cmd.Process.Wait()
	})
	line, _ := bufio.NewReader(stdout).ReadString('\n')
	if !json.Valid([]byte(line)) || !containsAll(line, `"ready":true`) {
		t.Fatalf("harness %s", line)
	}
	waitFor(t, 5*time.Second, func() bool { return containsAll(logs.String(), "dsh bridge connected") })

	raw, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		ID     string      `json:"id"`
		Events []dsh.Event `json:"events"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	want := dsh.Project(doc.Events)
	res, err := doCodex(t, n, "dsh.conversation.read", map[string]any{"id": doc.ID, "limit": 50})
	if err != nil {
		t.Fatal(err)
	}
	var page struct {
		Bubbles    []db.Bubble `json:"bubbles"`
		Generating bool        `json:"generating"`
		Title      string      `json:"title"`
		Asks       []dsh.Ask   `json:"asks"`
	}
	if err := json.Unmarshal(res, &page); err != nil {
		t.Fatal(err)
	}
	if page.Generating != want.Generating || page.Title != want.Title || !reflect.DeepEqual(page.Bubbles, want.Bubbles) {
		t.Fatalf("read bubbles\n got %#v\nwant %#v", page, want.Bubbles)
	}
	if len(page.Asks) != 1 || page.Asks[0].Title != want.Asks[0].Title || page.Asks[0].ToolCallID != "qcall" {
		t.Fatalf("asks %+v", page.Asks)
	}
	const (
		cold    = "session-77777777-7777-4777-8777-777777777777"
		newest  = "session-12121212-1212-4212-8212-121212121212"
		coldSub = "session-15151515-1515-4515-8515-151515151515"
		openID  = "session-66666666-6666-4666-8666-666666666666"
		missing = "session-16161616-1616-4616-8616-161616161616"
		busy    = "session-14141414-1414-4414-8414-141414141414"
	)
	list, err := doCodex(t, n, "dsh.conversations.list", map[string]any{"limit": 20})
	if err != nil || !containsAll(string(list), doc.ID, cold, newest) || containsAll(string(list), "session-22222222", coldSub) {
		t.Fatalf("list %s %v", list, err)
	}
	var listed []struct {
		ID    string `json:"id"`
		Title string `json:"title"`
	}
	if json.Unmarshal(list, &listed) != nil || len(listed) == 0 || listed[0].ID != newest || listed[0].Title != "Newest" {
		t.Fatalf("cold order %+v", listed)
	}
	one, err := doCodex(t, n, "dsh.conversations.list", map[string]any{"limit": 1})
	if err != nil || !containsAll(string(one), newest) || containsAll(string(one), cold) {
		t.Fatalf("limit 1 %s %v", one, err)
	}
	models, err := doCodex(t, n, "dsh.models", map[string]any{})
	if err != nil || !containsAll(string(models), "deepseek-official/deepseek-flash", `"effort":"high"`) {
		t.Fatalf("models %s %v", models, err)
	}
	sent, err := doCodex(t, n, "dsh.conversation.send", map[string]any{
		"id": "session-44444444-4444-4444-8444-444444444444", "text": "go on", "model": "deepseek-official/deepseek-flash", "effort": "max",
	})
	if err != nil || !containsAll(string(sent), `"sent":true`) {
		t.Fatalf("send %s %v", sent, err)
	}
	// An effort alone goes with the model that conversation uses, not with
	// the profile default: "deep" exists only on the model it chose.
	const ownModel = "session-55555555-5555-4555-8555-555555555555"
	sent, err = doCodex(t, n, "dsh.conversation.send", map[string]any{"id": ownModel, "text": "go on", "effort": "deep"})
	if err != nil || !containsAll(string(sent), `"sent":true`) {
		t.Fatalf("effort alone %s %v", sent, err)
	}
	if _, err := doCodex(t, n, "dsh.conversation.send", map[string]any{
		"id": "session-44444444-4444-4444-8444-444444444444", "text": "go on", "effort": "deep",
	}); err == nil || !containsAll(err.Error(), "unknown effort") {
		t.Fatalf("an effort the default model lacks: %v", err)
	}
	coldRead, err := doCodex(t, n, "dsh.conversation.read", map[string]any{"id": cold, "limit": 20})
	if err != nil || !containsAll(string(coldRead), "cold-hello", `"title":"Cold"`) {
		t.Fatalf("cold read %s %v", coldRead, err)
	}
	if _, err := doCodex(t, n, "dsh.conversation.read", map[string]any{"id": missing, "limit": 5}); err == nil || !containsAll(err.Error(), "no such") {
		t.Fatalf("missing read: %v", err)
	}
	coldSent, err := doCodex(t, n, "dsh.conversation.send", map[string]any{
		"id": cold, "text": "reply with: ok", "model": "deepseek-official/deepseek-flash", "effort": "off",
	})
	if err != nil || !containsAll(string(coldSent), `"sent":true`) {
		t.Fatalf("cold send %s %v", coldSent, err)
	}
	// the bridge sees a turn the node had not heard of: the message waits for it
	if res, err := doCodex(t, n, "dsh.conversation.send", map[string]any{"id": busy, "text": "go"}); err != nil || !containsAll(string(res), `"queued":true`) {
		t.Fatalf("busy cold: %s %v", res, err)
	}
	if _, err := doCodex(t, n, "dsh.conversation.send", map[string]any{"id": missing, "text": "go"}); err == nil || !containsAll(err.Error(), "no such") {
		t.Fatalf("missing send: %v", err)
	}
	opened, err := doCodex(t, n, "dsh.interaction.respond", map[string]any{"id": openID, "tool_call_id": "opencall", "text": "Red"})
	if err != nil || !containsAll(string(opened), `"answered":true`) {
		t.Fatalf("open answer %s %v", opened, err)
	}
	continued, err := doCodex(t, n, "dsh.interaction.respond", map[string]any{"id": doc.ID, "tool_call_id": "qcall", "text": "Blue"})
	if err != nil || !containsAll(string(continued), `"answered":true`) {
		t.Fatalf("continued answer %s %v", continued, err)
	}
	if _, err := doCodex(t, n, "dsh.interaction.respond", map[string]any{"id": openID, "tool_call_id": "stuck", "text": "Red"}); err == nil || !containsAll(err.Error(), "not continued") {
		t.Fatalf("open without channel: %v", err)
	}
	gone, err := doCodex(t, n, "dsh.interaction.respond", map[string]any{"id": doc.ID, "tool_call_id": "nope", "text": "Red"})
	if err != nil || !containsAll(string(gone), `"resolved":true`) {
		t.Fatalf("gone answer %s %v", gone, err)
	}

	bad := filepath.Join(t.TempDir(), "bad")
	if err := os.MkdirAll(bad, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"package.json", "index.js"} {
		raw, _ := os.ReadFile(filepath.Join(dir, name))
		if err := os.WriteFile(filepath.Join(bad, name), raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(bad, "tether.json"), []byte(`{"url":"ws://evil.example/dsh-bridge","keyFile":"relative"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(nodeBin, harness, "bad-config", bad).CombinedOutput()
	if err != nil || !containsAll(string(out), `"threw":false`, `"opens":0`) {
		t.Fatalf("bad config: %v %s", err, out)
	}
	out, err = exec.Command(nodeBin, harness, "no-websocket", dir).CombinedOutput()
	if err != nil || !containsAll(string(out), `"threw":false`, `"down":"no-websocket"`) {
		t.Fatalf("no websocket: %v %s", err, out)
	}
}

// Spec N2 (DSH): through a turn the bridge tells the node every tool call
// that is not the question tool, with its name and clipped summary (a
// description first), and its result; whether the model reasons or writes,
// once per change; the question tool stays a question, told once; a result
// still pending is not an end. The node maps each of these in turn.
func TestDSHBridgeForwardsToolCalls(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	dir := t.TempDir()
	for _, name := range []string{"package.json", "index.js", "cordis.patch.yml"} {
		raw, err := os.ReadFile(filepath.Join("..", "dsh", "bridge", name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	key := filepath.Join(dir, "bridge.key")
	if err := os.WriteFile(key, []byte(bridgeKeyHex+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	conf, _ := json.Marshal(map[string]string{"url": "ws://127.0.0.1:9/dsh-bridge", "keyFile": key})
	if err := os.WriteFile(filepath.Join(dir, "tether.json"), conf, 0o600); err != nil {
		t.Fatal(err)
	}
	harness, err := filepath.Abs(filepath.Join("..", "dsh", "testdata", "bridge_harness.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(nodeBin, harness, "events", dir).CombinedOutput()
	var rep struct {
		Events []map[string]any `json:"events"`
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if err != nil || json.Unmarshal([]byte(lines[len(lines)-1]), &rep) != nil {
		t.Fatalf("harness: %v %s", err, out)
	}
	var kinds []string
	for _, ev := range rep.Events {
		k, _ := ev["kind"].(string)
		kinds = append(kinds, k)
		if ev["id"] != dshSess {
			t.Fatalf("event for another session %v", ev)
		}
		if k == "tool" && ev["name"] == "ask_user_question" {
			t.Fatalf("the question tool was told as a tool too: %v", ev)
		}
	}
	want := []string{"generating", "phase", "phase", "tool", "tool_result", "ask", "ask_cleared", "tool", "generating"}
	if !reflect.DeepEqual(kinds, want) {
		t.Fatalf("kinds\n got %v\nwant %v\n%s", kinds, want, out)
	}
	ev := rep.Events
	if ev[1]["phase"] != "thinking" || ev[2]["phase"] != "working" ||
		ev[3]["call_id"] != "t1" || ev[3]["name"] != "execute" || ev[3]["summary"] != "Run the tests" ||
		ev[4]["call_id"] != "t1" || ev[6]["tool_call_id"] != "q1" ||
		ev[7]["call_id"] != "t2" || ev[7]["name"] != "read" || ev[7]["summary"] != "C:/work/app/main.go" {
		t.Fatalf("events %s", out)
	}
	if strings.Contains(string(out), "go test ./...") || strings.Contains(string(out), "PASS") {
		t.Fatalf("a command the description stands for, or a result, went to the node: %s", out)
	}

	n, b := dshRig(t)
	l := collect(t, n, dshSess)
	acts := []string{actWorking, actThinking, actWorking, actTool("execute", "Run the tests"), actWorking, actNull, actWorking, actTool("read", "C:/work/app/main.go"), actNull}
	for i, e := range rep.Events {
		b.event(t, e)
		kiroWait(t, "after "+kinds[i], func() bool { return l.lastActivity(dshSess) == acts[i] })
	}
}

func TestDSHHarnessVersionResolvesFromHostEntry(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	root := t.TempDir()
	host := filepath.Join(root, "host.js")
	if err := os.WriteFile(host, []byte("// host entry\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pkgDir := filepath.Join(root, "node_modules", "@deepseek-ai", "dsh")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "package.json"), []byte("{\"name\":\"@deepseek-ai/dsh\",\"version\":\"0.2.0-rc.2\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	index, err := filepath.Abs(filepath.Join("..", "dsh", "bridge", "index.js"))
	if err != nil {
		t.Fatal(err)
	}
	script := `process.argv[1] = process.env.HOST_ENTRY;
const v = require(process.env.BRIDGE_INDEX).harnessVersion();
if (v !== "0.2.0-rc.2") { console.error(JSON.stringify(v)); process.exit(1); }
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(withoutEnv("NODE_PATH"), "HOST_ENTRY="+host, "BRIDGE_INDEX="+index)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("harness version: %v %s", err, out)
	}

	badRoot := t.TempDir()
	badHost := filepath.Join(badRoot, "host.js")
	if err := os.WriteFile(badHost, []byte("// no package\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	badPkg := filepath.Join(badRoot, "node_modules", "@deepseek-ai", "dsh")
	if err := os.MkdirAll(badPkg, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badPkg, "package.json"), []byte("{\"version\":\"not a version\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	script = `process.argv[1] = process.env.HOST_ENTRY;
const v = require(process.env.BRIDGE_INDEX).harnessVersion();
if (v !== "") { console.error(JSON.stringify(v)); process.exit(1); }
`
	cmd = exec.Command(nodeBin, "-e", script)
	cmd.Env = append(withoutEnv("NODE_PATH"), "HOST_ENTRY="+badHost, "BRIDGE_INDEX="+index)
	out, err = cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("rejected version: %v %s", err, out)
	}
}

func withoutEnv(key string) []string {
	prefix := key + "="
	out := make([]string, 0, len(os.Environ()))
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, prefix) {
			out = append(out, e)
		}
	}
	return out
}

func containsAll(s string, parts ...string) bool {
	for _, p := range parts {
		if !strings.Contains(s, p) {
			return false
		}
	}
	return true
}
