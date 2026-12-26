// What the page shows of its connection to a node, and how it finds out.
//
// A link (app.js) has one of seven states; the page shows three: online,
// connecting (the first connection, and the time right after a loss while
// the page is trying) and offline (the browser has no network, the trying
// ran out, or the link stopped for good). display() is the one place that
// decides; the header's status line, the mark in it and in the node menu,
// the strip under the header, <html data-conn> and the resting of whatever
// claims "now" all follow it.
//
// The mark is one inline SVG, a ring and a core, that is never replaced:
// its three shapes differ only in properties that transition (style.css),
// and the ring's turning is an animation that is paused and resumed, never
// restarted, so any state goes to any other from wherever the last change
// stands.
//
// The page also finds out by itself: a link that has heard nothing for a
// while is asked something cheap, and a link that does not answer is given
// up the way a closed socket is; coming back to the front, the network
// coming back can retry broken paths; offline nodes and busy relays keep
// their backoff. The 重试 control targets the current node. A page that slept is
// the case a phone meets every time it is picked up, so it is the short
// one: the question asked then waits a few seconds, not eight, and a link
// found gone then is made again without the first backoff.
//
// Convention shared with the rest of the page: an element that claims "now"
// (a generating chip, a live row, a turning mark) carries data-live while it
// is live. While <html data-conn> is not "online", one rule in style.css puts
// every [data-live] element at rest, and rest() below takes its liveness
// away from screen readers; neither needs to know the element.

import { el } from "./dom.js";

// --- what a link shows -------------------------------------------------------

export const TRY_FAILS = 3; // failed attempts in a row after which the page no longer says it is connecting
export const TRY_MS = 8000; // nor before this long after the loss
export const ATTEMPT_MS = 12000; // an attempt that has no hello by then has failed (the relay handshake's own limit, 10 s, comes first and says more)
export const YOUNG_MS = 1500; // an attempt this young is not started over when asked to try now
export const PROBE_AFTER = 25000; // a link that heard nothing for this long is asked
export const PROBE_WAIT = 8000; // and given up when nothing at all comes back in this long
export const HIDDEN_PROBE = 20000; // a page hidden for longer asks at once when it is seen again
export const WAKE_WAIT = 2500; // and gives the link up when nothing comes back in this long: a path that died while the page slept is the likely one, and a link given up wrongly costs one reconnect
export const WAKE_MS = 10000; // a link lost within this long of the page being seen again is made again at once
export const STRIP_AFTER = 400; // connecting shows in the strip only once it lasted this long

// display is what a link shows, from its state, the attempts that failed in
// a row since it was last online (fails), when that run began (lostAt, ms)
// and whether it was ever online; env is the time (now, ms) and whether the
// browser has a network (onLine). It answers {state, why, first}: state is
// online, connecting or offline; why says which kind of offline; first is
// true while a link that was never online connects.
//
// A link the relay turned away for too many connections (busy) waits a long
// while before it asks again: that is not trying, so it shows offline at
// once. A page whose browser says there is no network shows offline whatever
// the socket still believes.
export function display(link, env) {
  if (link.state === "stopped") return { state: "offline", why: "stopped" };
  if (env.onLine === false) return { state: "offline", why: "network" };
  if (link.state === "online") return { state: "online" };
  if (link.state === "busy") return { state: "offline", why: "busy" };
  if (link.state === "offline") return { state: "offline", why: "offline" };
  if ((link.fails || 0) < TRY_FAILS || env.now - (link.lostAt || 0) < TRY_MS) return { state: "connecting", first: !link.everOnline };
  return { state: "offline", why: link.state === "connecting" ? "dropped" : link.state };
}

const WHY = {
  network: "离线",
  offline: "电脑离线",
  unreachable: "relay 连不上",
  dropped: "连不上电脑",
  busy: "连接受限，稍后重试",
};

export function retryDelay(state, backoff, immediate = false, random = Math.random()) {
  const slow = state === "offline" || state === "busy";
  const minimum = state === "busy" ? 65000 : state === "offline" ? 30000 : 1000;
  const maximum = slow ? 120000 : 15000;
  const base = Math.max(minimum, Math.min(backoff, maximum));
  if (immediate && !slow) return { wait: 0, backoff };
  return { wait: Math.ceil(base * (1 + random * 0.25)), backoff: Math.min(base * 2, maximum) };
}

