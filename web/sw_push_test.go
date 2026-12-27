package web

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A confirm push names its computer, and a tap opens that computer's
// request without changing the computer the page shows. A push without a
// computer id still opens the request on the computer the page is showing.
func TestServiceWorkerOpensAConfirmOnItsComputer(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; the service worker check runs where it is")
	}
	sw, err := filepath.Abs("sw.js")
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(t.TempDir(), "sw_push_check.js")
	if err := os.WriteFile(script, []byte(swPushScript), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(nodeBin, script, sw).Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			t.Fatalf("node: %v\n%s", err, ee.Stderr)
		}
		t.Fatal(err)
	}
	var got struct {
		Shown []struct {
			Title string `json:"title"`
			Body  string `json:"body"`
			Href  string `json:"href"`
			ID    string `json:"id"`
		} `json:"shown"`
		Opened []string `json:"opened"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("node output: %v\n%s", err, out)
	}
	const node = "dev_AAAAAAAAAAAAAAAAAAAAAAAA"
	want := []string{
		"/#/confirm/" + node + "/dingduty%3Aa1%3A1",
		"/#/confirm/" + node + "/dingduty%3Aa1%3A1",
		"/#/confirm/plain%3A1",
		"/#/at/" + node + "/c/c1",
		"/#/codex/x1",
		"/#/c/c2",
		"/#/codex/x2",
		"/#/kiro/k1",
		"/#/codex/b1",
	}
	if len(got.Shown) != len(want) {
		t.Fatalf("notifications: %+v", got.Shown)
	}
	for i, href := range want {
		if got.Shown[i].Href != href {
			t.Fatalf("notification %d href %q, want %q", i, got.Shown[i].Href, href)
		}
	}
	if got.Shown[0].Title != "有待确认" || got.Shown[1].Title != "确认已处理" || got.Shown[0].ID != "dingduty:a1:1" {
		t.Fatalf("titles: %+v", got.Shown)
	}
	if got.Shown[0].Body != "钉钉 · 点开查看" {
		t.Fatalf("a confirm push names its source: %+v", got.Shown[0])
	}
	if got.Shown[3].Title != "Cursor · 本轮回复已结束" || got.Shown[3].Body != "hello · laptop-demo" {
		t.Fatalf("a conversation push leads with its app and status: %+v", got.Shown[3])
	}
	if got.Shown[4].Title != "Codex · 排队的消息没发出" || got.Shown[4].Body != "后台子任务还在跑 · desktop-demo" {
		t.Fatalf("a stuck queue says why under the title: %+v", got.Shown[4])
	}
	if got.Shown[5].Title != "Cursor · 对话要你批准" || got.Shown[5].Body != "打开看看" {
		t.Fatalf("a push without a title or computer: %+v", got.Shown[5])
	}
	if got.Shown[6].Body != "由 Cursor 对话「fix the build」发起 · desktop-demo" {
		t.Fatalf("an ask names the agent conversation that started it: %+v", got.Shown[6])
	}
	if got.Shown[7].Body != "由 Codex 对话发起" {
		t.Fatalf("an origin without a title: %+v", got.Shown[7])
	}
	if got.Shown[8].Title != "Codex · 账单或余额异常，已停止自动续跑" {
		t.Fatalf("unexpected billing notification: %+v", got.Shown[8])
	}
	if len(got.Opened) != 1 || !strings.Contains(got.Opened[0], "#/confirm/"+node+"/dingduty%3Aa1%3A1") || strings.Contains(got.Opened[0], "机密") {
		t.Fatalf("tap opened %q", got.Opened)
	}
}

const swPushScript = `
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
      shown.push({ title, body: opt.body, href: opt.data && opt.data.href, id: opt.data && opt.data.id });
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
  await push({ t: "confirm", id: "dingduty:a1:1", n: 1, nd: node });
  await push({ t: "settled", id: "dingduty:a1:1", s: "expired", n: 0, nd: node });
  await push({ t: "confirm", id: "plain:1", n: 1 });
  await push({ t: "done", id: "conv:cursor:c1", h: "cursor", c: "c1", nd: node, pc: "laptop-demo", ti: "hello" });
  await push({ t: "error", id: "conv:codex:x1", h: "codex", c: "x1", pc: "desktop-demo", r: "subagents" });
  await push({ t: "ask", id: "conv:cursor:c2", h: "cursor", c: "c2", r: "approval" });
  await push({ t: "ask", id: "conv:codex:x2", h: "codex", c: "x2", r: "approval", o: "cursor", ot: "fix the build", pc: "desktop-demo" });
  await push({ t: "ask", id: "conv:kiro:k1", h: "kiro", c: "k1", o: "codex" });
  await push({ t: "error", id: "conv:codex:b1", h: "codex", c: "b1", r: "billing" });
  let p = Promise.resolve();
  self.listeners.notificationclick({
    notification: { data: shown[0], close() {} },
    waitUntil(x) { p = x; },
  });
  await p;
  process.stdout.write(JSON.stringify({ shown, opened }));
})().catch((e) => { console.error(e); process.exit(1); });
`
