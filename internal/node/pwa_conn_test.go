//go:build uicheck

package node

// The page's connection state (web/app/conn.js): the mark that morphs
// between online, connecting and offline, the strip under the header, what
// claims "now" at rest while the node is away, the page noticing a dead path
// by itself, drafts, and the cache keeping what was on screen. Every text is
// made up; only the in-process test node is talked to.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/relay"
)

// connShim runs before the page's own scripts and lets a test take the
// page's connection away without the node's help. window.__uiNet.block
// makes every new WebSocket fail at once (as a path that refuses does);
// .silent holds an open one without a word either way (nothing the page
// sends leaves, nothing that arrives is heard: a path that swallows
// everything); .drop, a function of a frame's text, holds back the frames it
// is true for. __uiSocket is the last real socket; .tried lists the action
// of every request the page tried to send, sent or not; .sockets counts the
// sockets it asked for.
const connShim = `(() => {
  const Native = window.WebSocket;
  const net = (window.__uiNet = { block: false, hang: false, silent: false, sockets: 0, tried: [] });
  try { net.block = sessionStorage.getItem("tether.uiblock") === "1"; } catch (e) {}
  const inbound = Object.getOwnPropertyDescriptor(Native.prototype, "onmessage");
  function Shim(...args) {
    net.sockets += 1;
    // block: the attempt fails at once; hang: it never opens and never fails (a path that swallows the
    // attempt). hang may be a part of the socket's address instead of true: then only those attempts hang.
    const hang = net.hang === true || (typeof net.hang === "string" && net.hang !== "" && String(args[0]).includes(net.hang));
    if (net.block || hang) {
      const dead = { readyState: 0, send() {}, close() {}, addEventListener() {}, removeEventListener() {} };
      if (!hang) setTimeout(() => {
        dead.readyState = 3;
        if (dead.onerror) dead.onerror(new Event("error"));
        if (dead.onclose) dead.onclose({ code: 1006, reason: "", wasClean: false });
      }, 30);
      return dead;
    }
    const ws = new Native(...args);
    window.__uiSocket = ws;
    const send = ws.send.bind(ws);
    ws.send = (data) => {
      try {
        const m = typeof data === "string" ? JSON.parse(data) : null;
        if (m && m.kind === "req") net.tried.push(m.action);
      } catch (e) {}
      if (!net.silent) send(data);
    };
    Object.defineProperty(ws, "onmessage", {
      configurable: true,
      get: () => inbound.get.call(ws),
      set: (fn) => inbound.set.call(ws, fn ? (e) => { if (!net.silent && !(net.drop && net.drop(e.data))) fn.call(ws, e); } : fn),
    });
    return ws;
  }
  Shim.prototype = Native.prototype;
  for (const k of ["CONNECTING", "OPEN", "CLOSING", "CLOSED"]) Shim[k] = Native[k];
  window.WebSocket = Shim;
})();`

// connPage is a paired page, loaded again with connShim, online and on the
// list.
func connPage(t *testing.T) *hostsPage {
	t.Helper()
	p := pairedHostsPage(t)
	p.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": connShim})
	p.call("Network.enable", nil)
	p.navigate(p.url + "?conn=1#/")
	p.until("online, with the shim", `!!window.__uiNet && `+connIs("online")+` && document.querySelectorAll("#conv-list a.conv").length === 3`, uiWait)
	return p
}

// connIs is a condition: the page shows the node on show in this state
// (<html data-conn>), and the header's mark says the same.
func connIs(state string) string {
	return `(document.documentElement.dataset.conn === ` + jsonString(state) + ` && document.querySelector("#status .conn-mark").dataset.state === ` + jsonString(state) + `)`
}

// net sets a switch of connShim.
func (p *hostsPage) net(name string, on bool) {
	p.t.Helper()
	p.eval(fmt.Sprintf(`(window.__uiNet.%s = %v, true)`, name, on))
}

// browserOffline tells the browser it has no network, or has one again
// (navigator.onLine and the offline / online events follow).
func (p *hostsPage) browserOffline(off bool) {
	p.t.Helper()
	p.call("Network.emulateNetworkConditions", map[string]any{"offline": off, "latency": 0, "downloadThroughput": -1, "uploadThroughput": -1})
}

// closeSocket ends the page's connection as a network would.
func (p *hostsPage) closeSocket() {
	p.t.Helper()
	p.eval(`(window.__uiSocket.close(), true)`)
}

// statusLine is the words of the header's status line.
func (p *hostsPage) statusLine() string {
	p.t.Helper()
	return p.text(statusJS)
}

// markShape is what the header's mark looks like: its computed properties,
// whether it and its parts are still the elements remembered in
// window.__mark, and how its turning stands.
type markShape struct {
	Same        bool    `json:"same"`
	State       string  `json:"state"`
	CoreScale   float64 `json:"coreScale"`
	CoreFill    string  `json:"coreFill"`
	RingOffset  float64 `json:"ringOffset"`
	RingStroke  string  `json:"ringStroke"`
	RingOpacity float64 `json:"ringOpacity"`
	RingScale   float64 `json:"ringScale"`
	Turn        string  `json:"turn"`     // play state of the turning animation, "" when there is none
	TurnSame    bool    `json:"turnSame"` // the turning animation is the one remembered in window.__turn
	TurnTime    float64 `json:"turnTime"` // its current time, ms
	Moving      int     `json:"moving"`   // transitions still running on the mark
	OK          string  `json:"ok"`       // the tokens, as the same properties compute them
	Ink2        string  `json:"ink2"`
	Warn        string  `json:"warn"`
	Text        string  `json:"text"`
	TextColor   string  `json:"textColor"` // of the words
	WarnColor   string  `json:"warnColor"`
	Ink2Color   string  `json:"ink2Color"`
	StatusState string  `json:"statusState"`
}

const markShapeJS = `((m) => {
  const core = m.querySelector(".conn-core"), ring = m.querySelector(".conn-ring"), turn = m.querySelector(".conn-turn");
  const cs = getComputedStyle(core), rs = getComputedStyle(ring);
  const scale = (t) => (t === "none" ? 1 : new DOMMatrixReadOnly(t).a);
  const token = (name, prop) => {
    const probe = document.createElementNS("http://www.w3.org/2000/svg", "circle");
    m.append(probe);
    probe.style.setProperty(prop, "var(" + name + ")");
    const v = getComputedStyle(probe)[prop];
    probe.remove();
    return v;
  };
  const anim = turn.getAnimations()[0];
  const why = document.querySelector("#status .status-why");
  return {
    same: m === window.__mark && core === window.__markCore && ring === window.__markRing && turn === window.__markTurn,
    state: m.dataset.state,
    coreScale: scale(cs.transform), coreFill: cs.fill,
    ringOffset: parseFloat(rs.strokeDashoffset), ringStroke: rs.stroke, ringOpacity: parseFloat(rs.opacity), ringScale: scale(rs.transform),
    turn: anim ? anim.playState : "", turnSame: !!anim && anim === window.__turn, turnTime: anim ? Number(anim.currentTime) : 0,
    moving: m.getAnimations({ subtree: true }).filter((a) => a instanceof CSSTransition).length,
    ok: token("--color-ok", "fill"), ink2: token("--color-ink-2", "fill"), warn: token("--color-warn", "fill"),
    text: document.getElementById("status").textContent,
    textColor: why ? getComputedStyle(why).color : "", warnColor: token("--color-warn", "color"), ink2Color: token("--color-ink-2", "color"),
    statusState: document.getElementById("status").dataset.state,
  };
})(document.querySelector("#status .conn-mark"))`

// markChangeMsJS is the longest duration or delay, in ms, that the style now
// in force gives a change of the header's mark (the transitions of its core
// and of its ring).
const markChangeMsJS = `((m) => {
  const ms = (list) => list.split(",").map((v) => v.trim()).map((v) => (v.endsWith("ms") ? parseFloat(v) : parseFloat(v) * 1000));
  let longest = 0;
  for (const part of [m.querySelector(".conn-core"), m.querySelector(".conn-ring")]) {
    const cs = getComputedStyle(part);
    for (const v of [...ms(cs.transitionDuration), ...ms(cs.transitionDelay)]) longest = Math.max(longest, v);
  }
  return longest;
})(document.querySelector("#status .conn-mark"))`

// rememberMark keeps the header's mark and its parts in window, to tell
// later that they were not replaced.
func (p *hostsPage) rememberMark() {
	p.t.Helper()
	p.eval(`((m) => { window.__mark = m; window.__markCore = m.querySelector(".conn-core"); window.__markRing = m.querySelector(".conn-ring"); window.__markTurn = m.querySelector(".conn-turn"); window.__turn = window.__markTurn.getAnimations()[0]; return true; })(document.querySelector("#status .conn-mark"))`)
}