// label is the few words for what display() answered; a stopped link says
// its own reason.
export function label(link, d) {
  if (d.state === "online") return "已连接";
  if (d.state === "connecting") return d.first ? "连接中" : "重连中";
  if (d.why === "stopped") return (link.why && link.why.status) || "已停止";
  return WHY[d.why] || WHY.dropped;
}

// clock is a time as the status line says it: 12:03 today, 11-12 12:03 on
// another day.
export function clock(ms, now = new Date()) {
  const d = new Date(ms);
  const two = (n) => String(n).padStart(2, "0");
  const hm = `${two(d.getHours())}:${two(d.getMinutes())}`;
  return d.toDateString() === now.toDateString() ? hm : `${d.getMonth() + 1}-${d.getDate()} ${hm}`;
}

// asOf is the second half of an offline line: when what is on screen is
// from. A stopped link has none, nor has content of unknown age.
export function asOf(d, at, now = new Date()) {
  return d.state === "offline" && d.why !== "stopped" && at > 0 ? `内容截至 ${clock(at, now)}` : "";
}

// What a link says when a request could not go out because it is not
// connected, and the one calm line the page says about it.
export const NOT_CONNECTED = "还没连上电脑";
export const NOT_SENT = "连接断开了，请求没有发出";
export const NOT_YET = "还没连上，连上后再发";

// notConnected reports whether an action failed only because the link is not
// up: nothing was sent, and nothing is wrong. (Some callers word a failure
// again around the link's own words, so the words are what is looked for.)
export function notConnected(e) {
  const said = e && typeof e.message === "string" ? e.message : "";
  return said.includes(NOT_CONNECTED) || said.includes(NOT_SENT);
}

// --- the mark ----------------------------------------------------------------

const SVG = "http://www.w3.org/2000/svg";
const root = () => document.documentElement;
const reduced = () => root().dataset.motion === "reduce";

// token reads a duration token of style.css, in ms.
function token(name, fallback) {
  const v = parseFloat(getComputedStyle(root()).getPropertyValue(name));
  return Number.isFinite(v) && v > 0 ? v : fallback;
}

// newMark makes a mark in state none (not shown), online, connecting or
// offline. The same element then goes through setMark for its whole life.
export function newMark(state = "none") {
  const part = (tag, cls, attrs = {}) => {
    const e = document.createElementNS(SVG, tag);
    e.setAttribute("class", cls);
    for (const [k, v] of Object.entries(attrs)) e.setAttribute(k, v);
    return e;
  };
  const svg = part("svg", "conn-mark", { viewBox: "0 0 12 12", "aria-hidden": "true", focusable: "false" });
  const turn = part("g", "conn-turn");
  turn.append(part("circle", "conn-ring", { cx: "6", cy: "6", r: "4.25" }));
  svg.append(turn, part("circle", "conn-core", { cx: "6", cy: "6", r: "3" }));
  svg.dataset.state = state;
  if (state === "connecting") svg.dataset.turn = "";
  return svg;
}

const turning = new WeakMap(); // mark -> the timer that will rest its turning

// setMark moves a mark to a state. The ring turns while it connects, and for
// the length of the change after, so that the arc closes or fades while
// still turning; then the turning is paused where it is.
export function setMark(mark, state) {
  if (mark.dataset.state === state) return;
  mark.dataset.state = state;
  clearTimeout(turning.get(mark));
  if (state === "connecting") mark.dataset.turn = "";
  else if ("turn" in mark.dataset) {
    const rest = () => {
      if (mark.dataset.state !== "connecting") delete mark.dataset.turn;
    };
    if (reduced()) rest();
    else turning.set(mark, setTimeout(rest, token("--conn-morph", 300) + 60));
  }
}

// --- the status line and the strip -------------------------------------------

let ui = null; // the header's parts, once mount() made them
let hooks = { refresh() {}, say() {} };

