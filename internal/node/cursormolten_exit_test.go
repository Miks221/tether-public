package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/cursor/launch"
	"github.com/Miks221/tether-public/internal/cursor/molten"
	"github.com/Miks221/tether-public/internal/protocol"
)

const moltenTestVersion = "3.32.25"

// moltenSpec is the registered spec the fixtures are laid out with.
func moltenSpec(t *testing.T) *molten.Spec {
	t.Helper()
	spec := adapters.MoltenFor(moltenTestVersion)
	if spec == nil {
		t.Fatal("3.32.25 has no Molten spec")
	}
	return spec
}

func moltenHome(t *testing.T) (string, *molten.Spec) {
	t.Helper()
	return t.TempDir(), moltenSpec(t)
}

func moltenSession(t *testing.T, root, id string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, moltenSpec(t).Root.Sessions, id), 0o700); err != nil {
		t.Fatal(err)
	}
}

func selectedRoot(home string, spec *molten.Spec) string {
	return molten.DefaultRoot(runtime.GOOS, home, spec.Root, spec.Root.DefaultDataFolder)
}

func newMoltenNode(t *testing.T, home string, opt Options, mods ...func(*config.Node)) *Node {
	t.Helper()
	cfg := testConfig(t)
	cfg.Cursor.Version = moltenTestVersion
	for _, m := range mods {
		m(&cfg)
	}
	if opt.Version == "" {
		opt.Version = "test"
	}
	n, err := New(cfg, opt)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Close)
	n.setMoltenHome(home)
	return n
}

func moltenBridge(t *testing.T, home string, opt Options, mods ...func(*config.Node)) *Node {
	t.Helper()
	mods = append([]func(*config.Node){func(c *config.Node) { c.Cursor.Version = moltenTestVersion }}, mods...)
	n, _ := startBridgeNodeWith(t, opt, mods...)
	n.setMoltenHome(home)
	return n
}

func enqueueText(t *testing.T, n *Node, conv, text string) {
	t.Helper()
	if _, _, err := n.Queue.Enqueue(conv, text, "test", n.now()); err != nil {
		t.Fatal(err)
	}
}

func stopHook(t *testing.T, n *Node, conv, status, gen string) string {
	t.Helper()
	payload := fmt.Sprintf(`{"conversation_id":%q,"generation_id":%q,"status":%q,"loop_count":0}`, conv, gen, status)
	return hook(t, n, "stop", payload)
}

func moltenClock() (func() time.Time, func(time.Duration)) {
	var mu sync.Mutex
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	return func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}, func(d time.Duration) {
			mu.Lock()
			now = now.Add(d)
			mu.Unlock()
		}
}

func dialCursor(t *testing.T, n *Node, id int, glass bool) *fakeBridge {
	t.Helper()
	fb, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{WindowID: id, Version: "3.32.24"})
	if err != nil {
		t.Fatal(err)
	}
	fb.send(BridgeState{InputReady: true, Focused: glass, Glass: glass, GlassReady: glass})
	return fb
}

func waitBridge(t *testing.T, n *Node, want int) {
	t.Helper()
	waitFor(t, underLoad, func() bool { return n.br.count() == want })
}

// watchUI subscribes before a bridge report so the test can wait until that
// report's idle handling has finished.
func watchUI(t *testing.T, n *Node, conv string) *Sub {
	t.Helper()
	sub := n.Hub.Subscribe(16)
	t.Cleanup(sub.Close)
	sub.Watch(conv, true)
	return sub
}

func waitUI(t *testing.T, sub *Sub, conv string) {
	t.Helper()
	deadline := time.After(underLoad)
	for {
		select {
		case ev, ok := <-sub.Events():
			if !ok {
				t.Fatal("subscription closed")
			}
			if ev.Type == protocol.EventConversation && ev.Conversation == conv && strings.Contains(string(ev.Data), `"type":"ui"`) {
				return
			}
		case <-deadline:
			t.Fatalf("no ui report for %s", conv)
		}
	}
}

func TestMoltenStopHookNoFollowup(t *testing.T) {
	home, spec := moltenHome(t)
	root := selectedRoot(home, spec)
	for _, id := range []string{"convFollow", "convErr", "convAbort", "convKeep"} {
		moltenSession(t, root, id)
	}
	n := newMoltenNode(t, home, Options{})
	enqueueText(t, n, "convFollow", "stay-queued")
	if out := stopHook(t, n, "convFollow", "completed", "g1"); out != "{}" || strings.Contains(out, "followup_message") {
		t.Fatalf("completed reply %s", out)
	}
	if got := queueTexts(t, n, "convFollow"); got != "stay-queued" {
		t.Fatalf("queue %q, want the item left in place", got)
	}
	if n.held("convFollow") {
		t.Fatal("completed hook changed the hold")
	}

	enqueueText(t, n, "convErr", "err-item")
	if out := stopHook(t, n, "convErr", "error", "g1"); out != "{}" || n.held("convErr") {
		t.Fatalf("error reply %s held %v, want {} and no hold", out, n.held("convErr"))
	}
	if got := queueTexts(t, n, "convErr"); got != "err-item" {
		t.Fatalf("error queue %q", got)
	}

	enqueueText(t, n, "convAbort", "abort-item")
	if out := stopHook(t, n, "convAbort", "aborted", "g1"); out != "{}" || n.held("convAbort") {
		t.Fatalf("aborted reply %s held %v", out, n.held("convAbort"))
	}

	enqueueText(t, n, "convKeep", "kept")
	n.setStopHold("convKeep", "error", "g0", n.now())
	if !n.held("convKeep") {
		t.Fatal("precondition: hold not set")
	}
	if out := stopHook(t, n, "convKeep", "completed", "g1"); out != "{}" || !n.held("convKeep") {
		t.Fatalf("completed reply %s held %v, want the earlier hold kept", out, n.held("convKeep"))
	}
	if got := queueTexts(t, n, "convKeep"); got != "kept" {
		t.Fatalf("held queue %q", got)
	}
}

