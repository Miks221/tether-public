package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/plugin"
	"github.com/Miks221/tether-public/internal/protocol"
)

func TestPluginCursorActivity(t *testing.T) {
	n, _ := newPluginNode(t, Options{})
	bin := buildFakePlugin(t)
	for _, id := range []string{"basic", "detail", "legacy"} {
		var extra string
		var perms []string
		if id != "legacy" {
			perms = []string{"cursor.activity"}
			caps := `"cursor.activity.live"`
			if id == "detail" {
				caps += `,"cursor.activity.thinking","cursor.activity.tools"`
			}
			extra = "[requires]\ncapabilities = [" + caps + "]\n"
		}
		dir := stageFake(t, bin, id, "service", "30s", perms, extra)
		mustRaw(t, n, Caller{}, "plugin.install", map[string]any{"dir": dir})
		waitFor(t, underLoad, func() bool {
			status := mustRaw(t, n, Caller{}, "plugin.status", map[string]any{"id": id})
			return strings.Contains(status, `"status":"running"`) && (id == "legacy" || strings.Contains(status, `"state":"subscribed"`))
		})
	}
	n.setActivity("codex", "foreign", &activityThinking)
	n.setActivity(hostCursor, "desk", &activityThinking)
	waitFor(t, underLoad, func() bool {
		return strings.Contains(invoked(t, n, "detail"), "desk thinking") && strings.Contains(invoked(t, n, "basic"), "desk working")
	})
	n.setActivity(hostCursor, "desk", &protocol.Activity{Kind: protocol.ActivityTool, Name: "Shell", Summary: "PRIVATE"})
	waitFor(t, underLoad, func() bool { return strings.Contains(invoked(t, n, "detail"), "desk tool Shell") })
	mustRaw(t, n, Caller{}, "plugin.disable", map[string]any{"id": "detail"})
	before := invoked(t, n, "detail")
	n.setActivity(hostCursor, "desk", nil)
	waitFor(t, underLoad, func() bool { return strings.Contains(invoked(t, n, "basic"), "desk idle") })
	basic := invoked(t, n, "basic")
	if strings.Contains(before+basic, "PRIVATE") || strings.Contains(before+basic, "foreign") || strings.Contains(basic, "Shell") || strings.Contains(basic, "thinking") || before != invoked(t, n, "detail") || invoked(t, n, "legacy") != "" {
		t.Fatalf("subscription leak: %q / %q", before, basic)
	}
	mustRaw(t, n, Caller{}, "plugin.enable", map[string]any{"id": "detail"})
	waitFor(t, underLoad, func() bool {
		return strings.Contains(mustRaw(t, n, Caller{}, "plugin.status", map[string]any{"id": "detail"}), "subscribed")
	})
	n.setActivity(hostCursor, "next", &activityThinking)
	waitFor(t, underLoad, func() bool { return strings.Contains(invoked(t, n, "detail"), "next thinking") })
}