// mount builds the status line's parts inside status (p#status: the mark,
// the text, the 重试 control) and the strip at the bottom edge of bar.
// retry is what 重试 does; refresh paints the status again (the strip asks
// for it when its delay is over); say shows one calm line.
export function mount({ status, bar, retry, refresh, say }) {
  hooks = { refresh, say };
  const text = el("span", { class: "status-text" }, status.textContent);
  const chip = el("span", { class: "status-retry-chip" });
  const again = el("button", { class: "status-retry", type: "button", hidden: true, onclick: retry }, chip);
  const mark = newMark();
  status.replaceChildren(mark, text, again);
  const strip = el("div", { class: "conn-strip", id: "conn-strip", "data-state": "idle", "aria-hidden": "true" }, el("span", { class: "conn-strip-run" }), el("span", { class: "conn-strip-fill" }));
  bar.append(strip);
  ui = { status, mark, text, again, chip, strip, sig: null, state: "", since: 0, timer: 0 };
  document.addEventListener("click", gate, true);
}

// paint shows a view of the node on show:
//   state    online | connecting | offline, or none when there is no node
//   legacy   p#status's data-state, as the page always had it: online, offline or ""
//   text     the words; note, more words in the warn colour (a status that was not read)
//   asOf     "内容截至 12:03", shown after the words
//   retry    whether 重试 is offered
//   title    the tooltip
//   content  whether something of the node is on screen (then the strip may show)
export function paint(v) {
  const u = ui;
  if (!u) return;
  const state = v.state || "none";
  if (state === "none") delete root().dataset.conn;
  else root().dataset.conn = state;
  rest();
  u.status.dataset.state = v.legacy || "";
  if (v.title) u.status.title = v.title;
  else u.status.removeAttribute("title");
  const text = v.text || "";
  u.status.hidden = !text;
  setMark(u.mark, state);
  const sig = JSON.stringify([text, v.note || "", v.asOf || "", !!v.retry]);
  if (sig !== u.sig) {
    const first = u.sig === null;
    u.sig = sig;
    // replaceChildren turns a null into the text "null": only the parts there are
    u.text.replaceChildren(...[el("span", { class: "status-why" }, text), v.note ? el("span", { class: "status-miss" }, v.note) : null, v.asOf ? el("span", { class: "status-asof" }, " · " + v.asOf) : null].filter(Boolean));
    u.again.hidden = !v.retry;
    u.chip.textContent = v.retry ? "重试" : ""; // no words while it is not offered: the line's text is then the state alone
    if (!first && !reduced() && u.text.animate) u.text.animate([{ opacity: 0 }, { opacity: 1 }], { duration: token("--motion-base", 150), easing: "ease-out" });
  }
  strip(u, state, !!v.content);
}

// strip moves the hairline under the header: sweeping while the page has
// been connecting for a moment and has something on screen, still while
// offline, and filling once before it goes when the node is back.
function strip(u, state, content) {
  const now = performance.now();
  if (state !== u.state) {
    u.state = state;
    u.since = now;
  }
  clearTimeout(u.timer);
  const was = u.strip.dataset.state;
  const up = was === "connecting" || was === "offline";
  let want = "idle";
  if (content && state === "offline") want = "offline";
  else if (content && state === "connecting") {
    if (up || now - u.since >= STRIP_AFTER) want = "connecting";
    else u.timer = setTimeout(() => hooks.refresh(), STRIP_AFTER - (now - u.since) + 10);
  }
  u.status.toggleAttribute("data-shimmer", want === "connecting");
  if (want === was || (want === "idle" && was === "done")) return;
  const fill = u.strip.querySelector(".conn-strip-fill");
  for (const a of fill.getAnimations ? fill.getAnimations() : []) a.cancel();
  if (want === "idle" && up && state === "online" && !reduced() && fill.animate) {
    u.strip.dataset.state = "done";
    const run = token("--conn-done", 350);
    const ease = getComputedStyle(root()).getPropertyValue("--ease-out").trim() || "ease-out";
    const done = fill.animate(
      [
        { transform: "scaleX(0)", opacity: 1, easing: ease },
        { transform: "scaleX(1)", opacity: 1, offset: 0.6, easing: "ease-in" },
        { transform: "scaleX(1)", opacity: 0 },
      ],
      { duration: run / 0.6 },
    );
    done.finished.then(
      () => {
        if (u.strip.dataset.state === "done") u.strip.dataset.state = "idle";
      },
      () => {},
    );
    return;
  }
  u.strip.dataset.state = want;
}

// --- what waits while the node is away ---------------------------------------

