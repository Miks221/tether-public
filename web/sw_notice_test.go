package web

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// A notice push shows its title over the computer and source, is tagged
// with the notice id, and a tap opens that notice on its computer. It never
// falls through to the confirm notification.
func TestServiceWorkerShowsANotice(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; the service worker check runs where it is")
	}
	sw, err := filepath.Abs("sw.js")
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(t.TempDir(), "sw_notice_check.js")
	if err := os.WriteFile(script, []byte(swNoticeScript), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(nodeBin, script, sw).Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			t.Fatalf("node: %v\n%s", err, ee.Stderr)
		}
		t.Fatal(err)
	}
	type shown struct {
		Title string `json:"title"`
		Body  string `json:"body"`
		Tag   string `json:"tag"`
		Href  string `json:"href"`
	}
	var got struct {
		Shown  []shown  `json:"shown"`
		Opened []string `json:"opened"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("node output: %v\n%s", err, out)
	}
	const node = "dev_AAAAAAAAAAAAAAAAAAAAAAAA"
	want := []shown{
		{"演示 · 已修复", "laptop-demo · talos", "notice:nt_1", "/#/notice/" + node + "/nt_1"},
		{"新通知", "talos", "notice:nt%2", "/#/notice/nt%252"},
		{"新通知", "", "tether-notice", "/"},
	}
	if len(got.Shown) != len(want) {
		t.Fatalf("notifications: %+v", got.Shown)
	}
	for i, w := range want {
		if got.Shown[i] != w {
			t.Fatalf("notification %d: %+v, want %+v", i, got.Shown[i], w)
		}
	}
	if len(got.Opened) != 1 || got.Opened[0] != "https://tether.example/#/notice/"+node+"/nt_1" {
		t.Fatalf("tap opened %q", got.Opened)
	}
}

const swNoticeScript = `
const fs = require("fs");
const sw = fs.readFileSync(process.argv[2], "utf8").replaceAll("@@v@@", "test");
const shown = [];
const opened = [];
const self = {
  location: { origin: "https://tether.example" },
  listeners: {},
  addEventListener(type, fn) { self.listeners[type] = fn; },
  registration: {
    showNotification(title, opt) {
      shown.push({ title, body: opt.body, tag: opt.tag, href: opt.data && opt.data.href });
      return Promise.resolve();
    },
  },
  clients: {
    async matchAll() { return []; },
    async openWindow(url) { opened.push(url); return { url }; },
  },
};
eval(sw);
async function push(data) {
  let p = Promise.resolve();
  self.listeners.push({ data: { json: () => data }, waitUntil(x) { p = x; } });
  await p;
}
(async () => {
  const node = "dev_AAAAAAAAAAAAAAAAAAAAAAAA";
  await push({ t: "notice", id: "nt_1", ti: "演示 · 已修复", src: "talos", pc: "laptop-demo", nd: node, body: "never shown" });
  await push({ t: "notice", id: "nt%2", ti: "", src: "talos", nd: "not-a-node" });
  await push({ t: "notice" });
  let p = Promise.resolve();
  self.listeners.notificationclick({
    notification: { data: { href: shown[0].href }, close() {} },
    waitUntil(x) { p = x; },
  });
  await p;
  process.stdout.write(JSON.stringify({ shown, opened }));
})().catch((e) => { console.error(e); process.exit(1); });
`
