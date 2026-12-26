package web

import (
	"context"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"
)

type hostPick struct {
	List   string `json:"list"`
	Fresh  bool   `json:"fresh"`
	Effort bool   `json:"effort"`
}

// TestPWAHostsKeepConversationsApart runs the page's host layer: the cache's
// per-host sections (store.js), the adapter table, routes and the guard that
// asks a refused action once (hosts.js).
func TestPWAHostsKeepConversationsApart(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; the JS host checks run where it is")
	}
	script, _ := filepath.Abs(filepath.Join("testdata", "hosts.mjs"))
	store, _ := filepath.Abs(filepath.Join("app", "store.js"))
	hosts, _ := filepath.Abs(filepath.Join("app", "hosts.js"))
	dom, _ := filepath.Abs(filepath.Join("app", "dom.js"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, nodeBin, script, store, hosts, dom).Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			t.Fatalf("node hosts.mjs: %v\n%s", err, ee.Stderr)
		}
		t.Fatal(err)
	}
	var got struct {
		LegacyCursorList   []string                   `json:"legacyCursorList"`
		LegacyCursorThread string                     `json:"legacyCursorThread"`
		LegacyCodexList    int                        `json:"legacyCodexList"`
		LegacyKiroThread   any                        `json:"legacyKiroThread"`
		CursorIDs          []string                   `json:"cursorIds"`
		CodexIDs           []string                   `json:"codexIds"`
		KiroIDs            []string                   `json:"kiroIds"`
		SameIDTitles       []string                   `json:"sameIdTitles"`
		RawHosts           []string                   `json:"rawHosts"`
		OtherNodeEmpty     int                        `json:"otherNodeEmpty"`
		AfterDrop          []int                      `json:"afterDrop"`
		AfterClear         map[string]any             `json:"afterClear"`
		BadHostList        int                        `json:"badHostList"`
		BadHostRaw         any                        `json:"badHostRaw"`
		KiroThreads        int                        `json:"kiroThreads"`
		KiroKeptNewest     bool                       `json:"kiroKeptNewest"`
		KiroDroppedOldest  bool                       `json:"kiroDroppedOldest"`
		CodexThreads       int                        `json:"codexThreads"`
		IDs                []string                   `json:"ids"`
		Labels             []string                   `json:"labels"`
		CodexActions       map[string]string          `json:"codexActions"`
		KiroActions        map[string]string          `json:"kiroActions"`
		CursorActions      map[string]string          `json:"cursorActions"`
		Features           map[string]map[string]bool `json:"features"`
		Picks              map[string]*hostPick       `json:"picks"`
		Questions          map[string]string          `json:"questions"`
		HostOfUnknown      string                     `json:"hostOfUnknown"`
		Hashes             []string                   `json:"hashes"`
		Routes             []map[string]string        `json:"routes"`
		Manual             struct {
			First, Auto, Second, Third, AfterGrant, AutoAfter, RefusedAgain, AfterReset struct {
				Code    string `json:"code"`
				Guarded bool   `json:"guarded"`
				OK      any    `json:"ok"`
			}
			CallsAfterAuto, CallsAfterThird, Remembered, Cleared int
		} `json:"manual"`
		Cuts    []bool            `json:"cuts"`
		NodeCut int               `json:"nodeCut"`
		Times   map[string]string `json:"times"`
		Budget  struct {
			Size, Threads, QuotaSize                                                        int
			NewestKept, OldestGone, QuotaThrew, QuotaNewestKept, QuotaOldestGone, NoneThrew bool
		} `json:"budget"`
		Guard struct {
			First, Second, OtherAction, UnsupportedFirst, UnsupportedSecond, BusyFirst, BusySecond struct {
				Message string `json:"message"`
				Code    string `json:"code"`
				Guarded bool   `json:"guarded"`
				OK      any    `json:"ok"`
			}
			CallsAfterTwo, UnsupportedCalls, BusyCalls int
			Command                                    string `json:"command"`
		} `json:"guard"`
		NodeErrors map[string]string `json:"nodeErrors"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("output %s: %v", out, err)
	}

	// a cache from before hosts existed is still Cursor's
	if !reflect.DeepEqual(got.LegacyCursorList, []string{"c-old"}) || got.LegacyCursorThread != "old" || got.LegacyCodexList != 0 || got.LegacyKiroThread != nil {
		t.Fatalf("legacy cache: %+v", got)
	}
	// hosts are apart, and a Cursor write leaves the others' data in place
	if !reflect.DeepEqual(got.CursorIDs, []string{"c-1"}) || !reflect.DeepEqual(got.CodexIDs, []string{"x-1"}) || !reflect.DeepEqual(got.KiroIDs, []string{"sess_a", "sess_b"}) {
		t.Fatalf("lists: cursor %v codex %v kiro %v", got.CursorIDs, got.CodexIDs, got.KiroIDs)
	}
	if !reflect.DeepEqual(got.SameIDTitles, []string{"from cursor", "from codex", "from kiro"}) {
		t.Fatalf("one id in three hosts: %v", got.SameIDTitles)
	}
	if !reflect.DeepEqual(got.RawHosts, []string{"codex", "kiro"}) || got.OtherNodeEmpty != 0 {
		t.Fatalf("raw hosts %v, other node %d", got.RawHosts, got.OtherNodeEmpty)
	}
	if !reflect.DeepEqual(got.AfterDrop, []int{0, 0, 0, 1}) || len(got.AfterClear) != 0 {
		t.Fatalf("drop %v clear %v", got.AfterDrop, got.AfterClear)
	}
	// a bad host is refused; each host keeps its own thread cap
	if got.BadHostList != 0 || got.BadHostRaw != nil {
		t.Fatalf("bad host: list %d raw %v", got.BadHostList, got.BadHostRaw)
	}
	if got.KiroThreads != 20 || !got.KiroKeptNewest || !got.KiroDroppedOldest || got.CodexThreads != 1 {
		t.Fatalf("thread caps: kiro %d newest %v oldest-gone %v codex %d", got.KiroThreads, got.KiroKeptNewest, got.KiroDroppedOldest, got.CodexThreads)
	}

	// the adapter table
	if !reflect.DeepEqual(got.IDs, []string{"cursor", "codex", "kiro", "dsh", "antigravity", "claude"}) || !reflect.DeepEqual(got.Labels, []string{"Cursor", "Codex", "Kiro", "DSH", "Antigravity", "Claude Code"}) {
		t.Fatalf("hosts %v %v", got.IDs, got.Labels)
	}
	wantCodex := map[string]string{"list": "codex.conversations.list", "read": "codex.conversation.read", "send": "codex.conversation.send", "stop": "codex.conversation.interrupt", "respond": "codex.interaction.respond", "new": "codex.conversation.new", "open": "codex.open", "status": "codex.status", "restart": "codex.restart", "resume": "codex.conversation.continue"}
	wantKiro := map[string]string{"list": "kiro.conversations.list", "read": "kiro.conversation.read", "send": "kiro.conversation.send", "stop": "kiro.conversation.interrupt", "respond": "kiro.interaction.respond", "new": "kiro.conversation.new", "open": "kiro.open", "status": "kiro.status", "restart": "kiro.restart"}
	wantCursor := map[string]string{"list": "conversations.list", "read": "conversation.read", "send": "conversation.send", "stop": "cursor.conversation.interrupt", "respond": "cursor.interaction.respond", "new": "conversation.new", "open": "cursor.open", "status": "cursor.status", "restart": "cursor.restart", "patch": "cursor.patch"}
	if !reflect.DeepEqual(got.CodexActions, wantCodex) || !reflect.DeepEqual(got.KiroActions, wantKiro) || !reflect.DeepEqual(got.CursorActions, wantCursor) {
		t.Fatalf("actions:\ncodex  %v\nkiro   %v\ncursor %v", got.CodexActions, got.KiroActions, got.CursorActions)
	}
	wantFeatures := map[string]map[string]bool{
		"cursor":      {"queue": true, "queueNow": true, "cursorQueue": true, "cont": true, "models": true, "asks": false, "readsState": false},
		"codex":       {"queue": true, "queueNow": false, "cursorQueue": false, "cont": false, "models": false, "asks": true, "readsState": false},
		"kiro":        {"queue": true, "queueNow": false, "cursorQueue": false, "cont": false, "models": false, "asks": true, "readsState": true},
		"dsh":         {"queue": true, "queueNow": false, "cursorQueue": false, "cont": false, "models": false, "asks": true, "readsState": true},
		"claude":      {"queue": false, "queueNow": false, "cursorQueue": false, "cont": false, "models": false, "asks": true, "readsState": true},
		"antigravity": {"queue": true, "queueNow": false, "cursorQueue": false, "cont": false, "models": false, "asks": true, "readsState": true},
	}
	if !reflect.DeepEqual(got.Features, wantFeatures) || got.HostOfUnknown != "cursor" {
		t.Fatalf("features %v unknown→%s", got.Features, got.HostOfUnknown)
	}
	wantPicks := map[string]*hostPick{
		"cursor":      {List: "cursor.models", Fresh: true, Effort: true},
		"codex":       {List: "codex.models", Fresh: true, Effort: true},
		"kiro":        {List: "kiro.models"},
		"dsh":         {List: "dsh.models", Fresh: true, Effort: true},
		"claude":      {List: "claude.models", Fresh: true, Effort: true},
		"antigravity": {List: "antigravity.models", Fresh: true},
	}
	wantQuestions := map[string]string{"cursor": "cursor.ask.respond", "codex": "", "kiro": "", "dsh": "", "antigravity": "", "claude": ""}
	if !reflect.DeepEqual(got.Picks, wantPicks) || !reflect.DeepEqual(got.Questions, wantQuestions) {
		t.Fatalf("picks %v questions %v", got.Picks, got.Questions)
	}
	if !reflect.DeepEqual(got.Hashes, []string{"#/c/c%201%2F2", "#/codex/019e0000-aaaa", "#/kiro/sess_a%2Bb", "#/dsh/session-1", "#/antigravity/cascade01"}) {
		t.Fatalf("hashes %v", got.Hashes)
	}
	wantRoutes := []map[string]string{
		{"host": "cursor", "id": "abc"}, {"host": "cursor", "id": "a/b"}, {"host": "codex", "id": "019e0000-aaaa"}, {"host": "kiro", "id": "sess_a+b"}, {"host": "dsh", "id": "session-1"}, {"host": "antigravity", "id": "cascade01"},
		nil, nil, nil, nil,
	}
	if !reflect.DeepEqual(got.Routes, wantRoutes) {
		t.Fatalf("routes %v", got.Routes)
	}

	// a refused action is asked once; the others go on
	g := got.Guard
	if g.First.Code != "unauthorized" || !strings.Contains(g.First.Message, "tether devices grant dev_DEVICE kiro.interaction.respond") {
		t.Fatalf("first refusal: %+v", g.First)
	}
	if g.Second.Code != "unauthorized" || !g.Second.Guarded || g.Second.Message != g.First.Message || g.CallsAfterTwo != 1 {
		t.Fatalf("second refusal: %+v, node asked %d times", g.Second, g.CallsAfterTwo)
	}
	if g.OtherAction.OK == nil {
		t.Fatalf("another action was blocked: %+v", g.OtherAction)
	}
	if g.UnsupportedFirst.Code != "unsupported" || !strings.Contains(g.UnsupportedFirst.Message, "升级") || !g.UnsupportedSecond.Guarded || g.UnsupportedCalls != 1 {
		t.Fatalf("unsupported: %+v %+v calls %d", g.UnsupportedFirst, g.UnsupportedSecond, g.UnsupportedCalls)
	}
	if g.BusyFirst.Code != "unavailable" || g.BusySecond.Guarded || g.BusyCalls != 2 {
		t.Fatalf("a busy answer is not a refusal: %+v %+v calls %d", g.BusyFirst, g.BusySecond, g.BusyCalls)
	}
	if g.Command != "tether devices grant dev_DEVICE codex.conversations.list codex.conversation.read" {
		t.Fatalf("grant command %q", g.Command)
	}

	// what a person taps is always sent, what the page asks for by itself is not sent again once refused
	m := got.Manual
	if m.First.Code != "unauthorized" || m.First.Guarded || !m.Auto.Guarded || m.CallsAfterAuto != 1 {
		t.Fatalf("first tap and the page's own request: %+v %+v, node asked %d times", m.First, m.Auto, m.CallsAfterAuto)
	}
	if m.Second.Code != "unauthorized" || m.Second.Guarded || m.Third.Code != "unauthorized" || m.Third.Guarded || m.CallsAfterThird != 3 {
		t.Fatalf("taps again: %+v %+v, node asked %d times, want 3 (every tap goes out)", m.Second, m.Third, m.CallsAfterThird)
	}
	if m.AfterGrant.OK == nil || m.Remembered != 0 || m.AutoAfter.OK == nil {
		t.Fatalf("after the grant: tap %+v, remembered %d, the page's own request %+v", m.AfterGrant, m.Remembered, m.AutoAfter)
	}
	if m.RefusedAgain.Code != "unauthorized" || m.RefusedAgain.Guarded || m.AfterReset.OK == nil || m.Cleared != 0 {
		t.Fatalf("after a reset: refused again %+v, asked again %+v, remembered %d", m.RefusedAgain, m.AfterReset, m.Cleared)
	}

	// an approval whose text is nearly as long as the node cuts at is not seen whole; the node's word is believed
	if want := []bool{false, true, true, true, false, false, true, false, false, true}; !reflect.DeepEqual(got.Cuts, want) || got.NodeCut != 500 {
		t.Fatalf("cuts %v (want %v), the node's limit %d", got.Cuts, want, got.NodeCut)
	}

	// the time on a list row
	wantTimes := map[string]string{"none": "", "justNow": "刚刚", "minutes": "5 分钟", "today": "09:05", "yesterday": "昨天", "weekday": "周日", "older": "10-20"}
	if !reflect.DeepEqual(got.Times, wantTimes) {
		t.Fatalf("times %v, want %v", got.Times, wantTimes)
	}

	// the cache keeps to its budget, and a full storage costs it threads and not the write
	b := got.Budget
	if b.Size > 1500000 || b.Threads < 15 || b.Threads > 26 || !b.NewestKept || !b.OldestGone {
		t.Fatalf("budget: %d characters, %d threads, newest kept %v, oldest gone %v", b.Size, b.Threads, b.NewestKept, b.OldestGone)
	}
	if b.QuotaThrew || b.QuotaSize > 300000 || !b.QuotaNewestKept || !b.QuotaOldestGone {
		t.Fatalf("quota: threw %v, %d characters, newest kept %v, oldest gone %v", b.QuotaThrew, b.QuotaSize, b.QuotaNewestKept, b.QuotaOldestGone)
	}
	if b.NoneThrew {
		t.Fatal("a storage that takes nothing made the write throw")
	}

	// the Molten send, queue and question words have a sentence; words the page never saw stay generic
	for k, text := range got.NodeErrors {
		if (k == "strange") != (text == "电脑返回了一个还不认识的错误") || !regexp.MustCompile(`\p{Han}`).MatchString(text) {
			t.Errorf("node error %s: %q", k, text)
		}
	}
	if len(got.NodeErrors) != 115 {
		t.Fatalf("node errors %d %v", len(got.NodeErrors), got.NodeErrors)
	}
	wantSaid := map[string]string{
		"noModel":      "没有这个模型，没有发出去",
		"fastMax":      "Fast 要开 Max Mode，在 Cursor 里选，没有发出去",
		"notInWindow":  "这条对话不在 Molten 窗口里，停不了",
		"workspace":    "工作区得是本机上一个存在的绝对路径文件夹",
		"untrusted":    "这个工作区在 Cursor 里还没被信任，没有发出去",
		"noSteer":      "这版 Cursor 不能插话",
		"notSent":      "电脑没有及时回答，消息没有发出去",
		"moltenDidNot": "电脑上的 Cursor 没完成这次操作",
		"queuedCursor": "这条排在电脑上的 Cursor 里，这里只能删除",
		"moltenInUse":  "这台电脑正在用 Molten，只能在 Agents 窗口新建，没有发出去",
		"noStopGrant":  "这台设备不能停掉正在进行的一轮，没有发出去",
		"unknownModel": "选的模型没被接受，没有发出去",
		"queueDown":    "排队暂时不可用",
		"dshDown":      "电脑上的 DSH 没开",
		"dshMissing":   "tether 的 DSH 插件没装",
		"dshStale":     "tether 的 DSH 插件是旧版，重启 DSH 后生效",
		"agDown":       "Antigravity 没开，发不了；在电脑上打开它再试",
	}
	for k, want := range wantSaid {
		if got.NodeErrors[k] != want {
			t.Errorf("node error %s: %q, want %q", k, got.NodeErrors[k], want)
		}
	}
	// a card's changed is not the stop button's
	if got.NodeErrors["stopChanged"] != "这一轮已结束，新的一轮没有停" || got.NodeErrors["cardChanged"] == got.NodeErrors["stopChanged"] {
		t.Fatalf("changed: card %q stop %q", got.NodeErrors["cardChanged"], got.NodeErrors["stopChanged"])
	}
}