func TestPluginRuntime(t *testing.T) {
	bin := buildFakePlugin(t)
	var saw atomic.Value
	var applies atomic.Int32
	n, logs := newPluginNode(t, Options{
		PluginSync:    400 * time.Millisecond,
		PluginBackoff: 30 * time.Millisecond,
		PluginIdle:    400 * time.Millisecond,
		PluginInfo: func(context.Context) (plugin.CursorInfo, error) {
			return plugin.CursorInfo{
				InstallDir: `C:\cursor`, Version: "9.9.9", Running: false, StateDB: `C:\state.vscdb`,
				Account: &plugin.CursorAccount{Sub: "auth0|u", Email: "a@b.c"},
			}, nil
		},
		PluginApply: func(_ context.Context, req plugin.SessionRequest) ([]plugin.TargetResult, error) {
			applies.Add(1)
			saw.Store(req.AccessToken)
			return []plugin.TargetResult{{Target: "desktop", Action: "written", Method: "cold"}}, nil
		},
	})
	phone := pairConfirmDevice(t, n, capability.DefaultSet())
	other := pairConfirmDevice(t, n, capability.DefaultSet())
	dir := stageFake(t, bin, "fake", "on-demand", "30s", []string{"cursor.info", "cursor.session"}, "")
	if _, err := pluginCall(n, Caller{}, "plugin.install", map[string]any{"dir": dir}); err != nil {
		t.Fatal(err)
	}

	t.Run("remote not granted", func(t *testing.T) {
		before := invoked(t, n, "fake")
		_, err := pluginCall(n, phone, "plugin.fake.echo", map[string]any{})
		var pe *protocol.Error
		if !errors.As(err, &pe) || pe.Code != protocol.CodeUnauthorized {
			t.Fatalf("got %v", err)
		}
		if invoked(t, n, "fake") != before {
			t.Fatal("plugin was invoked without a grant")
		}
	})

	t.Run("list flags", func(t *testing.T) {
		raw := mustRaw(t, n, phone, "plugin.list", map[string]any{})
		if strings.Contains(raw, "spendy") {
			t.Fatal("remote list included a spend action")
		}
		if !strings.Contains(raw, `"granted":false`) {
			t.Fatalf("list: %s", raw)
		}
		local := mustRaw(t, n, Caller{}, "plugin.list", map[string]any{})
		if !strings.Contains(local, "spendy") || !strings.Contains(local, `"granted":true`) {
			t.Fatalf("local list: %s", local)
		}
	})

	if _, err := n.rem.roster.SetGrants(phone.Device, []capability.Action{
		"plugin.fake.echo", "plugin.fake.slow", "plugin.fake.log", "plugin.fake.info",
		"plugin.fake.session", "plugin.fake.denied",
	}, nil); err != nil {
		t.Fatal(err)
	}

	t.Run("echo", func(t *testing.T) {
		raw := finishRaw(t, n, phone, "plugin.fake.echo", map[string]any{"text": "hi"})
		if !strings.Contains(raw, "echo") || !strings.Contains(raw, "hi") {
			t.Fatalf("echo: %s", raw)
		}
		if !strings.Contains(invoked(t, n, "fake"), "echo") {
			t.Fatal("plugin did not record the call")
		}
	})

	t.Run("log", func(t *testing.T) {
		finishRaw(t, n, phone, "plugin.fake.log", map[string]any{})
		got := logs.String()
		if strings.Contains(got, "super-secret-value") || strings.Contains(got, "api_key") {
			t.Fatal("plugin log kept a sensitive field")
		}
		if !strings.Contains(got, strings.Repeat("m", 120)) || strings.Contains(got, strings.Repeat("m", 121)) {
			t.Fatal("plugin log message was not truncated to 120 bytes")
		}
	})

	t.Run("info", func(t *testing.T) {
		raw := finishRaw(t, n, phone, "plugin.fake.info", map[string]any{})
		if !strings.Contains(raw, "9.9.9") || !strings.Contains(raw, "auth0|u") || !strings.Contains(raw, "state.vscdb") {
			t.Fatalf("info: %s", raw)
		}
	})

	t.Run("session", func(t *testing.T) {
		finishRaw(t, n, Caller{}, "plugin.fake.session", map[string]any{})
		if saw.Load() != "access-TEST-token-value" {
			t.Fatal("session apply was not called")
		}
		got := logs.String()
		if strings.Contains(got, "access-TEST-token-value") || strings.Contains(got, "refresh-TEST-token-value") {
			t.Fatal("session token was written to the node log")
		}
	})

	t.Run("spend", func(t *testing.T) {
		before := invoked(t, n, "fake")
		_, err := pluginCall(n, phone, "plugin.fake.spendy", map[string]any{})
		var pe *protocol.Error
		if !errors.As(err, &pe) || pe.Code != protocol.CodeBadRequest || !strings.Contains(pe.Message, "unknown action") {
			t.Fatalf("remote spend: %v", err)
		}
		if invoked(t, n, "fake") != before {
			t.Fatal("remote spend reached the plugin")
		}
		raw := finishRaw(t, n, Caller{}, "plugin.fake.spendy", map[string]any{})
		if !strings.Contains(raw, "spent") {
			t.Fatalf("local spend: %s", raw)
		}
	})

	t.Run("job", func(t *testing.T) {
		sub := n.Hub.Subscribe(32)
		defer sub.Close()
		res, err := pluginCall(n, phone, "plugin.fake.slow", map[string]any{"for": "900ms"})
		if err != nil {
			t.Fatal(err)
		}
		body, _ := json.Marshal(res)
		var job struct {
			Job     string `json:"job"`
			Running bool   `json:"running"`
		}
		if json.Unmarshal(body, &job) != nil || !job.Running || job.Job == "" {
			t.Fatalf("sync result: %s", body)
		}
		ev := waitKind(t, sub, "plugin.job", 5*time.Second)
		if strings.Contains(string(ev.Data), "message") || !strings.Contains(string(ev.Data), phone.Device) {
			t.Fatalf("job event: %s", ev.Data)
		}
		got := mustRaw(t, n, phone, "plugin.job", map[string]any{"job": job.Job})
		if !strings.Contains(got, "done") {
			t.Fatalf("job read: %s", got)
		}
		_, err = pluginCall(n, other, "plugin.job", map[string]any{"job": job.Job})
		var pe *protocol.Error
		if !errors.As(err, &pe) || !strings.Contains(pe.Error(), "no such job") {
			t.Fatalf("other device read the job: %v", err)
		}
		if _, err := pluginCall(n, Caller{}, "plugin.job", map[string]any{"job": job.Job}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("tamper", func(t *testing.T) {
		note := filepath.Join(n.cfg.PluginsDir(), "fake", "note.txt")
		if err := os.WriteFile(note, []byte("changed"), 0o644); err != nil {
			t.Fatal(err)
		}
		before := invoked(t, n, "fake")
		_, err := pluginCall(n, phone, "plugin.fake.echo", map[string]any{})
		if err == nil || !strings.Contains(err.Error(), "tampered") {
			t.Fatalf("tamper: %v", err)
		}
		if invoked(t, n, "fake") != before {
			t.Fatal("tampered plugin was started")
		}
		raw := mustRaw(t, n, Caller{}, "plugin.status", map[string]any{"id": "fake"})
		if !strings.Contains(raw, "tampered") {
			t.Fatalf("status: %s", raw)
		}
	})

	nop := stageFake(t, bin, "noperm", "on-demand", "30s", []string{"cursor.info"}, "")
	if _, err := pluginCall(n, Caller{}, "plugin.install", map[string]any{"dir": nop}); err != nil {
		t.Fatal(err)
	}
	t.Run("permission", func(t *testing.T) {
		before := applies.Load()
		_, err := pluginCall(n, Caller{}, "plugin.noperm.denied", map[string]any{})
		if err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Fatalf("denied: %v", err)
		}
		if applies.Load() != before {
			t.Fatal("a denied session call reached the applier")
		}
	})

	tick := stageFake(t, bin, "tick", "on-demand", "200ms", []string{"cursor.info"}, "")
	if _, err := pluginCall(n, Caller{}, "plugin.install", map[string]any{"dir": tick}); err != nil {
		t.Fatal(err)
	}
	t.Run("timeout", func(t *testing.T) {
		start := time.Now()
		_, err := pluginCall(n, Caller{}, "plugin.tick.slow", map[string]any{"for": "5s"})
		if err == nil || !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("timeout: %v", err)
		}
		if time.Since(start) > 12*time.Second {
			t.Fatalf("timeout took %s", time.Since(start))
		}
	})

	bad := stageFake(t, bin, "bad", "on-demand", "30s", []string{"cursor.info"}, "[[action]]\nname = \"nope\"\ntitle = \"Nope\"\nrisk = \"read\"\n")
	if _, err := pluginCall(n, Caller{}, "plugin.install", map[string]any{"dir": bad}); err != nil {
		t.Fatal(err)
	}
	t.Run("handshake", func(t *testing.T) {
		_, err := pluginCall(n, Caller{}, "plugin.bad.echo", map[string]any{})
		if err == nil || !strings.Contains(err.Error(), "handshake") {
			t.Fatalf("handshake: %v", err)
		}
		raw := mustRaw(t, n, Caller{}, "plugin.status", map[string]any{"id": "bad"})
		if !strings.Contains(raw, "broken") {
			t.Fatalf("status: %s", raw)
		}
	})

	boom := stageFake(t, bin, "boom", "service", "30s", []string{"cursor.info"}, "")
	if err := os.WriteFile(filepath.Join(boom, "exit-after-hello"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := pluginCall(n, Caller{}, "plugin.install", map[string]any{"dir": boom}); err != nil {
		t.Fatal(err)
	}
	t.Run("crash loop", func(t *testing.T) {
		// Five boots of the fake, each hashing its tree and handshaking, with
		// the short test backoff between them. A loaded machine can take far
		// longer than an idle one; the wait ends as soon as the status says
		// crashed, and a status that can no longer become crashed fails now.
		const limit = 60 * time.Second
		deadline := time.Now().Add(limit)
		last := ""
		for {
			var st struct {
				Status string `json:"status"`
			}
			if raw, err := pluginCall(n, Caller{}, "plugin.status", map[string]any{"id": "boom"}); err == nil {
				b, _ := json.Marshal(raw)
				last = string(b)
				_ = json.Unmarshal(b, &st)
			}
			switch st.Status {
			case "crashed":
				return
			case "tampered", "broken", "disabled":
				t.Fatalf("boom ended outside the crash loop: %s", last)
			}
			if time.Now().After(deadline) {
				t.Fatalf("boom not crashed within %v: %s", limit, last)
			}
			time.Sleep(50 * time.Millisecond)
		}
	})
}

func newPluginNode(t *testing.T, opt Options) (*Node, *syncBuffer) {
	t.Helper()
	logs := &syncBuffer{}
	opt.Version = "test"
	opt.Logger = slog.New(slog.NewJSONHandler(logs, nil))
	n, err := New(testConfig(t), opt)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Close)
	return n, logs
}

func pluginCall(n *Node, c Caller, action string, args any) (any, error) {
	raw, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	return n.Do(context.Background(), c, action, raw)
}

func mustRaw(t *testing.T, n *Node, c Caller, action string, args any) string {
	t.Helper()
	res, err := pluginCall(n, c, action, args)
	if err != nil {
		t.Fatalf("%s: %v", action, err)
	}
	b, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// finishRaw returns a finished plugin result. A call that outlives the sync
// window comes back as a job; the test waits that job out so a slow machine
// does not turn a fast action into a false failure.
func finishRaw(t *testing.T, n *Node, c Caller, action string, args any) string {
	t.Helper()
	raw := mustRaw(t, n, c, action, args)
	var pending struct {
		Job     string `json:"job"`
		Running bool   `json:"running"`
	}
	if json.Unmarshal([]byte(raw), &pending) != nil || !pending.Running || pending.Job == "" {
		return raw
	}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		got := mustRaw(t, n, c, "plugin.job", map[string]any{"job": pending.Job})
		if strings.Contains(got, `"state":"failed"`) {
			t.Fatalf("%s job failed: %s", action, got)
		}
		if strings.Contains(got, `"state":"done"`) {
			return got
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("%s still running", action)
	return ""
}

func invoked(t *testing.T, n *Node, id string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(n.cfg.PluginStateDir(id), "invoked.log"))
	if err != nil {
		if os.IsNotExist(err) {
			return ""
		}
		t.Fatal(err)
	}
	return string(b)
}

func waitKind(t *testing.T, s *Sub, kind string, limit time.Duration) protocol.Event {
	t.Helper()
	deadline := time.After(limit)
	for {
		select {
		case ev, ok := <-s.Events():
			if !ok {
				t.Fatal("subscription closed")
			}
			if ev.Type == kind {
				return ev
			}
		case <-deadline:
			t.Fatalf("no %s event", kind)
		}
	}
}

func buildFakePlugin(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain unavailable")
	}
	out := filepath.Join(t.TempDir(), "fake.exe")
	cmd := exec.Command("go", "build", "-o", out, "./internal/plugin/testdata/fakeplugin")
	cmd.Dir = moduleRoot(t)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("build fake plugin: %v\n%s", err, stderr.String())
	}
	return out
}

func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found")
		}
		dir = parent
	}
}