// settledMark waits for the mark to reach state and for its transitions to
// end, then reads it.
func (p *hostsPage) settledMark(step, state string, limit time.Duration) markShape {
	p.t.Helper()
	p.until(step+": "+state, connIs(state), limit)
	p.until(step+": the mark came to rest", `document.querySelector("#status .conn-mark").getAnimations({ subtree: true }).filter((a) => a instanceof CSSTransition).length === 0`, uiWait)
	var s markShape
	p.evalInto(markShapeJS, &s)
	return s
}

func near(a, b float64) bool { return math.Abs(a-b) < 0.02 }

// wantShape checks a settled mark against the shape of its state: the same
// element as before, and the properties the three states share at the values
// of this one.
func wantShape(t *testing.T, step string, s markShape) {
	t.Helper()
	if !s.Same {
		t.Errorf("%s: the mark or one of its parts was replaced", step)
	}
	if s.Moving != 0 {
		t.Errorf("%s: %d transitions still run", step, s.Moving)
	}
	switch s.State {
	case "online":
		// a filled dot in the ok colour; the ring let go (the ripple's end): invisible, wide, whole
		if !near(s.CoreScale, 1) || s.CoreFill != s.OK || !near(s.RingOpacity, 0) || !near(s.RingScale, 1.75) || !near(s.RingOffset, 0) || s.RingStroke != s.OK {
			t.Errorf("%s: online shape %+v", step, s)
		}
		if s.StatusState != "online" || s.TextColor != s.Ink2Color {
			t.Errorf("%s: online status line: data-state %q, colour %s (muted ink is %s)", step, s.StatusState, s.TextColor, s.Ink2Color)
		}
	case "connecting":
		// a small core and a three-quarter arc in the muted ink, turning
		if !near(s.CoreScale, 0.42) || s.CoreFill != s.Ink2 || !near(s.RingOpacity, 1) || !near(s.RingScale, 1) || !near(s.RingOffset, 6.68) || s.RingStroke != s.Ink2 {
			t.Errorf("%s: connecting shape %+v", step, s)
		}
		if s.StatusState != "" || s.TextColor != s.Ink2Color {
			t.Errorf("%s: connecting status line: data-state %q, colour %s (muted ink is %s)", step, s.StatusState, s.TextColor, s.Ink2Color)
		}
	case "offline":
		// a hollow ring in the warn colour, no core
		if !near(s.CoreScale, 0) || !near(s.RingOpacity, 1) || !near(s.RingScale, 1) || !near(s.RingOffset, 0) || s.RingStroke != s.Warn {
			t.Errorf("%s: offline shape %+v", step, s)
		}
		if s.StatusState != "offline" || s.TextColor != s.WarnColor {
			t.Errorf("%s: offline status line: data-state %q, colour %s (warn is %s)", step, s.StatusState, s.TextColor, s.WarnColor)
		}
	default:
		t.Errorf("%s: the mark is in state %q", step, s.State)
	}
}

// TestPWAConnMarkMorphs: the header's mark is one element with three shapes.
// Each of the six changes between online, connecting and offline ends in the
// right shape with the element and its parts still the same nodes; the
// turning is paused and resumed, never started again; a change that
// interrupts another starts from where that one stood; and with reduced
// motion nothing turns, the shapes still differ, and a change is at once.
func TestPWAConnMarkMorphs(t *testing.T) {
	p := connPage(t)
	p.viewport(375, 667)
	p.rememberMark()
	s := p.settledMark("start", "online", uiWait)
	wantShape(t, "start", s)
	if s.Text != "已连接" {
		t.Fatalf("start: the status line says %q", s.Text)
	}
	if s.Turn != "paused" {
		t.Errorf("start: the turning is %q while online, want paused (it is there, at rest)", s.Turn)
	}

	// 1. online -> connecting: the connection ends; the page says it reconnects, and the arc turns
	p.net("block", true)
	p.closeSocket()
	s = p.settledMark("1 online to connecting", "connecting", uiWait)
	wantShape(t, "1 online to connecting", s)
	if s.Text != "重连中" || s.Turn != "running" || !s.TurnSame {
		t.Errorf("1: text %q, turning %q (the same animation: %v)", s.Text, s.Turn, s.TurnSame)
	}

	// 2. connecting -> offline: the attempts keep failing; after the third, and 8 s, the page says so
	s = p.settledMark("2 connecting to offline", "offline", 20*time.Second)
	wantShape(t, "2 connecting to offline", s)
	p.until("2: the turning rests once the ring has closed", `document.querySelector("#status .conn-turn").getAnimations()[0].playState === "paused"`, uiWait)
	p.evalInto(markShapeJS, &s)
	restedAt := s.TurnTime
	if !s.TurnSame || restedAt <= 0 {
		t.Errorf("2: the turning was started again or never ran (same %v, at %.0f ms)", s.TurnSame, restedAt)
	}
	p.until("2: the offline line", `/^连不上电脑 · 内容截至 \d\d:\d\d重试$/.test(`+statusJS+`)`, uiWait)

	// 3. offline -> connecting: 重试 tries again at once
	p.click("3: 重试", "#status .status-retry", "")
	s = p.settledMark("3 offline to connecting", "connecting", uiWait)
	wantShape(t, "3 offline to connecting", s)
	if s.Text != "重连中" || s.Turn != "running" || !s.TurnSame || s.TurnTime < restedAt {
		t.Errorf("3: text %q, turning %q, the same animation %v, at %.0f ms after resting at %.0f: it must go on from where it stopped", s.Text, s.Turn, s.TurnSame, s.TurnTime, restedAt)
	}

	// 4. connecting -> online: the path is back
	p.net("block", false)
	s = p.settledMark("4 connecting to online", "online", uiWait)
	wantShape(t, "4 connecting to online", s)
	if s.Text != "已连接" || !s.TurnSame {
		t.Errorf("4: text %q, the same turning animation %v", s.Text, s.TurnSame)
	}

	// 5. online -> offline: the browser says the network is gone, and the link has nothing to say against it
	var sockets int
	p.evalInto(`window.__uiNet.sockets`, &sockets)
	p.net("silent", true)
	p.browserOffline(true)
	s = p.settledMark("5 online to offline", "offline", uiWait)
	wantShape(t, "5 online to offline", s)
	p.until("5: the offline line", `/^离线 · 内容截至 \d\d:\d\d重试$/.test(`+statusJS+`)`, uiWait)

	// 6. offline -> online: the network is back and the link still stands
	p.net("silent", false)
	p.browserOffline(false)
	s = p.settledMark("6 offline to online", "online", uiWait)
	wantShape(t, "6 offline to online", s)
	// the question the page asked its link when the network went was swallowed: a link that does not answer
	// is given up and made again, and the page is online once more
	p.until("the link that did not answer was replaced", fmt.Sprintf(`window.__uiNet.sockets > %d && `, sockets)+connIs("online"), 20*time.Second)

	// A change that interrupts another starts from where that one stands. A copy of the mark (the same
	// rules apply to it) is taken half-way from online to connecting, then sent on to offline: the ring's
	// arc and the core's scale go on from their half-way values (the ring's opacity is on its way to the
	// same end in both, and simply goes on).
	var mid struct {
		Opacity, Arc, Scale, FromArc, FromScale float64
		Props                                   []string
	}
	p.evalInto(`(async () => {
  const frame = () => new Promise((r) => requestAnimationFrame(() => r()));
  const m = document.querySelector("#status .conn-mark").cloneNode(true);
  m.dataset.state = "online";
  delete m.dataset.turn;
  document.body.append(m);
  await frame();
  await frame();
  m.dataset.state = "connecting";
  await frame();
  const ring = m.querySelector(".conn-ring"), core = m.querySelector(".conn-core");
  const running = () => m.getAnimations({ subtree: true }).filter((a) => a instanceof CSSTransition);
  const props = running().map((a) => a.transitionProperty).sort();
  for (const a of running()) { a.pause(); a.currentTime = a.effect.getComputedTiming().duration * 0.12; } // the page's ease-out is steep: an eighth of the time is about half of the way
  await frame();
  const scale = (t) => (t === "none" ? 1 : new DOMMatrixReadOnly(t).a);
  const opacity = parseFloat(getComputedStyle(ring).opacity), arc = parseFloat(getComputedStyle(ring).strokeDashoffset), coreScale = scale(getComputedStyle(core).transform);
  m.dataset.state = "offline";
  await frame();
  const first = (el, prop, key) => { const a = running().find((x) => x.effect.target === el && x.transitionProperty === prop); return a ? a.effect.getKeyframes()[0][key] : null; };
  const out = { opacity, arc, scale: coreScale, fromArc: parseFloat(first(ring, "stroke-dashoffset", "strokeDashoffset")), fromScale: scale(String(first(core, "transform", "transform"))), props };
  m.remove();
  return out;
})()`, &mid)
	if !(mid.Opacity > 0.05 && mid.Opacity < 0.95) || !(mid.Arc > 0.3 && mid.Arc < 6.4) || !(mid.Scale > 0.45 && mid.Scale < 0.98) {
		t.Errorf("interrupted: half-way the ring's opacity is %.2f, its arc offset %.2f and the core's scale %.2f; they are not on their way", mid.Opacity, mid.Arc, mid.Scale)
	}
	if !near(mid.FromArc, mid.Arc) || !near(mid.FromScale, mid.Scale) {
		t.Errorf("interrupted: the next change starts at arc offset %.2f and scale %.2f, the last one stood at %.2f and %.2f", mid.FromArc, mid.FromScale, mid.Arc, mid.Scale)
	}
	if got := fmt.Sprint(mid.Props); got != "[fill opacity stroke stroke-dashoffset transform transform]" {
		t.Errorf("the change from online to connecting moves %s; want the core's fill and scale, and the ring's opacity, stroke, arc and scale", got)
	}

	// Reduced motion: nothing turns, the three shapes still differ, and a change is at once. "At once" is
	// what the style says: a change of the mark lasts no time worth the name, where with full motion it
	// lasts long enough to see. How many frames a browser then takes to start and end such a change is
	// its own business (it starts the mark's changes together, and a busy one takes more than two frames
	// over it), so the shape is read once the change is over, not after a count of frames.
	p.settledMark("before reduced motion", "online", uiWait)
	var fullMs, reducedMs float64
	p.evalInto(markChangeMsJS, &fullMs)
	p.eval(`(document.documentElement.dataset.motion = "reduce", true)`)
	p.evalInto(markChangeMsJS, &reducedMs)
	if !(fullMs > 50) || reducedMs > 1 {
		t.Errorf("reduced: a change of the mark lasts %.2f ms with full motion and %.2f ms with reduced motion; want one to see, and one that is none", fullMs, reducedMs)
	}
	atOnce := func(step, state string) markShape {
		t.Helper()
		s := p.settledMark(step, state, uiWait)
		wantShape(t, step, s)
		if s.Turn != "" {
			t.Errorf("%s: something turns under reduced motion (%s)", step, s.Turn)
		}
		return s
	}
	atOnce("reduced: online", "online")
	p.net("block", true)
	p.closeSocket()
	atOnce("reduced: connecting", "connecting")
	p.browserOffline(true)
	atOnce("reduced: offline", "offline")
	p.net("block", false)
	p.browserOffline(false)
	atOnce("reduced: online again", "online")
	p.eval(`(document.documentElement.dataset.motion = "full", true)`)
	p.clean("the mark morphs")
}