func TestOwnedChecksAllCandidateRoots(t *testing.T) {
	home, spec := moltenHome(t)
	root := selectedRoot(home, spec)
	alt := root + "-alt"
	back := filepath.Join(root, spec.Root.Backends, "be1")
	over := filepath.Join(home, "override-root")
	linkedTarget := filepath.Join(home, "linked-target")
	moltenSession(t, alt, "convAlt")
	moltenSession(t, back, "convBack")
	moltenSession(t, over, "convOver")
	moltenSession(t, linkedTarget, "convLink")
	link := root + "-link"
	if err := os.Symlink(linkedTarget, link); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, spec.Root.Sessions), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(linkedTarget, spec.Root.Sessions, "convLink"), filepath.Join(root, spec.Root.Sessions, "convSym")); err != nil {
		t.Fatal(err)
	}
	n := moltenBridge(t, home, Options{})
	// Not via config: validation measures the real home, and this directory
	// is only a candidate root the guard must still see.
	n.setMoltenOverride(over)
	fb := dialCursor(t, n, 1, false)
	sub := watchUI(t, n, "convAlt")
	fb.send(BridgeState{Active: "convAlt", InputReady: true, Focused: true})
	waitUI(t, sub, "convAlt")
	for _, id := range []string{"convAlt", "convBack", "convOver", "convLink"} {
		enqueueText(t, n, id, "item-"+id)
		if n.br.pick(id) != nil {
			t.Fatalf("pick %s", id)
		}
		if out := stopHook(t, n, id, "completed", "g1"); out != "{}" {
			t.Fatalf("%s reply %s", id, out)
		}
		if got := queueTexts(t, n, id); got != "item-"+id {
			t.Fatalf("%s queue %q", id, got)
		}
	}
	if n.br.pick("plainconv") == nil {
		t.Fatal("a conversation with no session directory was not picked")
	}
	if ops := fb.opList(); len(ops) != 0 {
		t.Fatalf("bridge ops %v", ops)
	}
	// The last path component is a symlink: Lstat must not treat it as the session.
	if n.br.pick("convSym") == nil {
		t.Fatal("symlinked session directory was treated as owned")
	}
}