func stageFake(t *testing.T, bin, id, mode, timeout string, perms []string, extra string) string {
	t.Helper()
	dir := t.TempDir()
	var quoted []string
	for _, p := range perms {
		quoted = append(quoted, `"`+p+`"`)
	}
	body := "id = \"" + id + "\"\nname = \"Fake\"\nversion = \"0.1.0\"\nmode = \"" + mode + "\"\npermissions = [" + strings.Join(quoted, ", ") + "]\n[exec]\nwindows = \"bin/fake.exe\"\ndarwin = \"bin/fake\"\nlinux = \"bin/fake\"\n" +
		"[[action]]\nname = \"echo\"\ntitle = \"Echo\"\nrisk = \"read\"\n[[action.param]]\nname = \"text\"\ntype = \"string\"\n" +
		"[[action]]\nname = \"slow\"\ntitle = \"Slow\"\nrisk = \"read\"\ntimeout = \"" + timeout + "\"\n[[action.param]]\nname = \"for\"\ntype = \"string\"\n" +
		"[[action]]\nname = \"log\"\ntitle = \"Log\"\nrisk = \"read\"\n" +
		"[[action]]\nname = \"info\"\ntitle = \"Info\"\nrisk = \"read\"\n" +
		"[[action]]\nname = \"session\"\ntitle = \"Session\"\nrisk = \"change\"\n" +
		"[[action]]\nname = \"denied\"\ntitle = \"Denied\"\nrisk = \"read\"\n" +
		"[[action]]\nname = \"spendy\"\ntitle = \"Spend\"\nrisk = \"spend\"\n" +
		"[[action]]\nname = \"patch\"\ntitle = \"Patch\"\nrisk = \"read\"\n[[action.param]]\nname = \"enabled\"\ntype = \"bool\"\n" +
		"[[action]]\nname = \"patchstatus\"\ntitle = \"Patch status\"\nrisk = \"read\"\n" + extra
	if err := os.WriteFile(filepath.Join(dir, "plugin.toml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	copyFile(t, bin, filepath.Join(dir, "bin", "fake.exe"))
	copyFile(t, bin, filepath.Join(dir, "bin", "fake"))
	return dir
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	b, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, b, 0o755); err != nil {
		t.Fatal(err)
	}
}