// connQueue stands in for the node's queue of the open Cursor conversation:
// queue.list answers its items, and a send is answered as queued.
type connQueue struct {
	mu    sync.Mutex
	items []map[string]any
	sends []string
}

func (q *connQueue) install(n *Node) {
	n.Handle("queue.list", func(context.Context, Caller, json.RawMessage) (any, error) {
		q.mu.Lock()
		defer q.mu.Unlock()
		return append([]map[string]any{}, q.items...), nil
	})
	n.Handle("conversation.send", func(_ context.Context, _ Caller, raw json.RawMessage) (any, error) {
		var a struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, err
		}
		q.mu.Lock()
		defer q.mu.Unlock()
		q.sends = append(q.sends, a.Text)
		q.items = append(q.items, map[string]any{"item_id": fmt.Sprintf("q%d", len(q.items)+1), "preview": a.Text, "model": ""})
		return map[string]any{"queued": true, "position": len(q.items)}, nil
	})
}

func (q *connQueue) sent() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]string(nil), q.sends...)
}

// restJS is how what claims "now" stands in the open conversation: the live
// line, the queue box and the screen reader's word for the turn; and the
// controls that act on the node.
const restJS = `(() => {
  const live = document.getElementById("live"), queue = document.getElementById("queue"), gen = document.getElementById("gen-bar");
  const verb = live.querySelector(".activity-verb");
  const send = document.querySelector(".composer .send-button"), cancel = document.querySelector("#queue .btn");
  const op = (e) => parseFloat(getComputedStyle(e).opacity);
  return {
    liveShown: !live.hidden, liveMarked: live.hasAttribute("data-live"), liveOpacity: op(live),
    verbAnimation: verb ? getComputedStyle(verb).animationName : "", verbMoving: verb ? verb.getAnimations().length : 0, verbFill: verb ? getComputedStyle(verb).webkitTextFillColor : "", verbColor: verb ? getComputedStyle(verb).color : "",
    queueShown: !queue.hidden, queueMarked: queue.hasAttribute("data-live"), queueOpacity: op(queue),
    genLive: gen.getAttribute("aria-live") || "", genRested: gen.hasAttribute("data-conn-rest"),
    sendWaits: send.hasAttribute("data-conn-wait"), sendDisabled: send.getAttribute("aria-disabled") || "", sendSurface: getComputedStyle(send, "::before").backgroundColor,
    cancelWaits: !!cancel && cancel.hasAttribute("data-conn-wait"), cancelDisabled: cancel ? cancel.getAttribute("aria-disabled") || "" : "",
  };
})()`

type restState struct {
	LiveShown      bool    `json:"liveShown"`
	LiveMarked     bool    `json:"liveMarked"`
	LiveOpacity    float64 `json:"liveOpacity"`
	VerbAnimation  string  `json:"verbAnimation"`
	VerbMoving     int     `json:"verbMoving"`
	VerbFill       string  `json:"verbFill"`
	VerbColor      string  `json:"verbColor"`
	QueueShown     bool    `json:"queueShown"`
	QueueMarked    bool    `json:"queueMarked"`
	QueueOpacity   float64 `json:"queueOpacity"`
	GenLive        string  `json:"genLive"`
	GenRested      bool    `json:"genRested"`
	SendWaits      bool    `json:"sendWaits"`
	SendDisabled   string  `json:"sendDisabled"`
	SendSurface    string  `json:"sendSurface"`
	CancelWaits    bool    `json:"cancelWaits"`
	CancelDisabled string  `json:"cancelDisabled"`
}

// stripJS is how the strip under the header stands.
const stripJS = `((s) => {
  const run = s.querySelector(".conn-strip-run"), cs = getComputedStyle(s), bar = s.parentElement.getBoundingClientRect(), r = s.getBoundingClientRect();
  const anim = run.getAnimations().find((a) => a instanceof CSSAnimation);
  return { state: s.dataset.state, opacity: parseFloat(cs.opacity), background: cs.backgroundColor, runOpacity: parseFloat(getComputedStyle(run).opacity), sweep: anim ? anim.playState : "",
    shimmer: document.getElementById("status").hasAttribute("data-shimmer"), height: r.height, below: r.bottom - bar.bottom, width: r.width - bar.width,
    viewTop: document.getElementById("view").getBoundingClientRect().top, barHeight: bar.height };
})(document.getElementById("conn-strip"))`

type stripState struct {
	State      string  `json:"state"`
	Opacity    float64 `json:"opacity"`
	Background string  `json:"background"`
	RunOpacity float64 `json:"runOpacity"`
	Sweep      string  `json:"sweep"`
	Shimmer    bool    `json:"shimmer"`
	Height     float64 `json:"height"`
	Below      float64 `json:"below"`
	Width      float64 `json:"width"`
	ViewTop    float64 `json:"viewTop"`
	BarHeight  float64 `json:"barHeight"`
}

// atRest waits until no transition runs anywhere on the page.
func (p *hostsPage) atRest(step string) {
	p.t.Helper()
	p.until(step+": transitions over", `document.getAnimations().filter((a) => a instanceof CSSTransition).length === 0`, uiWait)
}