func TestOwnedRootsCached(t *testing.T) {
	home, spec := moltenHome(t)
	root := selectedRoot(home, spec)
	now, advance := moltenClock()
	n := newMoltenNode(t, home, Options{Now: now})
	moltenSession(t, root, "convNow")
	enqueueText(t, n, "convNow", "now-item")
	if out := stopHook(t, n, "convNow", "completed", "g1"); out != "{}" {
		t.Fatalf("listed root: %s", out)
	}
	moltenSession(t, root, "convFresh")
	enqueueText(t, n, "convFresh", "fresh-item")
	if out := stopHook(t, n, "convFresh", "completed", "g1"); out != "{}" {
		t.Fatalf("new session under a listed root: %s", out)
	}
	late := root + "-late"
	moltenSession(t, late, "convLate")
	enqueueText(t, n, "convLate", "late-item")
	out := stopHook(t, n, "convLate", "completed", "g1")
	if !strings.Contains(out, "followup_message") || queueTexts(t, n, "convLate") != "" {
		t.Fatalf("new root inside 30s must not be owned yet, reply %s queue %q", out, queueTexts(t, n, "convLate"))
	}
	advance(30*time.Second + time.Millisecond)
	enqueueText(t, n, "convLate", "late-again")
	if out := stopHook(t, n, "convLate", "completed", "g2"); out != "{}" || queueTexts(t, n, "convLate") != "late-again" {
		t.Fatalf("after the cache window: reply %s queue %q", out, queueTexts(t, n, "convLate"))
	}

	// More roots than the guard lists: a conversation in none of them is still owned.
	busy, busySpec := moltenHome(t)
	busyRoot := selectedRoot(busy, busySpec)
	parent := filepath.Dir(busyRoot)
	base := filepath.Base(busyRoot)
	for i := 0; i < 70; i++ {
		if err := os.MkdirAll(filepath.Join(parent, fmt.Sprintf("%s-%02d", base, i)), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	bn := newMoltenNode(t, busy, Options{})
	enqueueText(t, bn, "convTrunc", "trunc-item")
	if out := stopHook(t, bn, "convTrunc", "completed", "g1"); out != "{}" || queueTexts(t, bn, "convTrunc") != "trunc-item" {
		t.Fatalf("truncated listing must fail closed, reply %s queue %q", out, queueTexts(t, bn, "convTrunc"))
	}
}

func TestMoltenAutoResumeSkips(t *testing.T) {
	home, spec := moltenHome(t)
	moltenSession(t, selectedRoot(home, spec), "convAuto")
	n := moltenBridge(t, home, Options{})
	fb := dialCursor(t, n, 1, true)
	waitBridge(t, n, 1)
	turnOn(t, n, 20*time.Millisecond)
	sawRunning(t, n, fb, "convAuto")
	reportStop(fb, "convAuto", resumable("convAuto", 1))
	deadline := time.Now().Add(750 * time.Millisecond)
	for time.Now().Before(deadline) {
		if ops := fb.opList(); len(ops) != 0 {
			t.Fatalf("auto-resume ops %v", ops)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestMoltenContinueInLineSkips(t *testing.T) {
	home, spec := moltenHome(t)
	root := selectedRoot(home, spec)
	moltenSession(t, root, "convLine")
	moltenSession(t, root, "convResume")
	n := moltenBridge(t, home, Options{}, func(c *config.Node) { c.Policy.NetworkResumeLimit = 3 })
	fb := dialCursor(t, n, 1, true)
	waitBridge(t, n, 1)
	line := Card{ID: "k-line", Conversation: "convLine", Text: "Connection failed The connection stalled. Please try again.", Buttons: []string{"Dismiss"}}
	fb.send(BridgeState{Active: "convLine", InputReady: true, Focused: true, Glass: true, GlassReady: true, Cards: []Card{line}})
	waitFor(t, underLoad, func() bool { return n.cardShownFor(line.ID, "convLine") })
	n.continueInLine("convLine", line, n.br.list()[0].table.rule(line))
	if ops := fb.opList(); len(ops) != 0 {
		t.Fatalf("continue ops %v", ops)
	}

	resume := Card{ID: "k-resume", Conversation: "convResume", Text: "Connection failed The connection stalled. Please try again.", Buttons: []string{"Resume"}}
	fb.send(BridgeState{Active: "convResume", InputReady: true, Focused: true, Glass: true, GlassReady: true, Cards: []Card{resume}})
	waitFor(t, underLoad, func() bool { return n.cardShownFor(resume.ID, "convResume") })
	c := n.br.list()[0]
	st := c.snapshot()
	var shown Card
	for _, k := range st.Cards {
		if k.ID == resume.ID {
			shown = k
		}
	}
	n.autoNetwork(c, "convResume", shown, c.table.rule(shown))
	if ops := fb.opList(); len(ops) != 0 {
		t.Fatalf("resume click ops %v", ops)
	}
}

func TestMoltenBridgeNotPickedAnyPath(t *testing.T) {
	surfaces := []struct {
		name string
		surf molten.Surface
		set  bool
		off  bool
	}{
		{name: "unknown", surf: molten.SurfaceUnknown, set: true},
		{name: "glass?", surf: molten.SurfaceGlassHint, set: true},
		{name: "molten?", surf: molten.SurfaceMoltenHint, set: true},
		{name: "switch-off"},
	}
	for _, tc := range surfaces {
		t.Run(tc.name, func(t *testing.T) {
			home, spec := moltenHome(t)
			moltenSession(t, selectedRoot(home, spec), "convBlock")
			var mods []func(*config.Node)
			if tc.off {
				mods = append(mods, func(c *config.Node) {
					off := false
					c.Cursor.Molten = &off
				})
			}
			mods = append(mods, func(c *config.Node) { c.Policy.NetworkResumeLimit = 0 })
			n := moltenBridge(t, home, Options{}, mods...)
			if tc.set {
				n.setMoltenSurface(tc.surf)
			}
			fb := dialCursor(t, n, 1, true)
			sub := watchUI(t, n, "convBlock")
			fb.send(BridgeState{Active: "convBlock", InputReady: true, Focused: true, Glass: true, GlassReady: true})
			waitUI(t, sub, "convBlock")
			if n.br.pick("convBlock") != nil {
				t.Fatal("pick")
			}
			k := Card{ID: "k-block", Conversation: "convBlock", Text: "Connection failed The connection stalled. Please try again.", Buttons: []string{"Dismiss"}}
			fb.send(BridgeState{Active: "convBlock", InputReady: true, Focused: true, Glass: true, GlassReady: true, Cards: []Card{k}})
			waitUI(t, sub, "convBlock")
			n.continueInLine("convBlock", k, n.br.list()[0].table.rule(k))
			enqueueText(t, n, "convBlock", "queued-head")
			n.tryDispatch("convBlock", "idle")
			enqueueText(t, n, "convBlock", "stop-head")
			if out := stopHook(t, n, "convBlock", "completed", "g9"); out != "{}" {
				t.Fatalf("stop reply %s", out)
			}
			if got := queueTexts(t, n, "convBlock"); got != "queued-head,stop-head" {
				t.Fatalf("queue %q", got)
			}
			if ops := fb.opList(); len(ops) != 0 {
				t.Fatalf("ops %v", ops)
			}
		})
	}
}

func TestMoltenGlassModeSubmitOnly(t *testing.T) {
	home, spec := moltenHome(t)
	moltenSession(t, selectedRoot(home, spec), "convBoth")
	n := moltenBridge(t, home, Options{})
	n.setMoltenSurface(molten.SurfaceGlass)
	n.SetHistory(&fakeHistory{list: []db.Conversation{{ID: "convBoth"}}})
	glass := dialCursor(t, n, 1, true)
	classic := dialCursor(t, n, 2, false)
	classic.send(BridgeState{Active: "convBoth", InputReady: true, Focused: false})
	waitBridge(t, n, 2)
	waitFor(t, underLoad, func() bool { return n.br.glass() != nil })
	res, err := call(t, n, "conversation.send", `{"id":"convBoth","text":"ping-glass"}`)
	if err != nil {
		t.Fatal(err)
	}
	if m, _ := res.(map[string]any); m["sent"] != true {
		t.Fatalf("send result %v", res)
	}
	if opsWith(glass, "submit", "convBoth", "ping-glass") != 1 {
		t.Fatalf("glass ops %v", glass.opList())
	}
	for _, op := range glass.opList() {
		if strings.HasPrefix(op, "send ") || strings.HasPrefix(op, "open_conversation ") {
			t.Fatalf("glass typed %v", glass.opList())
		}
	}
	if ops := classic.opList(); len(ops) != 0 {
		t.Fatalf("classic ops %v", ops)
	}
	enqueueText(t, n, "convBoth", "still-queued")
	if out := stopHook(t, n, "convBoth", "completed", "g1"); out != "{}" || queueTexts(t, n, "convBoth") != "still-queued" {
		t.Fatalf("stop reply %s queue %q", out, queueTexts(t, n, "convBoth"))
	}
}

func TestMoltenGlassModeMoltenOnlyBlocked(t *testing.T) {
	home, spec := moltenHome(t)
	moltenSession(t, selectedRoot(home, spec), "convOnly")
	n := moltenBridge(t, home, Options{})
	n.setMoltenSurface(molten.SurfaceGlass)
	n.SetHistory(&fakeHistory{})
	fb := dialCursor(t, n, 1, true)
	fb.send(BridgeState{Active: "convOnly", InputReady: true, Focused: true, Glass: true, GlassReady: true})
	waitBridge(t, n, 1)
	if n.br.pick("convOnly") != nil {
		t.Fatal("pick")
	}
	if _, err := call(t, n, "conversation.send", `{"id":"convOnly","text":"nope"}`); err == nil {
		t.Fatal("send succeeded")
	}
	if ops := fb.opList(); len(ops) != 0 {
		t.Fatalf("ops %v", ops)
	}
}

func TestMoltenNoDeeplinkUnlessGlass(t *testing.T) {
	for _, surf := range []molten.Surface{molten.SurfaceMolten, molten.SurfaceMoltenHint, molten.SurfaceGlassHint, molten.SurfaceUnknown} {
		t.Run(string(surf), func(t *testing.T) {
			home, _ := moltenHome(t)
			n := newMoltenNode(t, home, Options{})
			n.setMoltenSurface(surf)
			n.newChatDelay = 0
			fc := &fakeCursor{running: true, pid: 7}
			n.SetCursor(fc)
			_, err := call(t, n, "conversation.new", `{"prompt":"hello"}`)
			if err == nil || len(fc.urls) != 0 || fc.launches != 0 {
				t.Fatalf("surface %s err %v urls %v launches %d", surf, err, fc.urls, fc.launches)
			}
		})
	}
	t.Run("glass", func(t *testing.T) {
		home, _ := moltenHome(t)
		n := newMoltenNode(t, home, Options{})
		n.setMoltenSurface(molten.SurfaceGlass)
		n.newChatDelay = 0
		fc := &fakeCursor{running: true, pid: 7}
		n.SetCursor(fc)
		res, err := call(t, n, "conversation.new", `{"prompt":"hello"}`)
		if err != nil || len(fc.urls) != 1 {
			t.Fatalf("glass deeplink err %v urls %v result %v", err, fc.urls, res)
		}
	})
	t.Run("no-spec", func(t *testing.T) {
		n, _ := newTestNode(t)
		n.newChatDelay = 0
		fc := &fakeCursor{running: true, pid: 7}
		n.SetCursor(fc)
		if _, err := call(t, n, "conversation.new", `{"prompt":"hello"}`); err != nil || len(fc.urls) != 1 {
			t.Fatalf("version without a spec: err %v urls %v", err, fc.urls)
		}
	})
	t.Run("bridge-not-found", func(t *testing.T) {
		home, _ := moltenHome(t)
		n := moltenBridge(t, home, Options{})
		n.setMoltenSurface(molten.SurfaceMolten)
		n.newChatDelay = 0
		fc := &fakeCursor{running: true, pid: 7}
		n.SetCursor(fc)
		fb := dialCursor(t, n, 1, true)
		fb.send(BridgeState{Glass: true, GlassReady: true, Focused: true, InputReady: true})
		waitBridge(t, n, 1)
		fb.mu.Lock()
		fb.reply = func(string, json.RawMessage) (any, string) { return nil, "not-found" }
		fb.mu.Unlock()
		_, err := call(t, n, "conversation.new", `{"prompt":"hello"}`)
		if err == nil || len(fc.urls) != 0 {
			t.Fatalf("molten bridge refusal err %v urls %v", err, fc.urls)
		}
	})
}

const stalledText = "Connection failed The connection stalled. Please try again."

var approvalRun = Card{ID: "a1", Text: "Waiting for approval go test ./...", Buttons: []string{"Run", "Skip"}}

func cardFor(k Card, conv string) Card {
	k.Conversation = conv
	return k
}

// waitCards waits until window c shows conv in front with exactly the cards given.
func waitCards(t *testing.T, c *bridgeConn, active string, ids ...string) {
	t.Helper()
	waitFor(t, underLoad, func() bool {
		st := c.snapshot()
		if st.Active != active || len(st.Cards) != len(ids) {
			return false
		}
		for i, k := range st.Cards {
			if k.ID != ids[i] {
				return false
			}
		}
		return true
	})
}

func TestMoltenCardClickBlocked(t *testing.T) {
	home, spec := moltenHome(t)
	moltenSession(t, selectedRoot(home, spec), "convCard")
	n := moltenBridge(t, home, Options{}, func(c *config.Node) { c.Policy.NetworkResumeLimit = 0 })
	fb := clickingBridge(t, n)
	waitBridge(t, n, 1)
	c := n.br.list()[0]
	ctx := context.Background()

	// Cards that name the Molten conversation, shown while another one is in front.
	resume := Card{ID: "n1", Conversation: "convCard", Text: stalledText, Buttons: []string{"Resume"}}
	fb.show("plainFront", resume, cardFor(approvalRun, "convCard"))
	waitCards(t, c, "plainFront", "n1", "a1")
	if err := n.clickCard(ctx, c, "a1", "Run"); !errors.Is(err, errMoltenExit) {
		t.Fatalf("clickCard on the Molten conversation's card: %v", err)
	}
	for _, args := range []string{`{"id":"convCard","card_id":"a1","allow":true}`, `{"card_id":"a1","allow":false}`} {
		if _, err := call(t, n, "approval.answer", args); code(err) != protocol.CodeUnavailable {
			t.Fatalf("approval.answer %s: %v", args, err)
		}
	}
	if _, err := call(t, n, "interrupt.handle", `{"id":"convCard","class":"network","action":"resume"}`); code(err) != protocol.CodeUnavailable {
		t.Fatalf("resume: %v", err)
	}

	// Cards that name no conversation act on the one in front: the Molten one.
	bare := Card{ID: "n2", Text: stalledText, Buttons: []string{"Resume"}}
	bareRun := approvalRun
	bareRun.ID = "a2"
	fb.show("convCard", bare, bareRun)
	waitCards(t, c, "convCard", "n2", "a2")
	if err := n.clickCard(ctx, c, "a2", "Run"); !errors.Is(err, errMoltenExit) {
		t.Fatalf("clickCard on a card in front of the Molten conversation: %v", err)
	}
	if _, err := call(t, n, "approval.answer", `{"card_id":"a2","allow":true}`); code(err) != protocol.CodeUnavailable {
		t.Fatalf("approval.answer: %v", err)
	}
	if _, err := call(t, n, "cursor.dismiss", `{"kind":"approval"}`); code(err) != protocol.CodeUnavailable {
		t.Fatalf("cursor.dismiss: %v", err)
	}
	if got := clicks(fb); len(got) != 0 {
		t.Fatalf("pressed %v", got)
	}

	// The same card in front of a conversation that is not Molten's is pressed.
	fb.show("plainFront", bareRun)
	waitCards(t, c, "plainFront", "a2")
	if _, err := call(t, n, "approval.answer", `{"card_id":"a2","allow":true}`); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(clicks(fb), " "); got != `{"card_id":"a2","label":"Run"}` {
		t.Fatalf("clicks %s", got)
	}

	// Model terms are not accepted by themselves for a Molten conversation.
	auto := moltenBridge(t, home, Options{}, termsRule, func(c *config.Node) { c.Policy.AutoAcceptModelTerms = true })
	fa := clickingBridge(t, auto)
	asub := auto.Hub.Subscribe(64)
	defer asub.Close()
	fa.show("plainFront", cardFor(termsPrompt, "convCard"))
	if ev, _ := nextInterrupt(t, asub); ev.Action != "notify" || ev.Auto {
		t.Fatalf("terms on a Molten conversation: %+v", ev)
	}
	time.Sleep(100 * time.Millisecond)
	if got := clicks(fa); len(got) != 0 {
		t.Fatalf("terms pressed %v", got)
	}
}

func TestMoltenInterruptBlocked(t *testing.T) {
	home, spec := moltenHome(t)
	moltenSession(t, selectedRoot(home, spec), "convStop")
	n := moltenBridge(t, home, Options{}, termsRule, func(c *config.Node) { c.Policy.NetworkResumeLimit = 0 })
	fb := clickingBridge(t, n)
	waitBridge(t, n, 1)
	c := n.br.list()[0]
	resume := Card{ID: "n1", Conversation: "convStop", Text: stalledText, Buttons: []string{"Resume"}}
	terms := Card{ID: "t1", Text: termsPrompt.Text, Buttons: termsPrompt.Buttons}
	fb.show("convStop", resume, terms)
	waitCards(t, c, "convStop", "n1", "t1")
	for _, tc := range []struct{ action, args string }{
		{"interrupt.handle", `{"id":"convStop","class":"network","action":"resume"}`},
		{"interrupt.handle", `{"class":"network","action":"resume"}`},
		{"interrupt.handle", `{"id":"convStop","class":"model-terms","action":"accept"}`},
		{"interrupt.handle", `{"class":"model-terms","action":"dismiss"}`},
		{"interrupt.handle", `{"id":"convStop","class":"network","action":"continue"}`},
		{"interrupt.handle", `{"class":"network","action":"continue"}`},
		{"cursor.dismiss", `{"kind":"model-terms"}`},
	} {
		if _, err := call(t, n, tc.action, tc.args); err == nil {
			t.Fatalf("%s %s went through", tc.action, tc.args)
		}
	}
	if ops := fb.opList(); len(ops) != 0 {
		t.Fatalf("ops %v", ops)
	}
}

func TestMoltenSetModelCurrentBlocked(t *testing.T) {
	home, spec := moltenHome(t)
	moltenSession(t, selectedRoot(home, spec), "convModel")
	n := moltenBridge(t, home, Options{})
	fb := dialCursor(t, n, 1, true)
	waitBridge(t, n, 1)
	c := n.br.list()[0]
	fb.send(BridgeState{Active: "convModel", InputReady: true, Focused: true, Glass: true, GlassReady: true})
	waitCards(t, c, "convModel")
	for _, args := range []string{`{"model_id":"gpt-5"}`, `{"id":"convModel","model_id":"gpt-5"}`, `{"model_id":"gpt-5","effort":"high"}`} {
		if _, err := call(t, n, "cursor.model.select", args); code(err) != protocol.CodeUnavailable {
			t.Fatalf("model select %s: %v", args, err)
		}
	}
	if ops := fb.opList(); len(ops) != 0 {
		t.Fatalf("ops %v", ops)
	}
	fb.send(BridgeState{Active: "plainModel", InputReady: true, Focused: true, Glass: true, GlassReady: true})
	waitCards(t, c, "plainModel")
	if _, err := call(t, n, "cursor.model.select", `{"model_id":"gpt-5"}`); err != nil {
		t.Fatal(err)
	}
	if opsWith(fb, "set_model") != 1 {
		t.Fatalf("ops %v", fb.opList())
	}
}

// The check in bridges.call is the last one: it holds for a caller that
// named nothing, and for an op it does not know.
func TestMoltenCallBackstop(t *testing.T) {
	home, spec := moltenHome(t)
	moltenSession(t, selectedRoot(home, spec), "convCall")
	n := moltenBridge(t, home, Options{}, func(c *config.Node) { c.Policy.NetworkResumeLimit = 0 })
	fb := dialCursor(t, n, 1, true)
	waitBridge(t, n, 1)
	c := n.br.list()[0]
	ctx := context.Background()
	bare := Card{ID: "kb", Text: stalledText, Buttons: []string{"Dismiss"}}
	fb.send(BridgeState{Active: "convCall", InputReady: true, Focused: true, Glass: true, GlassReady: true, Cards: []Card{bare}})
	waitCards(t, c, "convCall", "kb")
	for _, op := range []string{"send", "set_model", "click", "resume", "answer_question", "op_added_later"} {
		if _, err := n.br.call(ctx, c, op, map[string]any{"card_id": "kb", "text": "x"}, time.Second); !errors.Is(err, errMoltenExit) {
			t.Fatalf("%s to the Molten conversation in front: %v", op, err)
		}
	}
	if _, err := n.br.call(ctx, c, "set_model", map[string]string{"conversation": "convCall", "model_id": "m"}, time.Second); !errors.Is(err, errMoltenExit) {
		t.Fatalf("named: %v", err)
	}
	if ops := fb.opList(); len(ops) != 0 {
		t.Fatalf("ops %v", ops)
	}
	for _, op := range []string{"models", "follow", "inspect", "reload", "subagent_models"} {
		if _, err := n.br.call(ctx, c, op, nil, time.Second); err != nil {
			t.Fatalf("%s: %v", op, err)
		}
	}
	if _, err := n.br.call(ctx, c, "set_model", map[string]string{"conversation": "plainCall", "model_id": "m"}, time.Second); err != nil {
		t.Fatalf("another conversation named: %v", err)
	}

	// Nothing in front: refused where Molten sessions exist.
	fb.send(BridgeState{InputReady: true, Focused: true, Glass: true, GlassReady: true})
	waitCards(t, c, "")
	before := len(fb.opList())
	if _, err := n.br.call(ctx, c, "send", map[string]any{"text": "x"}, time.Second); !errors.Is(err, errMoltenExit) {
		t.Fatalf("unknown target: %v", err)
	}
	if got := len(fb.opList()); got != before {
		t.Fatalf("ops %v", fb.opList())
	}

	// No Molten session anywhere: the same op goes.
	bare2 := moltenBridge(t, t.TempDir(), Options{})
	fb2 := dialCursor(t, bare2, 1, true)
	waitBridge(t, bare2, 1)
	if _, err := bare2.br.call(ctx, bare2.br.list()[0], "send", map[string]any{"text": "x"}, time.Second); err != nil {
		t.Fatalf("no Molten sessions: %v", err)
	}
	if opsWith(fb2, "send") != 1 {
		t.Fatalf("ops %v", fb2.opList())
	}
}

func TestMoltenDispatchLeavesQueue(t *testing.T) {
	home, spec := moltenHome(t)
	moltenSession(t, selectedRoot(home, spec), "convQ")
	n := moltenBridge(t, home, Options{})
	fb := dialCursor(t, n, 1, true)
	waitBridge(t, n, 1)
	enqueueText(t, n, "convQ", "first")
	enqueueText(t, n, "convQ", "second")
	n.ar.mu.Lock()
	n.ar.tracks["convQ"] = &resumeTrack{steps: 3, acted: -1}
	n.ar.mu.Unlock()
	sub := n.Hub.Subscribe(16)
	defer sub.Close()
	sub.Watch("convQ", true)

	n.tryDispatch("convQ", "idle")

	if got := queueTexts(t, n, "convQ"); got != "first,second" {
		t.Fatalf("queue %q", got)
	}
	if _, ok := arTrack(n, "convQ"); !ok {
		t.Fatal("the auto-resume track was reset")
	}
	if n.ranRecently("convQ") {
		t.Fatal("the dispatch was marked")
	}
	n.mu.Lock()
	failure := n.dispatchFailures["convQ"]
	n.mu.Unlock()
	if failure != "" {
		t.Fatalf("dispatch failure recorded: %s", failure)
	}
	quiet := time.After(100 * time.Millisecond)
	for done := false; !done; {
		select {
		case ev := <-sub.Events():
			if ev.Type == protocol.EventConversation && ev.Conversation == "convQ" {
				t.Fatalf("event %s", ev.Data)
			}
		case <-quiet:
			done = true
		}
	}
	if ops := fb.opList(); len(ops) != 0 {
		t.Fatalf("ops %v", ops)
	}
}

func writeProductVersion(t *testing.T, cfg config.Node, version string) {
	t.Helper()
	app := launch.AppDir(launch.Resolve(cfg.Cursor.Executable))
	if err := os.MkdirAll(app, 0o700); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]string{"version": version})
	if err := os.WriteFile(filepath.Join(app, "product.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// unversionedNode is a node whose Cursor version comes from product.json.
func unversionedNode(t *testing.T, home string, now func() time.Time) (*Node, config.Node) {
	t.Helper()
	cfg := testConfig(t)
	n, err := New(cfg, Options{Version: "test", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Close)
	n.setMoltenHome(home)
	return n, cfg
}

func TestMoltenSpecReresolvedOnVersionChange(t *testing.T) {
	home, spec := moltenHome(t)
	moltenSession(t, selectedRoot(home, spec), "convVer")
	now, advance := moltenClock()
	n, cfg := unversionedNode(t, home, now)

	writeProductVersion(t, cfg, "3.32.24")
	if n.owned("convVer") || !n.moltenDeeplinkOK() {
		t.Fatal("a version without a Molten spec guarded a conversation")
	}
	writeProductVersion(t, cfg, moltenTestVersion)
	if n.owned("convVer") {
		t.Fatal("the version was read again inside the cache window")
	}
	advance(moltenCacheFor + time.Millisecond)
	if !n.owned("convVer") || n.moltenDeeplinkOK() {
		t.Fatal("the upgrade to a version with a Molten spec was not picked up")
	}
	writeProductVersion(t, cfg, "3.32.24")
	advance(moltenCacheFor + time.Millisecond)
	if n.owned("convVer") {
		t.Fatal("the downgrade was not picked up")
	}
}

func TestOwnedWhenVersionUnknown(t *testing.T) {
	home, spec := moltenHome(t)
	moltenSession(t, selectedRoot(home, spec), "convUnk")
	n, _ := unversionedNode(t, home, nil)
	if v := n.cursorVersionNow(); v != "" {
		t.Fatalf("version %q, want none", v)
	}
	if !n.owned("convUnk") {
		t.Fatal("an unread version turned the guard off")
	}
	if n.owned("plainUnk") {
		t.Fatal("a conversation with no session directory was owned")
	}
	enqueueText(t, n, "convUnk", "kept")
	if out := stopHook(t, n, "convUnk", "completed", "g1"); out != "{}" || queueTexts(t, n, "convUnk") != "kept" {
		t.Fatalf("stop reply %s queue %q", out, queueTexts(t, n, "convUnk"))
	}
	if n.moltenDeeplinkOK() {
		t.Fatal("deeplink allowed with Molten sessions and an unread version")
	}
	n.setMoltenSurface(molten.SurfaceGlass)
	if !n.moltenDeeplinkOK() {
		t.Fatal("deeplink refused on the built-in window")
	}

	empty, _ := unversionedNode(t, t.TempDir(), nil)
	if !empty.moltenDeeplinkOK() || empty.moltenPresent() {
		t.Fatal("no Molten session anywhere: the guard must stay out of the way")
	}
}

func TestMoltenClassicNewChatRefused(t *testing.T) {
	home, spec := moltenHome(t)
	moltenSession(t, selectedRoot(home, spec), "convNew")
	n := moltenBridge(t, home, Options{})
	n.setMoltenSurface(molten.SurfaceGlass)
	n.newChatDelay = 0
	fc := &fakeCursor{running: true, pid: 7}
	n.SetCursor(fc)
	classic := dialCursor(t, n, 1, false)
	waitBridge(t, n, 1)
	if _, err := call(t, n, "conversation.new", `{"prompt":"hello"}`); code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "Agents window") {
		t.Fatalf("classic window only: %v", err)
	}
	if _, err := n.br.call(context.Background(), n.br.list()[0], "new_chat", map[string]any{"text": "x"}, time.Second); !errors.Is(err, errMoltenExit) {
		t.Fatalf("new_chat to a classic window: %v", err)
	}
	if len(classic.opList()) != 0 || len(fc.urls) != 0 {
		t.Fatalf("ops %v urls %v", classic.opList(), fc.urls)
	}

	glass := dialCursor(t, n, 2, true)
	waitBridge(t, n, 2)
	waitFor(t, underLoad, func() bool { return n.br.glass() != nil })
	if _, err := call(t, n, "conversation.new", `{"prompt":"hello"}`); err != nil {
		t.Fatal(err)
	}
	if opsWith(glass, "new_chat", "hello") != 1 || len(classic.opList()) != 0 || len(fc.urls) != 0 {
		t.Fatalf("glass %v classic %v urls %v", glass.opList(), classic.opList(), fc.urls)
	}

	bare := moltenBridge(t, t.TempDir(), Options{})
	fb := dialCursor(t, bare, 1, false)
	waitBridge(t, bare, 1)
	if _, err := call(t, bare, "conversation.new", `{"prompt":"hello"}`); err != nil {
		t.Fatal(err)
	}
	if opsWith(fb, "new_chat", "hello") != 1 {
		t.Fatalf("no Molten: ops %v", fb.opList())
	}
}

// With Molten sessions on the computer, a pick without an id names the
// conversation the window last showed, so the script cannot fall back to
// whatever has focus by the time it runs.
func TestMoltenSetModelPinsFront(t *testing.T) {
	home, spec := moltenHome(t)
	moltenSession(t, selectedRoot(home, spec), "convElse")
	n := moltenBridge(t, home, Options{})
	fb := dialCursor(t, n, 1, true)
	waitBridge(t, n, 1)
	c := n.br.list()[0]
	fb.send(BridgeState{Active: "plainPin", InputReady: true, Focused: true, Glass: true, GlassReady: true})
	waitCards(t, c, "plainPin")
	if _, err := call(t, n, "cursor.model.select", `{"model_id":"gpt-5"}`); err != nil {
		t.Fatal(err)
	}
	if opsWith(fb, "set_model", `"conversation":"plainPin"`) != 1 {
		t.Fatalf("ops %v", fb.opList())
	}
	fb.send(BridgeState{InputReady: true, Focused: true, Glass: true, GlassReady: true})
	waitCards(t, c, "")
	if _, err := call(t, n, "cursor.model.select", `{"model_id":"gpt-5"}`); code(err) != protocol.CodeUnavailable {
		t.Fatalf("nothing in front: %v", err)
	}
	if opsWith(fb, "set_model") != 1 {
		t.Fatalf("ops %v", fb.opList())
	}

	bare := moltenBridge(t, t.TempDir(), Options{})
	fb2 := dialCursor(t, bare, 1, true)
	waitBridge(t, bare, 1)
	c2 := bare.br.list()[0]
	fb2.send(BridgeState{Active: "plainPin", InputReady: true, Focused: true, Glass: true, GlassReady: true})
	waitCards(t, c2, "plainPin")
	if _, err := call(t, bare, "cursor.model.select", `{"model_id":"gpt-5"}`); err != nil {
		t.Fatal(err)
	}
	if opsWith(fb2, "set_model", `"conversation":""`) != 1 {
		t.Fatalf("no Molten: ops %v", fb2.opList())
	}
}

// 继续 is not a user's send: the Glass way in stays closed to it.
func TestMoltenContinueUnsupportedInGlass(t *testing.T) {
	home, spec := moltenHome(t)
	moltenSession(t, selectedRoot(home, spec), "convBoth")
	n := moltenBridge(t, home, Options{})
	n.setMoltenSurface(molten.SurfaceGlass)
	n.SetHistory(&fakeHistory{list: []db.Conversation{{ID: "convBoth"}}})
	fb := dialCursor(t, n, 1, true)
	waitBridge(t, n, 1)
	waitFor(t, underLoad, func() bool { return n.br.glass() != nil })
	c := n.br.list()[0]
	fb.send(BridgeState{Active: "convBoth", InputReady: true, Focused: true, Glass: true, GlassReady: true})
	waitCards(t, c, "convBoth")
	for _, tc := range []struct{ action, args string }{
		{"agent.continue", `{"id":"convBoth"}`},
		{"agent.continue", `{}`},
		{"interrupt.handle", `{"id":"convBoth","class":"network","action":"continue"}`},
		{"interrupt.handle", `{"class":"network","action":"continue"}`},
	} {
		if _, err := call(t, n, tc.action, tc.args); code(err) != protocol.CodeUnsupported {
			t.Fatalf("%s %s: %v", tc.action, tc.args, err)
		}
	}
	if ops := fb.opList(); len(ops) != 0 {
		t.Fatalf("ops %v", ops)
	}
	if err := n.br.Send(context.Background(), "convBoth", continueText, "", ""); !errors.Is(err, errMoltenExit) {
		t.Fatalf("the node's own send: %v", err)
	}
	if _, err := call(t, n, "conversation.send", `{"id":"convBoth","text":"from-user"}`); err != nil {
		t.Fatal(err)
	}
	if opsWith(fb, "submit", "convBoth", "from-user") != 1 || len(fb.opList()) != 1 {
		t.Fatalf("ops %v", fb.opList())
	}
}

func TestMoltenObserveTurnLeavesHolds(t *testing.T) {
	home, spec := moltenHome(t)
	moltenSession(t, selectedRoot(home, spec), "convObs")
	n := newMoltenNode(t, home, Options{})
	for _, conv := range []string{"convObs", "plainObs"} {
		enqueueText(t, n, conv, "waiting")
		n.observeTurn(conv, true, "")
		n.observeTurn(conv, false, adapters.TurnStopped)
	}
	if n.held("convObs") {
		t.Fatal("a window's stopped report held a Molten queue")
	}
	if !n.held("plainObs") {
		t.Fatal("a window's stopped report did not hold a plain queue")
	}

	n.setStopHold("convObs", "test", "", n.now().Add(-time.Minute))
	n.observeTurn("convObs", true, "")
	n.observeTurn("convObs", false, adapters.TurnCompleted)
	if !n.held("convObs") {
		t.Fatal("a window's completed report let a Molten queue go")
	}
	n.mu.Lock()
	until := n.turns["convObs"].until
	n.mu.Unlock()
	if !until.IsZero() {
		t.Fatal("a Molten turn's end started the idle grace")
	}
	if queueTexts(t, n, "convObs") != "waiting" {
		t.Fatalf("queue %q", queueTexts(t, n, "convObs"))
	}
}

func skipChmodTests(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("directory mode checks need a non-root Unix user")
	}
}

func TestOwnedMissingSessionDir(t *testing.T) {
	home, spec := moltenHome(t)
	root := selectedRoot(home, spec)
	if err := os.MkdirAll(filepath.Join(root, spec.Root.Sessions), 0o700); err != nil {
		t.Fatal(err)
	}
	n := newMoltenNode(t, home, Options{})
	if n.owned("noSuchConv") {
		t.Fatal("missing session directory was owned")
	}
}

func TestOwnedBadRootModeBlocksBridge(t *testing.T) {
	skipChmodTests(t)
	home, spec := moltenHome(t)
	root := selectedRoot(home, spec)
	const id = "convOpenRoot"
	moltenSession(t, root, id)
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(root, 0o700) })
	n := moltenBridge(t, home, Options{})
	if !n.owned(id) {
		t.Fatal("owned with a loose root")
	}
	fb := dialCursor(t, n, 1, false)
	enqueueText(t, n, id, "stay")
	if n.br.pick(id) != nil {
		t.Fatal("pick")
	}
	if out := stopHook(t, n, id, "completed", "g1"); out != "{}" {
		t.Fatalf("stop reply %s", out)
	}
	n.tryDispatch(id, "idle")
	if ops := fb.opList(); len(ops) != 0 {
		t.Fatalf("ops %v", ops)
	}
}

func TestOwnedUnreadableSessionsDir(t *testing.T) {
	skipChmodTests(t)
	home, spec := moltenHome(t)
	root := selectedRoot(home, spec)
	sessDir := filepath.Join(root, spec.Root.Sessions)
	if err := os.MkdirAll(sessDir, 0o700); err != nil {
		t.Fatal(err)
	}
	const id = "convDark"
	if err := os.Mkdir(filepath.Join(sessDir, id), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sessDir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(sessDir, 0o700)
		_ = os.Chmod(root, 0o700)
	})
	n := moltenBridge(t, home, Options{})
	if !n.owned(id) || !n.owned("glassOnly") {
		t.Fatal("unsearchable sessions dir counts every id as Molten")
	}
	fb := dialCursor(t, n, 1, false)
	enqueueText(t, n, id, "stay")
	if out := stopHook(t, n, id, "completed", "g1"); out != "{}" {
		t.Fatalf("stop reply %s", out)
	}
	n.tryDispatch(id, "idle")
	if ops := fb.opList(); len(ops) != 0 {
		t.Fatalf("ops %v", ops)
	}
}

func TestOwnedSymlinkRootUnreadable(t *testing.T) {
	skipChmodTests(t)
	home, spec := moltenHome(t)
	root := selectedRoot(home, spec)
	// The target itself is mode 000. Its parent is too, so Stat of the
	// symlink fails with EACCES: stating an owned mode-000 directory
	// succeeds, and would not reach this branch.
	gate := filepath.Join(home, "dark-gate")
	target := filepath.Join(gate, "root")
	const id = "convLinkDark"
	if err := os.MkdirAll(filepath.Join(target, spec.Root.Sessions, id), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(root), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, root); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0o000); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(gate, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(gate, 0o700)
		_ = os.Chmod(target, 0o700)
	})
	n := moltenBridge(t, home, Options{})
	if !n.owned(id) {
		t.Fatal("symlink root to an unreadable directory was not owned")
	}
	fb := dialCursor(t, n, 1, false)
	enqueueText(t, n, id, "stay")
	if out := stopHook(t, n, id, "completed", "g1"); out != "{}" {
		t.Fatalf("stop reply %s", out)
	}
	n.tryDispatch(id, "idle")
	if ops := fb.opList(); len(ops) != 0 {
		t.Fatalf("ops %v", ops)
	}
}

func TestOwnedDanglingSymlinkRoot(t *testing.T) {
	skipChmodTests(t)
	home, _ := moltenHome(t)
	root := selectedRoot(home, moltenSpec(t))
	if err := os.MkdirAll(filepath.Dir(root), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(home, "missing-target"), root); err != nil {
		t.Fatal(err)
	}
	n := newMoltenNode(t, home, Options{})
	if n.owned("noSuchConv") {
		t.Fatal("dangling symlink root was owned")
	}
}
