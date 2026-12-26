package web

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// TestPWAPluginSection runs the tools page's 插件 section: the list, a grant
// the device does not hold, the form, confirm, jobs, untrusted text, an old
// node, and plugin.changed. The script prints one JSON object.
func TestPWAPluginSection(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; the plugin section checks run where it is")
	}
	script, _ := filepath.Abs(filepath.Join("testdata", "plugins.mjs"))
	dom, _ := filepath.Abs(filepath.Join("app", "dom.js"))
	page, _ := filepath.Abs(filepath.Join("app", "plugins.js"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, nodeBin, script, dom, page).Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			t.Fatalf("node plugins.mjs: %v\n%s", err, ee.Stderr)
		}
		t.Fatal(err)
	}
	var got struct {
		List struct {
			Hidden, Name, Version, Status, Reload, Restart, EditDisabled, Granted bool
			Badges                                                                []string
			Tags                                                                  []string
			Command                                                               string
			Calls                                                                 []string
		}
		GrantFallback struct {
			Name, None string
			NoneTags   []string
		}
		Form struct {
			Calls []map[string]any
		}
		Confirm struct {
			Asked, PeekAsked     bool
			CallsBeforeAccept    int
			EditCalls, PeekCalls []map[string]any
		}
		JobEvent struct {
			Running, Showed, StillRunning bool
			Before, Ignored, Fetched      int
		}
		JobPoll struct {
			Before, Early, Fetched int
			Showed                 bool
		}
		JobReconnect struct {
			Fetched, After int
			Showed         bool
		}
		JobGiveUp struct {
			Fetched, After int
			Showed         bool
		}
		JobLeft struct {
			Fetched int
		}
		JobUnknown struct {
			Once, Again int
			Showed      bool
		}
		Markup struct {
			Tags                                  []string
			Message, Field, Cell, Column, Omitted bool
			Rows, Cut, Scroll                     bool
			Cells                                 int
		}
		Old []struct {
			Hidden, Hint, Error, Leaked bool
		}
		ListError struct {
			Hidden, Showed bool
		}
		Empty struct {
			Hidden bool
			Text   string
		}
		Changed struct {
			Before, Early, Lists, Jobs int
			Version, Running           bool
		}
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("output: %v\n%s", err, out)
	}

	device := "dev_" + strings.Repeat("A", 24)
	if got.List.Hidden || !got.List.Name || !got.List.Version || !got.List.Status || !got.List.Reload || !got.List.Restart {
		t.Fatalf("list: %+v", got.List)
	}
	if !reflect.DeepEqual(got.List.Badges, []string{"读取", "变更"}) || len(got.List.Tags) != 0 || got.List.Granted {
		t.Fatalf("tags: %+v", got.List)
	}
	if !got.List.EditDisabled || got.List.Command != "tether devices grant "+device+" plugin.demo.edit" || !reflect.DeepEqual(got.List.Calls, []string{"plugin.list"}) {
		t.Fatalf("grant: %+v", got.List)
	}
	if got.GrantFallback.Name != "tether devices grant 手机 plugin.demo.edit" || got.GrantFallback.None != "tether devices grant <设备> plugin.demo.edit" || len(got.GrantFallback.NoneTags) != 0 {
		t.Fatalf("grant fallback: %+v", got.GrantFallback)
	}

	wantArgs := map[string]any{"name": "ab", "kind": "b", "n": float64(3), "on": true}
	if len(got.Form.Calls) != 1 || !reflect.DeepEqual(got.Form.Calls[0], wantArgs) {
		t.Fatalf("form calls: %+v", got.Form.Calls)
	}
	if !got.Confirm.Asked || got.Confirm.CallsBeforeAccept != 0 || !reflect.DeepEqual(got.Confirm.EditCalls, []map[string]any{{"text": "你好"}}) {
		t.Fatalf("confirm: %+v", got.Confirm)
	}
	if got.Confirm.PeekAsked || !reflect.DeepEqual(got.Confirm.PeekCalls, []map[string]any{{}}) {
		t.Fatalf("read: %+v", got.Confirm)
	}

	if !got.JobEvent.Running || got.JobEvent.Before != 0 || got.JobEvent.Ignored != 0 || got.JobEvent.Fetched != 1 || !got.JobEvent.Showed || got.JobEvent.StillRunning {
		t.Fatalf("job event: %+v", got.JobEvent)
	}
	if got.JobPoll.Before != 0 || got.JobPoll.Early != 0 || got.JobPoll.Fetched != 1 || !got.JobPoll.Showed {
		t.Fatalf("job poll: %+v", got.JobPoll)
	}
	if got.JobReconnect.Fetched != 1 || !got.JobReconnect.Showed || got.JobReconnect.After != 1 {
		t.Fatalf("job reconnect: %+v", got.JobReconnect)
	}
	if got.JobGiveUp.Fetched != 0 || !got.JobGiveUp.Showed || got.JobGiveUp.After != 0 {
		t.Fatalf("job give up: %+v", got.JobGiveUp)
	}
	if got.JobLeft.Fetched != 0 {
		t.Fatalf("leaving kept asking: %+v", got.JobLeft)
	}
	if got.JobUnknown.Once != 1 || got.JobUnknown.Again != 1 || !got.JobUnknown.Showed {
		t.Fatalf("unknown job: %+v", got.JobUnknown)
	}

	if len(got.Markup.Tags) != 0 || !got.Markup.Message || !got.Markup.Field || !got.Markup.Cell || !got.Markup.Column || got.Markup.Omitted {
		t.Fatalf("markup: %+v", got.Markup)
	}
	if !got.Markup.Rows || got.Markup.Cells != 100 || !got.Markup.Cut || !got.Markup.Scroll {
		t.Fatalf("table: %+v", got.Markup)
	}

	if len(got.Old) != 3 {
		t.Fatalf("old node: %+v", got.Old)
	}
	for _, c := range got.Old {
		if !c.Hidden || c.Hint || c.Error || c.Leaked {
			t.Fatalf("old node: %+v", got.Old)
		}
	}
	if got.ListError.Hidden || !got.ListError.Showed {
		t.Fatalf("list error: %+v", got.ListError)
	}
	if got.Empty.Hidden || got.Empty.Text != "这台电脑没有启用的插件" {
		t.Fatalf("empty: %+v", got.Empty)
	}
	if got.Changed.Before != 1 || got.Changed.Early != 1 || got.Changed.Lists != 2 || !got.Changed.Version || !got.Changed.Running || got.Changed.Jobs != 0 {
		t.Fatalf("changed: %+v", got.Changed)
	}

	app, err := os.ReadFile(filepath.Join("app", "app.js"))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{`from "./plugins.js"`, "mountPluginSection", "closePlugins", `f.event === "plugin.changed" || f.event === "plugin.job"`, `route().name === "tools"`} {
		if !strings.Contains(string(app), s) {
			t.Fatalf("app.js is missing %s", s)
		}
	}
	css, err := os.ReadFile(filepath.Join("app", "style.css"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(css), ".plugin-scroll") || !strings.Contains(string(css), "overflow-x:clip") {
		t.Fatal("the plugin table is not kept in its own scroll box")
	}
}