// TestPWAConnStripAndStale: a drop with a conversation on screen. The strip
// under the header sweeps once the page has been reconnecting for a moment,
// stands still when the page gives up, and fills once and goes when the node
// is back, without moving the page. What claims "now" (the live line, the
// queue, the screen reader's word for the turn) is at rest meanwhile and
// comes back; sending and the queue's controls say one calm line and send
// nothing, and what was typed stays. Back online the queue is read again; a
// turn that ended during the gap leaves no live line, however the node
// replays what came before it, until an event of now shows one; a turn that
// still runs after a gap is shown again by the read.
func TestPWAConnStripAndStale(t *testing.T) {
	p := connPage(t)
	q := &connQueue{items: []map[string]any{{"item_id": "q1", "preview": "synthetic queued message one", "model": ""}}}
	q.install(p.n)
	p.viewport(375, 667)
	p.open("#/c/" + uiConv)
	p.until("the thread was read", `document.getElementById("thread").dataset.loaded === "true" && document.querySelectorAll("#queue li").length === 1`, uiWait)
	hooked := time.Now()
	hook(t, p.n, "afterAgentThought", `{"conversation_id":"c-alpha","generation_id":"g1","text":"synthetic thought before the gap"}`)
	p.until("the live line and the queue are live", `((l, q) => !l.hidden && l.hasAttribute("data-live") && !q.hidden && q.hasAttribute("data-live"))(document.getElementById("live"), document.getElementById("queue"))`, uiWait)
	p.fill("something typed", "#msg", "synthetic unsent words")
	p.atRest("online")
	var before stripState
	p.evalInto(stripJS, &before)
	var r restState
	p.evalInto(restJS, &r)
	if before.State != "idle" || before.Opacity != 0 || before.Shimmer {
		t.Fatalf("online: the strip shows: %+v", before)
	}
	if r.LiveOpacity != 1 || r.QueueOpacity != 1 || r.VerbAnimation != "activity-shimmer" || r.VerbMoving == 0 || r.SendWaits || r.SendDisabled != "" || r.GenLive != "" {
		t.Fatalf("online: something rests already: %+v", r)
	}
	onlineSurface := r.SendSurface
	tried := func() int {
		var n int
		p.evalInto(`window.__uiNet.tried.length`, &n)
		return n
	}

	// the drop: connecting at once, the strip only once it lasted a moment
	p.net("block", true)
	p.closeSocket()
	p.until("reconnecting", connIs("connecting"), uiWait)
	p.until("the strip sweeps and the words shimmer", `((s) => s.dataset.state === "connecting" && document.getElementById("status").hasAttribute("data-shimmer"))(document.getElementById("conn-strip"))`, 2*time.Second)
	p.atRest("connecting")
	var s stripState
	p.evalInto(stripJS, &s)
	if s.Opacity != 1 || s.RunOpacity != 1 || s.Sweep != "running" || !s.Shimmer {
		t.Errorf("connecting: the strip %+v", s)
	}
	// it lies on the header's bottom edge, as wide as the header, and moves nothing
	if s.Height != 2 || math.Abs(s.Below) > 1.01 || s.Width != 0 || s.ViewTop != before.ViewTop || s.BarHeight != before.BarHeight || s.BarHeight > 60 {
		t.Errorf("connecting: the strip moved the page or is off the header's edge: %+v (before %+v)", s, before)
	}
	if got := p.statusLine(); got != "重连中" {
		t.Errorf("connecting: the status line says %q", got)
	}
	// what claims "now" is at rest: dimmed, nothing moving, not announced as live; nothing was taken away
	p.evalInto(restJS, &r)
	if !r.LiveShown || !r.LiveMarked || !near(r.LiveOpacity, 0.5) || r.VerbAnimation != "none" || r.VerbMoving != 0 || r.VerbFill != r.VerbColor {
		t.Errorf("connecting: the live line is not at rest: %+v", r)
	}
	if !r.QueueShown || !r.QueueMarked || !near(r.QueueOpacity, 0.5) {
		t.Errorf("connecting: the queue is not at rest: %+v", r)
	}
	if r.GenLive != "off" || !r.GenRested {
		t.Errorf("connecting: a screen reader is still told the turn is live: aria-live %q (rested %v)", r.GenLive, r.GenRested)
	}
	// the controls that act on the node look unavailable
	if !r.SendWaits || r.SendDisabled != "true" || r.SendSurface == onlineSurface || !r.CancelWaits || r.CancelDisabled != "true" {
		t.Errorf("connecting: send or the queue's controls do not show they are unavailable: %+v (send's surface online %s)", r, onlineSurface)
	}

	// sending while not connected: one calm line, nothing sent, the words stay
	calm := `((t) => !t.hidden && t.textContent === "还没连上，连上后再发" && t.dataset.kind !== "error")(document.getElementById("toast"))`
	n := tried()
	p.click("send while reconnecting", ".composer .send-button", "")
	p.until("one calm line", calm, uiWait)
	p.eval(`(document.getElementById("toast").hidden = true, true)`)
	p.click("a queue control while reconnecting", "#queue .btn", "")
	p.until("the same calm line", calm, uiWait)
	var typed, sendState string
	p.evalInto(`document.getElementById("msg").value`, &typed)
	p.evalInto(`document.querySelector(".composer .send-button").dataset.state || ""`, &sendState)
	if typed != "synthetic unsent words" || sendState != "" || tried() != n || len(q.sent()) != 0 {
		t.Errorf("a send while not connected: the box holds %q, the button's state is %q, %d requests were tried, the node saw %q", typed, sendState, tried()-n, q.sent())
	}

	// the page gives up: the strip stands still, the line says why, since when, and offers 重试
	p.until("offline", connIs("offline"), 20*time.Second)
	p.atRest("offline")
	p.evalInto(stripJS, &s)
	if s.State != "offline" || s.Opacity != 1 || s.RunOpacity != 0 || s.Sweep != "paused" || s.Shimmer || s.Background == before.Background {
		t.Errorf("offline: the strip %+v (its ground online was %s)", s, before.Background)
	}
	if s.ViewTop != before.ViewTop || s.BarHeight != before.BarHeight {
		t.Errorf("offline: the page moved: %+v (before %+v)", s, before)
	}
	p.until("offline: the line", `/^连不上电脑 · 内容截至 \d\d:\d\d重试$/.test(`+statusJS+`) && !document.querySelector("#status .status-retry").hidden`, uiWait)
	p.until("offline: one header row", `(() => { const a = document.querySelector(".brand").getBoundingClientRect(), b = document.getElementById("status").getBoundingClientRect(); return b.left - a.right >= 8 && Math.abs((a.top + a.bottom - b.top - b.bottom) / 2) < 2 && document.querySelector(".bar").getBoundingClientRect().height <= 60; })()`, uiWait)
	for _, width := range []int{320, 375} {
		p.viewport(width, 667)
		for _, issue := range p.layout(width) {
			t.Errorf("offline at %d px: %s", width, issue)
		}
	}
	p.viewport(375, 667)
	p.evalInto(restJS, &r)
	if !near(r.LiveOpacity, 0.5) || !near(r.QueueOpacity, 0.5) || !r.SendWaits {
		t.Errorf("offline: what claims now came back before the node did: %+v", r)
	}

	// The turn ends while the page is away, and the gap outlasts what counts as "now" (15 s): the live line left
	// from before it must not come back, neither from the read nor from the node's replay of the thought. The
	// queue changed meanwhile.
	hook(t, p.n, "stop", `{"conversation_id":"c-alpha","generation_id":"g1","status":"completed","loop_count":0}`)
	q.mu.Lock()
	q.items = []map[string]any{{"item_id": "q1", "preview": "synthetic queued message one", "model": ""}, {"item_id": "q2", "preview": "synthetic message queued during the gap", "model": ""}}
	q.mu.Unlock()
	if wait := 17*time.Second - time.Since(hooked); wait > 0 {
		time.Sleep(wait)
	}

	// back: 重试 finds the path again; the strip fills once and goes
	p.net("block", false)
	p.click("重试", "#status .status-retry", "")
	p.until("the strip fills", `document.getElementById("conn-strip").dataset.state === "done"`, uiWait)
	p.until("online again", connIs("online")+` && document.getElementById("conn-strip").dataset.state === "idle"`, uiWait)
	p.atRest("online again")
	p.evalInto(stripJS, &s)
	if s.Opacity != 0 || s.Shimmer || s.ViewTop != before.ViewTop {
		t.Errorf("online again: the strip %+v", s)
	}
	// the queue was read again, and the live line of before the gap is gone
	p.until("the queue is the node's again", `document.querySelectorAll("#queue li").length === 2 && document.getElementById("queue").textContent.includes("queued during the gap")`, uiWait)
	p.evalInto(restJS, &r)
	if r.LiveShown || !near(r.QueueOpacity, 1) || r.SendWaits || r.SendDisabled != "" || r.CancelWaits || r.CancelDisabled != "" || r.SendSurface != onlineSurface {
		t.Errorf("online again: %+v", r)
	}
	time.Sleep(700 * time.Millisecond) // what the node replays on subscribing has come by now
	p.evalInto(restJS, &r)
	if r.LiveShown {
		t.Error("online again: the node's replay of the thought from before the gap put the live line back")
	}
	// an event of now shows it again, live
	hook(t, p.n, "afterAgentThought", `{"conversation_id":"c-alpha","generation_id":"g1","text":"synthetic thought after the gap"}`)
	p.until("a new event shows the live line", `((l) => !l.hidden && l.hasAttribute("data-live") && getComputedStyle(l).opacity === "1")(document.getElementById("live"))`, uiWait)
	p.evalInto(restJS, &r)
	if r.VerbAnimation != "activity-shimmer" || r.GenLive != "" || r.GenRested {
		t.Errorf("online again: the live line is not live: %+v", r)
	}

	// The converse: that turn still runs after the next gap, and the read shows it again. Coming back the page
	// takes down a live line of before (prime), and the node's events of the conversation are held back from
	// it meanwhile, so nothing but the read can put the line back.
	p.eval(`(window.__uiNet.drop = (data) => typeof data === "string" && data.includes('"event":"conversation.event"'), true)`)
	p.net("block", true)
	p.closeSocket()
	p.until("the converse: reconnecting", connIs("connecting"), uiWait)
	readsBefore := p.text(`String(window.__uiNet.tried.filter((a) => a === "conversation.read").length)`)
	p.net("block", false)
	p.until("the converse: online", connIs("online"), 3*uiWait)
	p.until("the converse: read again", `window.__uiNet.tried.filter((a) => a === "conversation.read").length > `+readsBefore, uiWait)
	p.until("the converse: the read shows the turn", liveSays("正在规划下一步", "")+` && getComputedStyle(document.getElementById("live")).opacity === "1"`, uiWait)
	p.eval(`(delete window.__uiNet.drop, true)`)

	// and the words that waited are sent now
	p.click("send", ".composer .send-button", "")
	p.until("sent", `document.getElementById("msg").value === ""`, uiWait)
	if got := q.sent(); len(got) != 1 || got[0] != "synthetic unsent words" {
		t.Errorf("after reconnecting the node got %q", got)
	}

	// reduced motion: the strip does not sweep (a still line stands for it) and the words do not shimmer
	p.eval(`(document.documentElement.dataset.motion = "reduce", true)`)
	p.net("block", true)
	p.closeSocket()
	p.until("reduced: the strip", `document.getElementById("conn-strip").dataset.state === "connecting"`, 2*time.Second)
	// the strip's own change (it appears, and takes its ground) lasts no time under reduced motion, but a
	// busy browser may need more than two frames to start and end it: read it once that is over
	p.until("reduced: the strip's change is over", `document.getElementById("conn-strip").getAnimations().filter((a) => a instanceof CSSTransition).length === 0`, uiWait)
	var still struct {
		Moving     int
		Ground     string
		Clear      string
		RunOpacity float64
		Fill       string
		Color      string
	}
	p.evalInto(`new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(() => r(((s, why) => ({ moving: [...s.querySelectorAll("*"), why].reduce((n, e) => n + e.getAnimations().length, 0), ground: getComputedStyle(s).backgroundColor, clear: "rgba(0, 0, 0, 0)", runOpacity: parseFloat(getComputedStyle(s.querySelector(".conn-strip-run")).opacity), fill: getComputedStyle(why).webkitTextFillColor, color: getComputedStyle(why).color }))(document.getElementById("conn-strip"), document.querySelector("#status .status-why"))))))`, &still)
	if still.Moving != 0 || still.Ground == still.Clear || still.RunOpacity != 0 || still.Fill != still.Color {
		t.Errorf("reduced motion: the strip or the words move: %+v", still)
	}
	p.net("block", false)
	p.until("reduced: online again", connIs("online")+` && document.getElementById("conn-strip").dataset.state === "idle"`, 2*uiWait)
	p.eval(`(document.documentElement.dataset.motion = "full", true)`)
	p.clean("strip and stale marks")
}

