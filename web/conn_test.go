package web

import (
	"context"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// TestPWAConnectionDisplayState runs conn.js's display-state functions under
// node: what each of a link's seven states shows, the trying period after a
// loss, a browser that says it has no network, and the words that go with
// them.
func TestPWAConnectionDisplayState(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; the JS connection checks run where it is")
	}
	script, _ := filepath.Abs(filepath.Join("testdata", "conn.mjs"))
	module, _ := filepath.Abs(filepath.Join("app", "conn.js"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, nodeBin, script, module).Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			t.Fatalf("node conn.mjs: %v\n%s", err, ee.Stderr)
		}
		t.Fatal(err)
	}
	// a shown state: display state, why, first, label
	type shown = []any
	var got struct {
		States    map[string]shown `json:"states"`
		Trying    map[string]shown `json:"trying"`
		NoNetwork map[string]shown `json:"noNetwork"`
		Limits    struct {
			Fails       int `json:"fails"`
			MS          int `json:"ms"`
			ProbeAfter  int `json:"probeAfter"`
			ProbeWait   int `json:"probeWait"`
			HiddenProbe int `json:"hiddenProbe"`
			WakeWait    int `json:"wakeWait"`
			WakeMS      int `json:"wakeMs"`
			StripAfter  int `json:"stripAfter"`
		} `json:"limits"`
		Quick        []bool   `json:"quick"`
		NetUp        []bool   `json:"netUp"`
		AsOf         []string `json:"asOf"`
		Clock        []string `json:"clock"`
		NotConnected []bool   `json:"notConnected"`
		Words        struct {
			NotConnected string `json:"notConnected"`
			NotYet       string `json:"notYet"`
		} `json:"words"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("output %s: %v", out, err)
	}
	check := func(group string, have map[string]shown, want map[string]shown) {
		t.Helper()
		if len(have) != len(want) {
			t.Errorf("%s: %d cases, want %d", group, len(have), len(want))
		}
		for name, w := range want {
			if !reflect.DeepEqual(have[name], w) {
				t.Errorf("%s / %s: shows %v, want %v", group, name, have[name], w)
			}
		}
	}

	// the seven link states
	check("states", got.States, map[string]shown{
		"connecting":  {"connecting", "", true, "连接中"},
		"online":      {"online", "", false, "已连接"},
		"dropped":     {"connecting", "", false, "重连中"},
		"offline":     {"offline", "offline", false, "电脑离线"},
		"unreachable": {"connecting", "", false, "重连中"},
		"busy":        {"offline", "busy", false, "连接受限，稍后重试"},
		"stopped":     {"offline", "stopped", false, "版本不符，请刷新页面"},
	})

	// the trying period
	if got.Limits.Fails != 3 || got.Limits.MS != 8000 {
		t.Fatalf("the trying period is %d failed attempts or %d ms", got.Limits.Fails, got.Limits.MS)
	}
	if got.Limits.ProbeAfter != 25000 || got.Limits.ProbeWait != 8000 || got.Limits.HiddenProbe != 20000 || got.Limits.WakeWait != 2500 || got.Limits.WakeMS != 10000 || got.Limits.StripAfter != 400 {
		t.Fatalf("the look's timings: %+v", got.Limits)
	}
	// a link lost right after the page was seen again
	if want := []bool{true, false, true, true, false, false}; !reflect.DeepEqual(got.Quick, want) {
		t.Errorf("made again at once: %v, want %v", got.Quick, want)
	}
	check("trying", got.Trying, map[string]shown{
		"justLost":              {"connecting", "", false, "重连中"},
		"twoFailsLate":          {"offline", "offline", false, "电脑离线"},
		"threeFailsEarly":       {"offline", "offline", false, "电脑离线"},
		"threeFailsAt8s":        {"offline", "offline", false, "电脑离线"},
		"threeFailsUnreachable": {"offline", "unreachable", false, "relay 连不上"},
		"threeFailsDropped":     {"offline", "dropped", false, "连不上电脑"},
		"fourthFailLater":       {"offline", "offline", false, "电脑离线"},
		"neverOnlineTrying":     {"connecting", "", true, "连接中"},
		"neverOnlineGaveUp":     {"offline", "unreachable", false, "relay 连不上"},
		"retryStartsOver":       {"connecting", "", false, "重连中"},
		"backOnline":            {"online", "", false, "已连接"},
	})

	// the browser says there is no network
	check("no network", got.NoNetwork, map[string]shown{
		"online":     {"offline", "network", false, "离线"},
		"connecting": {"offline", "network", false, "离线"},
		"dropped":    {"offline", "network", false, "离线"},
		"stopped":    {"offline", "stopped", false, "电脑公钥不符，请重新配对"},
		"unknown":    {"online", "", false, "已连接"},
	})
	if want := []bool{true, false, true, false, true}; !reflect.DeepEqual(got.NetUp, want) {
		t.Errorf("the browser's word against the link's: %v, want %v", got.NetUp, want)
	}

	// when the content is from
	if want := []string{"内容截至 12:03", "内容截至 11-11 09:05", "", "", "", ""}; !reflect.DeepEqual(got.AsOf, want) {
		t.Errorf("as of: %q, want %q", got.AsOf, want)
	}
	if want := []string{"00:07", "1-2 23:59"}; !reflect.DeepEqual(got.Clock, want) {
		t.Errorf("clock: %q, want %q", got.Clock, want)
	}

	// nothing was sent, nothing is wrong
	if want := []bool{true, true, true, false, false, false, false}; !reflect.DeepEqual(got.NotConnected, want) {
		t.Errorf("not connected: %v, want %v", got.NotConnected, want)
	}
	if got.Words.NotConnected != "还没连上电脑" || got.Words.NotYet != "还没连上，连上后再发" {
		t.Errorf("words: %+v", got.Words)
	}
}

func TestPWAConnectionRetryScheduling(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	script, _ := filepath.Abs(filepath.Join("testdata", "conn_retry.mjs"))
	app, _ := filepath.Abs(filepath.Join("app", "app.js"))
	module, _ := filepath.Abs(filepath.Join("app", "conn.js"))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, nodeBin, script, app, module).CombinedOutput(); err != nil {
		t.Fatalf("connection retry scheduling: %v\n%s", err, out)
	}
}
