package node

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	moltenspec "github.com/Miks221/tether-public/internal/cursor/adapters/v3_32_24/molten"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/cursor/molten"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc/rpctest"
	"github.com/Miks221/tether-public/internal/cursor/moltendb/moltentest"
	"github.com/Miks221/tether-public/internal/protocol"
)

func TestMoltenFollowupsRule(t *testing.T) {
	links := map[string]molten.Link{
		"sub1":  {Parent: "root1", Title: "Review"},
		"sub2":  {Parent: "sub1", Title: "Nested"},
		"emb1":  {Parent: "root1", Title: "Embedded", Embedded: true},
		"lsub":  {Parent: "dsub", Title: "Linked under a daemon subagent"},
		"over1": {Parent: "root1", Title: "Links win"},
	}
	sess := map[string]daemonSession{
		"root1": {},
		"dsub":  {parent: "root1", hidden: true},
		"dsub2": {parent: "dsub", hidden: true},
		"over1": {parent: "dsub", hidden: true},
	}
	on := func() (bool, bool) { return true, true }
	off := func() (bool, bool) { return false, true }
	unknown := func() (bool, bool) { return false, false }
	cases := []struct {
		name, id string
		gate     func() (bool, bool)
		sub, ok  bool
		why      string
		parent   string
	}{
		{"direct child, gate on", "sub1", on, true, true, "", "root1"},
		{"nested", "sub2", on, true, false, lockedNested, "sub1"},
		{"embedded", "emb1", on, true, false, lockedEmbedded, "root1"},
		{"gate off", "sub1", off, true, false, lockedGate, "root1"},
		{"gate unknown, direct child", "sub1", unknown, true, true, "", "root1"},
		{"gate unknown, nested", "sub2", unknown, true, false, lockedNested, "sub1"},
		{"no parent", "root1", on, false, false, "", ""},
		{"unknown session", "elsewhere", on, false, false, "", ""},
		{"parent only from the daemon list", "dsub", on, true, true, "", "root1"},
		{"nested through the daemon list", "dsub2", on, true, false, lockedNested, "dsub"},
		{"linked under a daemon subagent", "lsub", on, true, false, lockedNested, "dsub"},
		{"the links file before the daemon list", "over1", on, true, true, "", "root1"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, sub := moltenFollowupsOf(c.id, links, sess, c.gate)
			if sub != c.sub || s.ok != c.ok || s.why != c.why || s.parent != c.parent {
				t.Fatalf("sub %v ok %v why %q parent %q", sub, s.ok, s.why, s.parent)
			}
		})
	}
	// the gate is read only when the lineage leaves it to decide
	reads := 0
	count := func() (bool, bool) { reads++; return true, true }
	moltenFollowupsOf("sub2", links, sess, count)
	moltenFollowupsOf("emb1", links, sess, count)
	moltenFollowupsOf("root1", links, sess, count)
	if reads != 0 {
		t.Fatalf("gate read %d times", reads)
	}
	if _, sub := moltenFollowupsOf("sub1", nil, nil, count); sub || reads != 0 {
		t.Fatal("no links and no list still found a parent")
	}
}

// engine writes a file under the fixture's Molten engine directory.
func (f *moltenFixture) engine(rel, content string) {
	f.t.Helper()
	path := filepath.Join(f.user, "molten", rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		f.t.Fatal(err)
	}
	at := time.Now().Add(time.Duration(len(content)) * time.Millisecond)
	if err := os.Chtimes(path, at, at); err != nil {
		f.t.Fatal(err)
	}
}

func (f *moltenFixture) gate(on string) {
	f.t.Helper()
	f.engine("logs/molten.log", "2026-12-11T08:00:00.000Z [engine] [engine] statsig: turn window 5, gates {\"SECRET_gate_key\":true,\"glass_subagent_followups\":"+on+"}\n")
}

const testLinks = `{
	"sub1": {"parentId": "mol1", "title": "SECRET-link-title one"},
	"sub2": {"parentId": "sub1", "title": "SECRET-link-title two"}
}`