// heardAFrame makes the node answer something, so that the page has heard
// from it just now: the list's own refresh.
func (p *hostsPage) heardAFrame(step string) {
	p.t.Helper()
	p.eval(`(delete document.querySelector(".refresh-list").dataset.state, true)`)
	p.click(step+": refresh", "#view .list-head > .btn[aria-label='刷新']", "")
	p.until(step+": the node answered", `document.querySelector(".refresh-list").dataset.state === "success"`, uiWait)
}

// TestPWAConnNoticesByItself: nothing here closes the page's socket for it.
// Coming back to the front, the page being shown again and the network
// coming back each try a link that is not online at once, whatever its
// backoff has grown to. A page hidden for more than 20 s asks its link at
// once when it is seen again, and gives it up after 2.5 s without an answer:
// the new connection is then begun at once, with no backoff. And a path that
// goes silent (the socket stays open, nothing answers) while the page is in
// front is noticed by the page's own question within the probe window (25 s
// of silence, 8 s for an answer): the link is given up as a closed socket
// would be (what was in flight is rejected) and made again.
func TestPWAConnNoticesByItself(t *testing.T) {
	p := connPage(t)
	p.viewport(375, 667)
	socketsNow := func() int {
		var n int
		p.evalInto(`window.__uiNet.sockets`, &n)
		return n
	}
	asked := func() int { // the cheap read the page asks its link with, sent or swallowed
		var n int
		p.evalInto(`window.__uiNet.tried.filter((a) => a === "cursor.status").length`, &n)
		return n
	}

	// a. Not online, the backoff grown: each of the three ways back tries now.
	for _, back := range []struct {
		name, fire string
		fails      int // attempts left to fail first: the wait before the next one is then 2^fails seconds
	}{
		{"the page comes back to the front", `document.dispatchEvent(new Event("visibilitychange"))`, 3},
		{"the page is shown again", `window.dispatchEvent(new PageTransitionEvent("pageshow", { persisted: true }))`, 2},
		{"the network comes back", `window.dispatchEvent(new Event("online"))`, 2},
	} {
		base := socketsNow()
		p.net("block", true)
		p.closeSocket()
		p.until(back.name+": attempts failed", fmt.Sprintf(`window.__uiNet.sockets >= %d && !`, base+back.fails)+connIs("online"), 15*time.Second)
		time.Sleep(300 * time.Millisecond) // the last of them has failed by now; the next is seconds away
		if got := socketsNow(); got != base+back.fails {
			t.Fatalf("%s: %d attempts were made, want %d before the long wait", back.name, got-base, back.fails)
		}
		p.net("block", false)
		start := time.Now()
		p.eval(`(` + back.fire + `, true)`)
		p.until(back.name+": online at once", connIs("online"), 1500*time.Millisecond)
		if took, wait := time.Since(start), time.Duration(1<<back.fails)*time.Second; took > wait/2 {
			t.Errorf("%s: online after %v; the backoff alone would have waited %v", back.name, took, wait)
		}
		p.until(back.name+": the list is the node's again", `document.querySelectorAll("#conv-list a.conv").length === 3`, uiWait)
	}

	// b. A page hidden for more than 20 s asks its link at once when it is seen again. (The page's own
	// timer would not ask before 25 s of silence: the node answered just before the page was hidden.)
	p.eval(`(() => { window.__uiVisibility = "visible"; Object.defineProperty(document, "visibilityState", { configurable: true, get: () => window.__uiVisibility }); return true; })()`)
	see := func(state string) {
		p.eval(`(window.__uiVisibility = ` + jsonString(state) + `, document.dispatchEvent(new Event("visibilitychange")), true)`)
	}
	p.heardAFrame("b")
	see("hidden")
	p.net("silent", true)
	time.Sleep(21 * time.Second)
	before := asked()
	see("visible")
	p.until("b: asked at once on being seen again", fmt.Sprintf(`window.__uiNet.tried.filter((a) => a === "cursor.status").length > %d`, before), time.Second)
	if !p.is(connIs("online")) {
		t.Fatalf("b: the page gave its link up before it could answer; %s", p.state())
	}
	// the path was only slow: anything the node says is an answer, and the link stays
	p.net("silent", false)
	p.heardAFrame("b: the path is back")

	// b2. The same, and this time nothing answers: the path died while the page slept. The link is given up
	// a few seconds after the page is seen again, not after the 8 s a question otherwise waits, and the new
	// connection is begun at once.
	see("hidden")
	p.net("silent", true)
	time.Sleep(21 * time.Second)
	sockets := socketsNow()
	seen := time.Now()
	see("visible")
	p.until("b2: the silent link is given up", connIs("connecting"), 6*time.Second)
	if took := time.Since(seen); took < 2*time.Second || took > 5*time.Second {
		t.Errorf("b2: the link that died while the page slept was given up after %v; want about 2.5 s", took.Round(100*time.Millisecond))
	}
	p.until("b2: the new connection is begun at once", fmt.Sprintf(`window.__uiNet.sockets > %d`, sockets), 500*time.Millisecond)
	p.net("silent", false)
	// (the attempt begun while the path was still silent may have to run out first)
	p.until("b2: online again on a new connection", connIs("online"), 4*uiWait)
	p.until("b2: the list is the node's again", `document.querySelectorAll("#conv-list a.conv").length === 3`, uiWait)
	sockets = socketsNow()
	p.heardAFrame("b2: the node answers")

	// c. A silent path while the page is in front.
	p.net("silent", true)
	silentAt := time.Now()
	before = asked()
	p.eval(`(delete document.querySelector(".refresh-list").dataset.state, true)`)
	p.click("c: a request that will hang", "#view .list-head > .btn[aria-label='刷新']", "")
	time.Sleep(20 * time.Second)
	if !p.is(connIs("online")) || socketsNow() != sockets {
		t.Fatalf("c: after 20 s of silence the page no longer says online, or made a new connection (the question in b was answered); %s", p.state())
	}
	p.until("c: the silent link is given up", connIs("connecting"), 25*time.Second)
	took := time.Since(silentAt)
	if took < 30*time.Second || took > 44*time.Second {
		t.Errorf("c: the silent path was noticed after %v; want within the probe window (25 s of silence, then 8 s for an answer)", took.Round(time.Second))
	}
	if asked() <= before {
		t.Error("c: the page did not ask its link anything before giving it up")
	}
	// what was in flight is rejected the way a closed socket rejects it
	p.until("c: the hanging request is rejected as possibly delivered", toastHas("可能已送达"), uiWait)
	if got := p.statusLine(); got != "重连中" {
		t.Errorf("c: the status line says %q", got)
	}
	// the page makes a new connection by itself; this one answers
	p.net("silent", false)
	p.until("c: online again on a new connection", fmt.Sprintf(`window.__uiNet.sockets > %d && `, sockets)+connIs("online"), 2*uiWait)
	p.until("c: the list is the node's again", `document.querySelectorAll("#conv-list a.conv").length === 3`, uiWait)
	p.clean("the page notices by itself")
}