// The controls that act on the node: while it is away they look unavailable
// and a tap says so in one calm line instead of failing. Anything else that
// carries data-needs-node joins them.
export const GATED = ".composer .btn:not(.model-chip):not(.usage-gauge), .queue .btn:not(.queue-edit-dismiss), .asks .card .btn, .ask-stop, [data-needs-node]";
const LIVE = "[data-live]";
const SPOKEN = ["[aria-live]", "[role=status]", "[role=alert]", "[role=log]"].flatMap((s) => [LIVE + s, LIVE + " " + s]).join(",");

// away is whether the node on show is not connected, as <html data-conn> says it.
export const away = () => !!root().dataset.conn && root().dataset.conn !== "online";

// held is for an action on the node that is not a tap on a control (a pull
// on the list): while the node is away it says the same calm line a held
// control says, and answers true; the caller then does nothing else.
export function held() {
  if (!away()) return false;
  hooks.say(NOT_YET);
  return true;
}

function gate(event) {
  if (!away()) return;
  const control = event.target instanceof Element ? event.target.closest(GATED) : null;
  if (!control) return;
  event.preventDefault();
  event.stopImmediatePropagation();
  hooks.say(NOT_YET);
}

let watcher = null; // sees the page change while the node is away
let passQueued = false;

function back(e, mark, attr) {
  const was = e.getAttribute(mark);
  e.removeAttribute(mark);
  if (was) e.setAttribute(attr, was);
  else e.removeAttribute(attr);
}

function pass() {
  passQueued = false;
  if (!away()) return;
  // what claims "now" is not announced as live, and says nothing new
  for (const e of document.querySelectorAll(SPOKEN)) {
    if (e.hasAttribute("data-conn-rest")) continue;
    e.setAttribute("data-conn-rest", e.getAttribute("aria-live") || "");
    e.setAttribute("aria-live", "off");
  }
  for (const e of document.querySelectorAll("[data-conn-rest]")) if (!e.closest(LIVE)) back(e, "data-conn-rest", "aria-live");
  for (const b of document.querySelectorAll(GATED)) {
    if (b.hasAttribute("data-conn-wait")) continue;
    b.setAttribute("data-conn-wait", b.getAttribute("aria-disabled") || "");
    b.setAttribute("aria-disabled", "true");
  }
}

// rest follows <html data-conn>: away, it marks what waits now and whatever
// the page adds meanwhile; online, it takes every mark back.
function rest() {
  if (away()) {
    if (!watcher) {
      watcher = new MutationObserver(() => {
        if (passQueued) return;
        passQueued = true;
        requestAnimationFrame(() => {
          pass();
          // the page painted something meanwhile (a cached list or thread, say): the strip may have content to stand over now
          if (away() && ui && ui.strip.dataset.state === "idle") hooks.refresh();
        });
      });
      watcher.observe(document.body, { subtree: true, childList: true, attributes: true, attributeFilter: ["data-live"] });
    }
    pass();
    return;
  }
  if (!watcher) return;
  watcher.disconnect();
  watcher = null;
  for (const e of document.querySelectorAll("[data-conn-rest]")) back(e, "data-conn-rest", "aria-live");
  for (const b of document.querySelectorAll("[data-conn-wait]")) back(b, "data-conn-wait", "aria-disabled");
}

// --- writes that can wait a moment --------------------------------------------

const pending = new Map(); // key -> {timer, run}

// later runs a write after ms, once, however often it is asked for under
// the same key; flush runs what still waits (the page is going away, or the
// view it belongs to is).
export function later(key, ms, run) {
  const p = pending.get(key);
  if (p) clearTimeout(p.timer);
  pending.set(key, {
    run,
    timer: setTimeout(() => {
      pending.delete(key);
      run();
    }, ms),
  });
}

export function flush() {
  for (const [key, p] of [...pending]) {
    clearTimeout(p.timer);
    pending.delete(key);
    p.run();
  }
}

// cancel drops a pending later without running it.
export function cancel(key) {
  const p = pending.get(key);
  if (!p) return;
  clearTimeout(p.timer);
  pending.delete(key);
}

// --- finding out ---------------------------------------------------------------

let hiddenAt = 0; // when the page was hidden (ms), 0 once it has been seen again
let lastHidden = 0; // the last time it was hidden at all
let netDownAt = 0; // when the browser last said the network went
let wokeAt = 0; // when a page that had been hidden was last seen again