func pageJSON(t *testing.T, p any) string {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestMoltenSubagentReadFollowups(t *testing.T) {
	logs := &syncBuffer{}
	home := shortHome(t)
	user, setUser := moltenUserData(t)
	n := newMoltenNode(t, home, Options{Logger: slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))}, setUser)
	f := moltenFixtureOf(t, n, home, user)
	f.write(moltentest.Native("mol1"))
	f.write(moltentest.Child("sub1", "mol1"))
	f.write(moltentest.Child("sub2", "sub1"))
	f.engine("subagent-links.json", testLinks)
	f.gate("true")

	p := readPage(t, f.n, "sub1")
	want := db.Related{Kind: "subagent", Title: "Native sub1", Parent: &db.RelatedItem{ID: "mol1", Title: "Native mol1"}}
	if p.Source != "molten" || p.Related == nil || p.Related.Kind != want.Kind || p.Related.Title != want.Title || *p.Related.Parent != *want.Parent || p.Followups == nil || !*p.Followups {
		t.Fatalf("sub1 page related %+v followups %v", p.Related, p.Followups)
	}
	if raw := pageJSON(t, p); !strings.Contains(raw, `"followups":true`) || !strings.Contains(raw, `"related":{"title":"Native sub1","kind":"subagent","parent":{"id":"mol1","title":"Native mol1"}}`) {
		t.Fatalf("sub1 json %s", raw)
	}
	p = readPage(t, f.n, "sub2")
	if p.Related == nil || p.Related.Parent.ID != "sub1" || p.Followups == nil || *p.Followups {
		t.Fatalf("sub2 page related %+v followups %v", p.Related, p.Followups)
	}
	if raw := pageJSON(t, p); !strings.Contains(raw, `"followups":false`) {
		t.Fatalf("sub2 json %s", raw)
	}
	p = readPage(t, f.n, "mol1")
	if p.Related != nil || p.Followups != nil {
		t.Fatalf("ordinary page related %+v followups %v", p.Related, p.Followups)
	}
	if raw := pageJSON(t, p); strings.Contains(raw, "followups") || strings.Contains(raw, `"related"`) {
		t.Fatalf("ordinary json %s", raw)
	}
	later, err := call(t, f.n, "conversation.read", `{"id":"sub1","before_rowid":99}`)
	if err != nil {
		t.Fatal(err)
	}
	if raw := pageJSON(t, later); strings.Contains(raw, "followups") || strings.Contains(raw, `"related"`) {
		t.Fatalf("later page json %s", raw)
	}

	f.gate("false")
	if p := readPage(t, f.n, "sub1"); p.Followups == nil || *p.Followups {
		t.Fatalf("gate off: followups %v", p.Followups)
	}
	if got := logs.String(); strings.Contains(got, "SECRET") || !strings.Contains(got, `"known":true`) {
		t.Fatalf("log:\n%s", got)
	}
}

func TestMoltenSubagentReadTitleFromLinks(t *testing.T) {
	f := moltenFix(t)
	child := moltentest.Child("sub1", "mol1")
	child.Title = ""
	f.write(moltentest.Native("mol1"))
	f.write(child)
	f.engine("subagent-links.json", `{"sub1": {"parentId": "mol1", "title": "From the links file"}}`)
	p := readPage(t, f.n, "sub1")
	if p.Related == nil || p.Related.Title != "From the links file" || p.Followups == nil || !*p.Followups {
		t.Fatalf("related %+v followups %v", p.Related, p.Followups)
	}
}

// moltenFamily is a Molten fixture whose daemon lists mol1, its subagent
// sub1 and sub1's own subagent sub2, all idle, with the gate on.
func moltenFamily(t *testing.T, links bool) (*moltenFixture, *rpctest.Daemon) {
	t.Helper()
	f := moltenFix(t)
	d := f.daemon()
	f.cur.run(true)
	f.write(moltentest.Native("mol1"))
	f.write(moltentest.Child("sub1", "mol1"))
	f.write(moltentest.Child("sub2", "sub1"))
	if links {
		f.engine("subagent-links.json", testLinks)
	}
	f.gate("true")
	s := moltenspec.Spec()
	onSessions(d,
		daemonRow("mol1", s.Enums.SessionIdle),
		daemonRow("sub1", s.Enums.SessionIdle, s.List.Parent, "mol1"),
		daemonRow("sub2", s.Enums.SessionIdle, s.List.Parent, "sub1"))
	f.step()
	for _, id := range []string{"mol1", "sub1", "sub2"} {
		if r, why := f.n.moltenRoute(context.Background(), id); r != routeMolten {
			t.Fatalf("%s route %v (%s)", id, r, why)
		}
	}
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return moltenLanded("turn-1", "turn-1") })
	return f, d
}