// draftsJS is the drafts the page keeps, as {"<host>/<conversation>": text}
// over every node.
const draftsJS = `Object.assign({}, ...Object.values(JSON.parse(localStorage.getItem("tether.drafts.v1") || "{}")).map((of) => Object.fromEntries(Object.entries(of).map(([k, d]) => [k, d.text]))))`

// TestPWAConnDraftsAndCache: what is typed in a conversation's box is kept
// per conversation, over leaving and coming back and over a reload, and
// goes when its send is accepted. The cache keeps what the person was
// looking at: a bubble that arrived while the thread was watched, whether
// its turn runs, the rows that wait on an answer and the node's Cursor
// status; a page that opens without the node shows all of it, at rest, and
// says since when.
func TestPWAConnDraftsAndCache(t *testing.T) {
	p := connPage(t)
	p.viewport(375, 667)
	const third = "019e0000-0000-7000-8000-00000000000e"
	now := time.Now().UnixMilli()
	p.lookList("codex.conversations.list", func() []map[string]any {
		return []map[string]any{
			{"id": hostCodexA, "title": "Synthetic codex alpha", "workspace": "/synthetic/codex-app", "updated_at": now, "status": "completed"},
			{"id": hostCodexB, "title": "Synthetic codex beta", "workspace": "/synthetic/codex-app", "updated_at": now - 60_000, "status": "generating", "generating": true, "asking": true},
			{"id": third, "title": "Synthetic codex working", "workspace": "/synthetic/codex-app", "updated_at": now - 120_000, "status": "generating", "generating": true},
		}
	})
	p.pickHost("codex")
	p.until("the Codex list", `document.querySelectorAll("#conv-list a.conv").length === 3 && !!document.querySelector("#conv-list .badge.ask") && !!document.querySelector("#conv-list .work-mark[data-live]")`, uiWait)
	var drafts map[string]string
	msg := func() string { return p.text(`document.getElementById("msg").value`) }

	// a draft: typed, left behind, found again; another conversation has its own box
	p.open("#/codex/" + hostCodexA)
	p.fill("a draft", "#msg", "synthetic draft one")
	p.eval(`(location.hash = "#/", true)`)
	p.until("the list", `location.hash === "#/" && !!document.getElementById("conv-list")`, uiWait)
	p.evalInto(draftsJS, &drafts)
	if len(drafts) != 1 || drafts["codex/"+hostCodexA] != "synthetic draft one" {
		t.Fatalf("after leaving the conversation the page keeps the drafts %q", drafts)
	}
	p.open("#/kiro/" + hostKiroA)
	if got := msg(); got != "" {
		t.Fatalf("another conversation's box holds %q", got)
	}
	p.open("#/codex/" + hostCodexA)
	p.until("the draft is back in its box", `document.getElementById("msg").value === "synthetic draft one" && !document.querySelector(".composer").hasAttribute("data-empty")`, uiWait)

	// over a reload
	p.navigate(p.url + "?conn=drafts#/codex/" + hostCodexA)
	p.until("the draft is back after a reload", `document.getElementById("msg")?.value === "synthetic draft one"`, uiWait)
	p.until("online after the reload", connIs("online")+` && document.getElementById("thread").dataset.loaded === "true"`, uiWait)

	// a send the host does not take keeps the words and the draft; an accepted one takes both
	p.rig.busy.Store(true)
	p.click("send while the host is busy", ".composer .send-button", "")
	p.wantAction("codex.conversation.send", "id", hostCodexA)
	p.until("the host said it is busy", toastHas("正在生成"), uiWait)
	p.evalInto(draftsJS, &drafts)
	if msg() != "synthetic draft one" || drafts["codex/"+hostCodexA] != "synthetic draft one" {
		t.Fatalf("a send that was not taken: the box holds %q, the drafts %q", msg(), drafts)
	}
	p.rig.busy.Store(false)
	p.click("send", ".composer .send-button", "")
	if a := p.wantAction("codex.conversation.send", "id", hostCodexA); a.args["text"] != "synthetic draft one" {
		t.Fatalf("sent %+v", a)
	}
	p.until("sent: the box and the draft are empty", `document.getElementById("msg").value === "" && localStorage.getItem("tether.drafts.v1") === null`, uiWait)

	// A bubble arrives while the thread is watched, then a new turn starts; something is typed.
	p.rig.mu.Lock()
	p.rig.history[hostCodexA] = append(p.rig.history[hostCodexA], db.Bubble{ID: "a4", RowID: 4, Role: "assistant", Text: "synthetic bubble that arrived while watching", CreatedAt: time.Now().UnixMilli()})
	p.rig.mu.Unlock()
	p.emit(hostCodexA, map[string]any{"type": "codex", "action": "turn_ended"})
	p.until("the bubble arrived", `document.querySelectorAll("#thread .bubble").length === 4`, 3*uiWait)
	p.emit(hostCodexA, map[string]any{"type": "codex", "generating": true, "last_rowid": 4})
	p.until("a turn runs", `!document.getElementById("live").hidden`, uiWait)
	cached := `(() => { const c = JSON.parse(localStorage.getItem("tether.cache.v1") || "{}"); return Object.values(c)[0]?.hosts?.codex?.threads?.[` + jsonString(hostCodexA) + `] || null; })()`
	p.until("the cache heard of the bubble and of the turn", `((t) => !!t && t.bubbles.length === 4 && t.bubbles[3].text.includes("arrived while watching") && t.generating === true && t.syncedAt > 0)(`+cached+`)`, uiWait)
	p.fill("a draft over a reload without the node", "#msg", "synthetic draft two")

	// The page opens again and the node is out of reach: everything above is on screen, at rest.
	p.eval(`(sessionStorage.setItem("tether.uiblock", "1"), true)`)
	p.navigate(p.url + "?conn=away#/codex/" + hostCodexA)
	p.until("away: the thread as it was watched", `document.querySelectorAll("#thread .bubble").length === 4 && [...document.querySelectorAll("#thread .bubble")].pop().textContent.includes("arrived while watching")`, uiWait)
	p.until("away: the draft", `document.getElementById("msg").value === "synthetic draft two"`, uiWait)
	// a first connection with the cache on screen: 连接中, and the strip once it lasted a moment
	p.until("away: connecting, with the strip", connIs("connecting")+` && `+statusJS+` === "连接中" && document.getElementById("conn-strip").dataset.state === "connecting"`, 2*time.Second)
	var live struct {
		Shown, Marked bool
		Opacity       float64
		Animation     string
		Words         string
	}
	p.atRest("away")
	p.evalInto(`((l) => ({ shown: !l.hidden, marked: l.hasAttribute("data-live"), opacity: parseFloat(getComputedStyle(l).opacity), animation: getComputedStyle(l.querySelector(".activity-verb")).animationName, words: l.textContent }))(document.getElementById("live"))`, &live)
	if !live.Shown || !live.Marked || !near(live.Opacity, 0.5) || live.Animation != "none" || live.Words != "正在规划下一步" {
		t.Errorf("away: the turn the cache remembers is not shown at rest: %+v", live)
	}
	p.until("away: offline, since when", connIs("offline")+` && /^连不上电脑 · 内容截至 \d\d:\d\d重试$/.test(`+statusJS+`) && document.getElementById("conn-strip").dataset.state === "offline"`, 20*time.Second)

	// the list: the row that waits on an answer keeps its tag, the working one its mark, at rest
	p.eval(`(location.hash = "#/", true)`)
	p.until("away: the cached list", `document.querySelectorAll("#conv-list a.conv").length === 3`, uiWait)
	p.atRest("away: the list")
	var rows struct {
		Ask       string
		Mark      bool
		Opacity   float64
		Animation string
		Status    string
	}
	p.evalInto(`((ask, mark) => ({ ask: ask ? [...ask.closest("li").querySelector(".title").childNodes].filter((n) => n.nodeType === 3).map((n) => n.textContent.trim()).join("") + ":" + ask.textContent : "", mark: !!mark, opacity: mark ? parseFloat(getComputedStyle(mark).opacity) : -1, animation: mark ? getComputedStyle(mark).animationName : "", status: document.getElementById("status").textContent }))(document.querySelector("#conv-list .badge.ask"), document.querySelector("#conv-list .work-mark[data-live]"))`, &rows)
	if rows.Ask != "Synthetic codex beta:等你回答" || !rows.Mark || !near(rows.Opacity, 0.5) || rows.Animation != "none" {
		t.Errorf("away: the cached list's rows: %+v", rows)
	}
	if !regexpMatch(`^连不上电脑 · 内容截至 \d\d:\d\d重试$`, rows.Status) {
		t.Errorf("away: on the list the status line says %q", rows.Status)
	}

	// the tools page: the Cursor status an earlier page read, marked with its time
	p.eval(`(location.hash = "#/tools/runtime", true)`)
	p.until("away: the kept Cursor status, with its time", `((s) => !!s && /^电脑没连上，下面是 \d\d:\d\d 读到的。/.test(s.textContent) && s.textContent.includes("运行中"))(document.querySelector(".cursor-summary"))`, uiWait)
	p.click("away: 刷新 says one calm line", "section .head button", "刷新")
	p.until("away: calm", `((t) => !t.hidden && t.textContent === "还没连上，连上后再发" && t.dataset.kind !== "error")(document.getElementById("toast"))`, uiWait)

	// the node is back: the mark goes, the status is the node's own again
	p.eval(`(sessionStorage.removeItem("tether.uiblock"), true)`)
	p.net("block", false)
	p.click("重试", "#status .status-retry", "")
	p.until("back: online, and the status is read now", connIs("online")+` && !document.querySelector(".cursor-summary-asof") && document.querySelector(".cursor-summary").textContent.includes("运行中")`, uiWait)
	p.clean("drafts and cache")
}