// quick reports whether a link that just lost its connection is made again
// at once: the page was seen again a moment ago (woke, ms), so the
// connection most likely went while the page slept (the relay's ping went
// unanswered, the network changed) and nothing says that connecting fails.
// Once for each time the page is seen again: a node that greets and hangs
// up meets the backoff from its second time on.
export function quick(link, now = Date.now(), woke = wokeAt) {
  if (!woke || now - woke >= WAKE_MS || link.quickAt === woke) return false;
  link.quickAt = woke;
  return true;
}

// netUp is whether a link may be shown as connected as far as the network
// goes: the browser's word (onLine, navigator.onLine), unless the link has
// heard from its node since the browser last said the network went (downAt).
// A browser can be wrong about a path it does not know of, a loopback one for
// a start; a frame that arrived is not.
export function netUp(link, onLine, downAt = netDownAt) {
  return onLine !== false || (link.state === "online" && link.heard > downAt);
}

// watch starts the page's own look at its links. w has:
//   links()     every link
//   ask(link)   sends the cheapest read the page already makes and settles
//               when it is answered; it answers false when nothing could be sent
//   drop(link)  gives a silent link up, as a closed socket would
//   retry(link) tries a link that is not online again, now
//   shown()     paints the status again
// A link carries what the look needs: heard (when anything last arrived
// from its node, ms), frames (how many did) and probe (the question it has
// not answered yet). A question waits PROBE_WAIT for its answer, or the
// wait it is given.
export function watch(w) {
  const probe = async (l, wait = PROBE_WAIT) => {
    if (l.probe || l.state !== "online") return;
    const mine = (l.probe = { conn: l.conn, frames: l.frames, at: Date.now(), timer: 0 });
    l.probedAt = mine.at;
    const over = () => {
      clearTimeout(mine.timer);
      if (l.probe === mine) l.probe = null;
    };
    mine.timer = setTimeout(() => {
      if (l.probe !== mine) return;
      l.probe = null;
      if (l.conn !== mine.conn || l.state !== "online" || l.frames !== mine.frames) return; // gone already, or it spoke
      if (lastHidden >= mine.at || document.visibilityState !== "visible") {
        // the page slept through part of the wait, and what came in may not have been heard yet: ask again once it is seen
        if (document.visibilityState === "visible") probe(l, wait);
        return;
      }
      w.drop(l);
    }, wait);
    let sent = true;
    try {
      sent = (await w.ask(l)) !== false;
    } catch {
      // a refusal or a failure is an answer when the node sent it: the count of frames tells
    }
    if (!sent || l.frames !== mine.frames) over();
  };
  const tick = () => {
    if (document.visibilityState !== "visible") return;
    const now = Date.now();
    for (const l of w.links()) if (l.state === "online" && now - Math.max(l.heard, l.probedAt || 0) >= PROBE_AFTER) probe(l);
  };
  // wake: the page is seen again, or the network is back. Links not online
  // retry when their scheduling allows; online links are asked when they may have died
  // unheard (a long sleep, or a network that changed under it). After a
  // long sleep the question is asked anew, with the short wait: one asked
  // before the page slept would keep its own.
  const wake = (why) => {
    const slept = hiddenAt ? Date.now() - hiddenAt : 0;
    if (why !== "online") {
      hiddenAt = 0;
      if (slept > 0) wokeAt = Date.now();
    }
    for (const l of w.links()) {
      if (l.state !== "online") w.retry(l);
      else if (slept > HIDDEN_PROBE) {
        if (l.probe) {
          clearTimeout(l.probe.timer);
          l.probe = null;
        }
        probe(l, WAKE_WAIT);
      } else if (why === "online") probe(l);
    }
    w.shown();
  };
  setInterval(tick, 2000);
  window.addEventListener("offline", () => {
    // shown at once; a link that still answers is shown connected again (netUp), one that does not is given up
    netDownAt = Date.now();
    w.shown();
    for (const l of w.links()) probe(l);
  });
  window.addEventListener("online", () => wake("online"));
  window.addEventListener("pageshow", () => wake("pageshow"));
  window.addEventListener("pagehide", () => {
    hiddenAt ||= Date.now();
    lastHidden = Date.now();
    flush();
  });
  document.addEventListener("visibilitychange", () => {
    if (document.visibilityState === "hidden") {
      hiddenAt = lastHidden = Date.now();
      flush();
    } else wake("visible");
  });
  return { probe, wake };
}