const lockedSend = "send: follow-ups aren't available for this subagent; nothing was sent"

func TestMoltenSubagentParentFromDaemon(t *testing.T) {
	f, _ := moltenFamily(t, false)
	if p := readPage(t, f.n, "sub1"); p.Related == nil || p.Related.Parent.ID != "mol1" || p.Followups == nil || !*p.Followups {
		t.Fatalf("sub1 related %+v followups %v", p.Related, p.Followups)
	}
	if p := readPage(t, f.n, "sub2"); p.Related == nil || p.Related.Parent.ID != "sub1" || p.Followups == nil || *p.Followups {
		t.Fatalf("sub2 related %+v followups %v", p.Related, p.Followups)
	}
}

func TestMoltenSendFollowupSubagent(t *testing.T) {
	f, d := moltenFamily(t, true)
	if _, err := call(t, f.n, "conversation.send", `{"id":"sub1","text":"one more"}`); err != nil {
		t.Fatal(err)
	}
	calls := d.CallsTo(rpc.SendMessage())
	if len(calls) != 1 {
		t.Fatalf("sends %d", len(calls))
	}
	assertSendShape(t, decodeBody(t, calls[0].Body), "sub1", "one more")
}

func TestMoltenSendLockedSubagentRefused(t *testing.T) {
	refused := func(t *testing.T, err error) {
		t.Helper()
		if code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), lockedSend) {
			t.Fatalf("%v", err)
		}
	}
	nothingSent := func(t *testing.T, d *rpctest.Daemon) {
		t.Helper()
		for _, m := range []rpc.Method{rpc.SendMessage(), rpc.SendAction(), rpc.InterruptTurn()} {
			if n := len(d.CallsTo(m)); n != 0 {
				t.Fatalf("%v called %d times", m, n)
			}
		}
	}
	t.Run("idle", func(t *testing.T) {
		f, d := moltenFamily(t, true)
		_, err := call(t, f.n, "conversation.send", `{"id":"sub2","text":"follow up"}`)
		refused(t, err)
		nothingSent(t, d)
		if f.n.Queue.Len("sub2") != 0 {
			t.Fatal("queued")
		}
	})
	t.Run("running", func(t *testing.T) {
		f, d := moltenFamily(t, true)
		s := moltenspec.Spec()
		onSessions(d,
			daemonRow("mol1", s.Enums.SessionIdle),
			daemonRow("sub1", s.Enums.SessionIdle, s.List.Parent, "mol1"),
			daemonRow("sub2", s.Enums.SessionRunning, s.List.Parent, "sub1", s.List.RunningTurn, "turn-run"))
		f.step()
		for _, args := range []string{`{"id":"sub2","text":"later"}`, `{"id":"sub2","text":"now","now":true}`} {
			_, err := call(t, f.n, "conversation.send", args)
			refused(t, err)
		}
		nothingSent(t, d)
		if f.n.Queue.Len("sub2") != 0 {
			t.Fatal("queued")
		}
	})
	t.Run("send now and steer a queued item", func(t *testing.T) {
		f, d := moltenFamily(t, true)
		s := moltenspec.Spec()
		onSessions(d,
			daemonRow("mol1", s.Enums.SessionIdle),
			daemonRow("sub1", s.Enums.SessionIdle, s.List.Parent, "mol1"),
			daemonRow("sub2", s.Enums.SessionRunning, s.List.Parent, "sub1", s.List.RunningTurn, "turn-run", s.List.QueuedTurns, []string{"turnq"}))
		f.step()
		it, _, err := f.n.Queue.EnqueueAttached(hostCursorMolten, "sub2", "queued earlier", "local", "", "", "", nil, nil, f.n.now())
		if err != nil {
			t.Fatal(err)
		}
		before := f.n.Queue.List("sub2")
		for _, args := range []string{
			`{"id":"sub2","text":"x","item_id":"` + it.ID + `"}`,
			`{"id":"sub2","text":"x","item_id":"` + it.ID + `","steer":true}`,
			`{"id":"sub2","text":"x","item_id":"turnq","steer":true}`,
		} {
			_, err := call(t, f.n, "conversation.send", args)
			refused(t, err)
		}
		nothingSent(t, d)
		after := f.n.Queue.List("sub2")
		if len(after) != len(before) || after[0].ID != before[0].ID || after[0].Text != before[0].Text {
			t.Fatalf("queue %+v, was %+v", after, before)
		}
	})
	t.Run("gate off", func(t *testing.T) {
		f, d := moltenFamily(t, true)
		f.gate("false")
		_, err := call(t, f.n, "conversation.send", `{"id":"sub1","text":"follow up"}`)
		refused(t, err)
		nothingSent(t, d)
		if _, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"the parent still takes it"}`); err != nil {
			t.Fatal(err)
		}
		if len(d.CallsTo(rpc.SendMessage())) != 1 {
			t.Fatal("the parent's send did not go")
		}
	})
}

func TestMoltenQueuedItemHeldForLockedSubagent(t *testing.T) {
	f, d := moltenFamily(t, true)
	it, _, err := f.n.Queue.EnqueueAttached(hostCursorMolten, "sub2", "queued before the update", "local", "", "", "", nil, nil, f.n.now())
	if err != nil {
		t.Fatal(err)
	}
	sub := f.n.Hub.Subscribe(16)
	defer sub.Close()
	sub.Watch("sub2", true)
	f.n.hostTry("sub2", "send", time.Time{})
	if n := len(d.CallsTo(rpc.SendMessage())); n != 0 {
		t.Fatalf("delivered %d", n)
	}
	items := f.n.Queue.List("sub2")
	if len(items) != 1 || items[0].ID != it.ID || items[0].Text != it.Text {
		t.Fatalf("queue %+v", items)
	}
	if !f.n.held("sub2") {
		t.Fatal("not held")
	}
	if st := f.n.queueState("sub2"); st == nil || st.Held != "stopped" {
		t.Fatalf("face %+v", st)
	}
	deadline := time.After(time.Second)
	for {
		select {
		case ev := <-sub.Events():
			if ev.Type == protocol.EventConversation && strings.Contains(string(ev.Data), `"reason":"followups"`) {
				if !strings.Contains(string(ev.Data), it.ID) {
					t.Fatalf("event %s", ev.Data)
				}
				return
			}
		case <-deadline:
			t.Fatal("no failed event for the held item")
		}
	}
}

func TestMoltenCiteConversation(t *testing.T) {
	f := moltenFix(t)
	const id = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	const other = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	f.write(moltentest.Child(id, "mol1"))
	root := t.TempDir()
	f.n.SetTranscriptRoot(root)

	got, err := call(t, f.n, "conversation.read", `{"transcript":"`+id+`"}`)
	if err != nil {
		t.Fatal(err)
	}
	if raw := pageJSON(t, got); raw != `{"found":false,"conversation":true}` {
		t.Fatalf("molten cite %s", raw)
	}

	dir := filepath.Join(root, "desk", "agent-transcripts", id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	body := "{\"role\":\"user\",\"message\":{\"content\":[{\"type\":\"text\",\"text\":\"old request\"}]}}\n"
	if err := os.WriteFile(filepath.Join(dir, id+".jsonl"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = call(t, f.n, "conversation.read", `{"transcript":"`+id+`"}`)
	if err != nil {
		t.Fatal(err)
	}
	if raw := pageJSON(t, got); !strings.Contains(raw, `"found":true`) || !strings.Contains(raw, "old request") || !strings.Contains(raw, `"conversation":true`) {
		t.Fatalf("molten cite with a transcript %s", raw)
	}

	got, err = call(t, f.n, "conversation.read", `{"transcript":"`+other+`"}`)
	if err != nil {
		t.Fatal(err)
	}
	if raw := pageJSON(t, got); strings.Contains(raw, "conversation") {
		t.Fatalf("cite elsewhere %s", raw)
	}
}