// holdLoopsJS holds every looping animation at a fixed moment, so that a
// still shows the same picture every time: the mark's arc part of the way
// round, the strip's sweep left of the middle, the shimmers mid-word.
const holdLoopsJS = `(() => {
  const at = { "conn-turn": 180, "conn-sweep": 760, "conn-shimmer": 1150, "activity-shimmer": 420, "work-turn": 250 };
  for (const a of document.getAnimations()) {
    if (Number.isFinite(a.effect.getComputedTiming().endTime)) continue;
    a.pause();
    a.currentTime = at[a.animationName] ?? 0;
  }
  return true;
})()`

// statusContrastJS is the contrast of each part of the status line's words
// against the header it sits on.
const statusContrastJS = `(() => {
  const canvas = document.createElement("canvas"); canvas.width = canvas.height = 1;
  const ctx = canvas.getContext("2d", { willReadFrequently: true });
  const parse = (c) => { ctx.clearRect(0, 0, 1, 1); ctx.fillStyle = c; ctx.fillRect(0, 0, 1, 1); const p = [...ctx.getImageData(0, 0, 1, 1).data]; p[3] /= 255; return p; };
  const over = (a, b) => [a[0] * a[3] + b[0] * (1 - a[3]), a[1] * a[3] + b[1] * (1 - a[3]), a[2] * a[3] + b[2] * (1 - a[3]), 1];
  const lum = ([r, g, b]) => { const f = (v) => { v /= 255; return v <= 0.03928 ? v / 12.92 : Math.pow((v + 0.055) / 1.055, 2.4); }; return 0.2126 * f(r) + 0.7152 * f(g) + 0.0722 * f(b); };
  const ratio = (a, b) => { const x = lum(a), y = lum(b); return (Math.max(x, y) + 0.05) / (Math.min(x, y) + 0.05); };
  const bg = over(parse(getComputedStyle(document.querySelector(".bar")).backgroundColor), [255, 255, 255, 1]);
  const out = {};
  for (const sel of [".status-why", ".status-asof", ".status-miss", ".status-retry-chip"]) {
    const e = document.querySelector("#status " + sel);
    if (!e || !e.getClientRects().length || !e.textContent.trim()) continue;
    out[sel] = ratio(over(parse(getComputedStyle(e).color), bg), bg);
  }
  return out;
})()`

// clip saves a part of the page as PNG, scale times as large. Unlike
// screenshot it waits for nothing: what is pinned stays pinned.
func (p *cdpPage) clip(path string, x, y, w, h, scale float64) {
	p.t.Helper()
	p.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": 0, "y": 0})
	p.eval(`new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(() => r(true))))`)
	var shot struct {
		Data string `json:"data"`
	}
	p.callInto("Page.captureScreenshot", map[string]any{"format": "png", "clip": map[string]any{"x": x, "y": y, "width": w, "height": h, "scale": scale}}, &shot)
	raw, err := base64.StdEncoding.DecodeString(shot.Data)
	if err != nil {
		p.t.Fatalf("screenshot: %v", err)
	}
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		p.t.Fatal(err)
	}
}

// statusContrast holds the words of the status line to 4.5:1 against the
// header, as they stand now.
func (p *hostsPage) statusContrast(step string) {
	p.t.Helper()
	var ratios map[string]float64
	p.evalInto(statusContrastJS, &ratios)
	if len(ratios) == 0 {
		p.t.Errorf("%s: the status line shows no words", step)
	}
	for part, r := range ratios {
		if r < 4.5 {
			p.t.Errorf("%s: %s has contrast %.2f against the header, want at least 4.5", step, part, r)
		}
	}
}

// statusFits checks that the status line's words and 重试 are whole (none cut
// with an ellipsis), on one line, and inside the screen.
func (p *cdpPage) statusFits(step string) {
	p.t.Helper()
	var fit struct {
		Cut     []string
		OneLine bool
		Right   float64
		VW      float64
	}
	p.evalInto(`((s) => { const parts = [...s.querySelectorAll(".status-why, .status-asof, .status-retry-chip")].filter((e) => e.getClientRects().length && e.textContent); const mid = parts.map((e) => { const r = e.getBoundingClientRect(); return (r.top + r.bottom) / 2; }); return { cut: parts.filter((e) => e.scrollWidth > e.clientWidth + 1).map((e) => e.className + ":" + e.textContent), oneLine: Math.max(...mid) - Math.min(...mid) < 2, right: s.getBoundingClientRect().right, vw: innerWidth }; })(document.getElementById("status"))`, &fit)
	if len(fit.Cut) > 0 || !fit.OneLine || fit.Right > fit.VW {
		p.t.Errorf("%s: the status line does not fit: cut %q, on one line %v, ends at %.0f of %.0f px", step, fit.Cut, fit.OneLine, fit.Right, fit.VW)
	}
}

// TestPWAConnNodeMenuScreenshots: three computers through one relay, each in
// another state. The node menu has a row per computer with its own mark; a
// row and its mark stay the same elements while their computer's state
// changes. With a computer that is offline on show, the header's line (why,
// since when, 重试) fits beside the node switch at 375 wide. Pictures in
// light and dark.
func TestPWAConnNodeMenuScreenshots(t *testing.T) {
	rel, nodes := startRelayRig(t, "desk-a", "desk-b", "desk-c")
	a, b, c := nodes[0], nodes[1], nodes[2]
	out := screenshotDir(t)
	p := openRelayPage(t)
	p.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": connShim})
	page := "http://" + rel.addr + "/"
	pairByLink(t, p, page, a, true)
	pairByLink(t, p, page, b, false)
	pairByLink(t, p, page, c, false)
	p.viewport(375, 667)
	row := func(rn *relayNode) string {
		return `document.querySelector('#node-menu button.node[data-node="` + rn.id.ID() + `"]')`
	}
	rowIs := func(rn *relayNode, state, words string) string {
		return `((r) => !!r && r.querySelector(".conn-mark").dataset.state === ` + jsonString(state) + ` && r.querySelector(".node-state").textContent === ` + jsonString(words) + `)(` + row(rn) + `)`
	}
	openMenu := func(step string) {
		t.Helper()
		p.click(step+": open the switch", "#node-switch", "")
		p.until(step+": the menu", `!document.getElementById("node-menu").hidden && document.querySelectorAll("#node-menu button.node").length === 3`, uiWait)
	}
	// the relay lets only these computers on from now
	onRelay := func(keep ...*relayNode) {
		t.Helper()
		var lines string
		for _, rn := range keep {
			lines += relay.RosterLine(rn.id.ID(), rn.id.Public(), "test") + "\n"
		}
		if err := os.WriteFile(rel.roster, []byte(lines), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	openMenu("start")
	p.until("all three online", rowIs(a, "online", "在线")+` && `+rowIs(b, "online", "在线")+` && `+rowIs(c, "online", "在线"), uiWait)
	p.eval(`(window.__rows = [...document.querySelectorAll("#node-menu button.node")], window.__marks = window.__rows.map((r) => r.querySelector(".conn-mark")), true)`)
	p.click("show desk-a", `#node-menu button.node[data-node="`+a.id.ID()+`"]`, "")
	p.until("desk-a on show", `document.querySelector("#node-switch .name").textContent === "desk-a" && `+titlesJS+` === `+jsonString(a.titles())+` && `+connIs("online"), uiWait)

	// desk-b leaves the relay: the explicit offline response is shown immediately.
	onRelay(a, c)
	openMenu("desk-b away")
	p.until("desk-b offline", rowIs(b, "offline", "电脑离线"), relayWaitFor)
	// desk-c leaves too; its attempts (and only its) neither open nor fail, so it stays reconnecting for the pictures
	p.eval(`(window.__uiNet.hang = ` + jsonString(c.id.ID()) + `, true)`)
	onRelay(a)
	p.until("desk-c offline", rowIs(c, "offline", "电脑离线"), relayWaitFor)
	p.click("show desk-c", `#node-menu button.node[data-node="`+c.id.ID()+`"]`, "")
	p.until("desk-c on show, offline", connIs("offline"), uiWait)
	p.viewport(855, 667)
	p.click("retry desk-c", "#status .status-retry", "")
	p.until("desk-c retrying", connIs("connecting"), uiWait)
	p.viewport(375, 667)
	openMenu("desk-c retrying")
	p.click("show desk-a again", `#node-menu button.node[data-node="`+a.id.ID()+`"]`, "")
	openMenu("three connection states")
	p.until("desk-c reconnecting", rowIs(c, "connecting", "重连中")+` && `+rowIs(a, "online", "在线")+` && `+rowIs(b, "offline", "电脑离线"), relayWaitFor)
	if !p.is(`((rows) => rows.length === 3 && rows.every((r, i) => r === window.__rows[i] && r.querySelector(".conn-mark") === window.__marks[i]))([...document.querySelectorAll("#node-menu button.node")])`) {
		t.Error("a row of the node menu or its mark was replaced while its computer changed state")
	}
	p.until("the marks came to rest", `document.getAnimations().filter((a) => a instanceof CSSTransition).length === 0`, uiWait)
	var bottom float64
	p.evalInto(`document.getElementById("node-menu").getBoundingClientRect().bottom`, &bottom)
	for _, scheme := range []string{"light", "dark"} {
		p.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": scheme}}})
		p.until(scheme+" colours settled", `document.getAnimations().filter((a) => a instanceof CSSTransition).length === 0`, uiWait)
		p.eval(holdLoopsJS)
		for _, issue := range p.layout(375) {
			t.Errorf("node menu %s: %s", scheme, issue)
		}
		p.screenshot(filepath.Join(out, "conn-node-menu-375-"+scheme+".png"), 375, 667)
		p.clip(filepath.Join(out, "conn-node-menu-zoom-"+scheme+".png"), 0, 0, 375, bottom+12, 3)
	}

	// the offline computer on show: why, since when and 重试 fit beside the node switch
	p.click("show desk-b", `#node-menu button.node[data-node="`+b.id.ID()+`"]`, "")
	p.until("desk-b on show, offline", `document.querySelector("#node-switch .name").textContent === "desk-b" && `+connIs("offline")+` && /^电脑离线 · 内容截至 \d\d:\d\d重试$/.test(`+statusJS+`)`, uiWait)
	p.until("desk-b's cached list", titlesJS+` === `+jsonString(b.titles()), uiWait)
	p.statusFits("relay page, offline computer on show")
	var cut bool
	if p.evalInto(nameCutJS, &cut); cut {
		t.Error("the node switch cuts the computer's name beside the offline line")
	}
	for _, scheme := range []string{"dark", "light"} {
		p.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": scheme}}})
		p.until(scheme+" colours settled", `document.getAnimations().filter((a) => a instanceof CSSTransition).length === 0`, uiWait)
		for _, issue := range p.layout(375) {
			t.Errorf("offline computer on show, %s: %s", scheme, issue)
		}
		p.screenshot(filepath.Join(out, "conn-relay-offline-375-"+scheme+".png"), 375, 667)
		p.clip(filepath.Join(out, "conn-relay-header-offline-zoom-"+scheme+".png"), 0, 0, 375, 58, 3)
	}
	p.forgive("WebSocket connection to")
	p.clean("node menu")
}

// TestPWAConnScreenshots: the list and a conversation in each of the three
// states, with the header enlarged, light and dark at 375 wide, for a person
// to look at. Looping animations are pinned. The words of the status line
// keep 4.5:1 in every one of them.
func TestPWAConnScreenshots(t *testing.T) {
	p := connPage(t)
	out := screenshotDir(t)
	q := &connQueue{items: []map[string]any{
		{"item_id": "q1", "preview": "synthetic queued message: run the tests again", "model": ""},
		{"item_id": "q2", "preview": "synthetic queued message: then open a pull request", "model": "gpt-5"},
	}}
	q.install(p.n)
	p.viewport(375, 667)
	p.open("#/c/" + uiConv)
	p.until("the thread was read", `document.getElementById("thread").dataset.loaded === "true" && document.querySelectorAll("#queue li").length === 2`, uiWait)
	hook(t, p.n, "afterAgentThought", `{"conversation_id":"c-alpha","generation_id":"g1","text":"synthetic thought"}`)
	p.until("a turn runs", `!document.getElementById("live").hidden`, uiWait)
	p.fill("something typed", "#msg", "synthetic words waiting to be sent")
	pages := []struct{ name, hash, ready string }{
		{"conversation", "#/c/" + uiConv, `document.querySelectorAll("#thread .bubble").length >= 3 && !document.getElementById("live").hidden && document.querySelectorAll("#queue li").length === 2 && document.getElementById("msg").value !== ""`},
		{"list", "#/", `document.querySelectorAll("#conv-list a.conv").length === 3 && !!document.querySelector("#conv-list .work-mark")`},
	}
	shots := func(state string) {
		t.Helper()
		for _, scheme := range []string{"light", "dark"} {
			p.scheme(scheme)
			for _, pg := range pages {
				p.eval(`(location.hash = ` + jsonString(pg.hash) + `, true)`)
				p.until(state+": "+pg.name, pg.ready+` && `+connIs(state), 2*uiWait)
				if state == "connecting" {
					p.until(state+": the strip", `document.getElementById("conn-strip").dataset.state === "connecting"`, 2*time.Second)
				}
				time.Sleep(400 * time.Millisecond) // what the node replays has come; the mark's own change is over
				p.atRest(state + " " + pg.name)
				if state == "offline" {
					// since when the content is, in the list and in a conversation alike, whole and on one line beside 重试
					if got := p.statusLine(); !regexpMatch(`^离线 · 内容截至 \d\d:\d\d重试$`, got) {
						t.Errorf("offline %s %s: the status line says %q", pg.name, scheme, got)
					}
					p.statusFits(fmt.Sprintf("offline %s %s", pg.name, scheme))
				}
				p.eval(holdLoopsJS)
				p.statusContrast(fmt.Sprintf("%s %s %s", state, pg.name, scheme))
				for _, issue := range p.layout(375) {
					t.Errorf("%s %s %s: %s", state, pg.name, scheme, issue)
				}
				p.screenshot(filepath.Join(out, fmt.Sprintf("conn-%s-%s-375-%s.png", pg.name, state, scheme)), 375, 667)
				if pg.name == "list" {
					p.clip(filepath.Join(out, fmt.Sprintf("conn-header-%s-zoom-%s.png", state, scheme)), 0, 0, 375, 58, 3)
				}
			}
		}
		p.scheme("light")
	}

	shots("online")

	// connecting, held: the attempts neither open nor fail
	p.net("hang", true)
	p.closeSocket()
	p.until("reconnecting", connIs("connecting"), uiWait)
	shots("connecting")
	// the same with reduced motion: a still line, a still arc
	p.eval(`(document.documentElement.dataset.motion = "reduce", true)`)
	p.clip(filepath.Join(out, "conn-header-connecting-reduced-zoom-light.png"), 0, 0, 375, 58, 3)
	p.eval(`(document.documentElement.dataset.motion = "full", true)`)

	// offline: the browser says there is no network
	p.browserOffline(true)
	p.until("offline", connIs("offline"), uiWait)
	shots("offline")

	// back: the strip filling, held part of the way
	p.eval(`(() => { const s = document.getElementById("conn-strip"); new MutationObserver(() => { if (s.dataset.state === "done") for (const a of s.querySelector(".conn-strip-fill").getAnimations()) { a.pause(); a.currentTime = 150; window.__fill = a; } }).observe(s, { attributes: true, attributeFilter: ["data-state"] }); return true; })()`)
	p.net("hang", false)
	p.browserOffline(false)
	p.until("back: the strip fills", `!!window.__fill && `+connIs("online"), 2*uiWait)
	p.clip(filepath.Join(out, "conn-header-back-zoom-light.png"), 0, 0, 375, 58, 3)
	p.eval(`(window.__fill.play(), true)`)
	p.until("back: the strip is gone", `document.getElementById("conn-strip").dataset.state === "idle"`, uiWait)
	p.clean("screenshots")
}

// regexpMatch reports whether s matches the pattern.
func regexpMatch(pattern, s string) bool {
	return regexp.MustCompile(pattern).MatchString(s)
}

// is reads a condition once.
func (p *cdpPage) is(cond string) bool {
	p.t.Helper()
	var ok bool
	p.evalInto(`!!(`+cond+`)`, &ok)
	return ok
}
