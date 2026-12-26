// Moving between the page's views the way a native app does.
//
// The views are layers of one stack (#stack): the list, and at most one page
// above it (a conversation, a confirmation, pairing, the new conversation
// form, the settings). The layer on show always carries the id "view", so
// app.js's view() and its renderers go on filling "the view" and know
// nothing of layers. Leaving the list for a page keeps the list's layer
// beneath that page, hidden, with its scroll position; the way back shows
// that same layer again and nothing of it is built anew. A page reached with
// no list behind it (a reload, a link) gets one painted from the cache at the
// moment it is needed. There is one kept list at most, of the node and host
// on show.
//
// The history follows the same shape. The list is the bottom; a page entered
// from it is one entry above it; going from page to page replaces that entry
// and going back pops it, so walking list, page, list never grows the
// history. Every entry this module makes or meets carries {tether, d, n, g}
// as its state: d is how many entries below it the list is (0 on the list
// itself, -1 when nothing of this page is below: a direct arrival), n counts
// up with every new entry and tells a step back from a step forward, g is
// this document's generation (a reload, a service-worker takeover, or a
// kill-and-relaunch is a new g; an older entry's g is not this page). go()
// is the one way to navigate; in-page links come through it. history.go is
// only used when the entry on show is this document's; otherwise the list
// takes the entry in place, so a step back never becomes a cross-document
// load (a white page).
//
// A change of view may move: a page slides in from the right over the list,
// which shifts and dims beneath it, and slides out again on the way back,
// with the finger (swipe(), driven by gesture.js) or without. Only transform
// and opacity move, by element.animate and by direct writes while a finger
// leads. With reduced motion nothing slides and views cross-fade. While
// anything moves, #stack carries data-nav.

import { canVT, liveTx, rubber, spring } from "./motion.js";

const SHIFT = 0.3; // how far to the left what lies beneath stands while it is covered, as a part of the width
const DIM = 0.3; // how strong the scrim over it is, as opacity of the backdrop colour
const HOME = "#/";
const SLIDES_IN = new Set(["conversation", "confirm", "notice", "pair", "share", "share-confirm"]); // pages that enter by sliding; the tab pages swap
const TRAVERSE_MS = 2000; // a step back that has not landed by then is replaced by hand
const SYSTEM_EDGE_MS = 1200; // a step back this soon after an edge touch the page left alone was shown by the system
const SYSTEM_SWIPE_MS = 10000; // and this soon after one the system took from the page: it goes back when the finger lifts
const READ_KEEP = 5; // reading positions remembered
const READ_MS = 5 * 60 * 1000; // and for how long

const root = () => document.documentElement;
const top = () => document.getElementById("view");
const valid = (s) => !!s && s.tether === 1 && Number.isInteger(s.d) && Number.isInteger(s.n);
// GEN is this JS heap's. sessionStorage would survive location.reload and
// send history.go at the previous document's list.
let GEN = Math.random().toString(36).slice(2, 12);
try {
  if (typeof crypto !== "undefined" && typeof crypto.randomUUID === "function") GEN = crypto.randomUUID();
} catch { /* insecure or no UUID: the random string stands */ }
const ours = (s) => valid(s) && s.g === GEN;
const MAX_VIEWS = 4; // list + page + a spare; extras are a leak across recover

let hooks = null;
let stack = null;
let tabs = null;
let scrim = null; // the dim over what lies beneath a moving view
let entry = { d: 0, n: 0 }; // the history entry on show
let intent = null; // how the change of view now being rendered came about: {how, dir}
let announced = null; // the intent of a change this module announces itself
let pending = null; // a step back asked of the browser that has not landed yet
let kept = null; // the list beneath the page on show: {el, key, top}
let moving = null; // the transition or swipe in flight
let bare = false; // whether the page on show goes without the tab bar
let edgeUntil = -Infinity; // until when a step the page did not make is the system's, shown by it (performance.now)

function wide() {
  return !!hooks?.wide?.();
}

function syncPanes() {
  const desktop = wide();
  if (kept?.el) {
    // The layer under a phone push/swipe remains visible until play/settle finishes.
    // A hidden layer reports scrollTop=0; never replace its saved reading position with that.
    if (!desktop && !kept.el.hidden) kept.top = kept.el.scrollTop;
    kept.el.hidden = !desktop && kept.el.dataset.role !== "under";
    kept.el.inert = !desktop;
    if (desktop) {
      kept.el.dataset.pane = "sidebar";
      kept.el.removeAttribute("aria-hidden");
    } else {
      delete kept.el.dataset.pane;
      kept.el.setAttribute("aria-hidden", "true");
    }
  }
  const active = top();
  if (active && kept && active !== kept.el && desktop) active.dataset.pane = "main";
  else if (active) delete active.dataset.pane;
  stack?.toggleAttribute("data-sidebar", desktop && !!kept);
  if (tabs) tabs.hidden = bare && !(desktop && kept) && !stack?.hasAttribute("data-over");
}

const stamp = () => ({ tether: 1, d: entry.d, n: entry.n, g: GEN });

// token reads a duration token of style.css, in ms.
function token(name, fallback) {
  const v = parseFloat(getComputedStyle(root()).getPropertyValue(name));
  return Number.isFinite(v) && v > 0 ? v : fallback;
}
const easing = () => spring("--spring-nav");

export function busy() {
  return !!(moving || pending || (stack && stack.dataset.nav));
}

// swap is a same-layer change (a tab, a replace): View Transitions when the
// browser has them and nothing else is moving, else the update runs at once.
export function swap(update) {
  if (!stack || !hooks || hooks.reduced() || !canVT() || moving || pending || stack.dataset.nav) {
    update();
    return false;
  }
  stack.dataset.nav = "swap";
  let ran = false;
  const once = () => {
    if (ran) return;
    ran = true;
    update();
  };
  let vt;
  try {
    vt = document.startViewTransition(once);
  } catch {
    delete stack.dataset.nav;
    once();
    return false;
  }
  const done = () => {
    if (stack.dataset.nav === "swap") delete stack.dataset.nav;
  };
  const timer = setTimeout(done, 800);
  // A resize during the transition rejects ready on its own; finished is caught below.
  vt.ready.catch(() => {});
  vt.finished.then(
    () => {
      clearTimeout(timer);
      done();
    },
    () => {
      clearTimeout(timer);
      done();
    },
  );
  return true;
}

// --- who has the left edge ------------------------------------------------------

// ownsEdge reports whether the page's own swipe from the left edge is on: in
// the iOS shell (its web view has the system's gesture turned off) and in a
// page opened from the home screen. In a browser tab the system's own
// gesture goes back, and lands on a history and a list that are in order.
export function ownsEdge() {
  if (root().hasAttribute("data-tether-shell")) return true;
  try {
    return navigator.standalone === true || window.matchMedia("(display-mode: standalone)").matches;
  } catch {
    return false;
  }
}

// An iOS browser tab shows a step back itself (its edge swipe slides the
// pages): the page then swaps views without sliding them again.
const systemShows = () => "standalone" in navigator && !ownsEdge();

// edgeTouched notes that a touch from the left edge was the system's: it
// ended without the page taking it where the system owns the edge, or the
// system took it from the page (taken: a touchcancel, as an iOS home-screen
// page's own swipe back may do). The next step the page did not make, if it
// comes soon, was the system's and shown by it; after a taken touch it comes
// when the finger lifts, which may be a while.
export function edgeTouched(taken = false) {
  edgeUntil = performance.now() + (taken ? SYSTEM_SWIPE_MS : SYSTEM_EDGE_MS);
}

// --- history ---------------------------------------------------------------------

// start takes over the page's navigation. h has:
//   changed()      the address changed: render it
//   isList(hash)   whether an address is the list's
//   listKey()      the node and host whose list the page shows ("" when there is none)
//   paintList(el)  builds that list into a layer from what the cache has
//   reduced()      whether motion is reduced
//   again(a)       a link to the address already on show was tapped
//   recovered(why) a blank or stuck stack was put back, or this document
//                  took a history slot another document left (why: blank | history | bfcache)
export function start(h) {
  hooks = h;
  stack = document.getElementById("stack");
  tabs = document.getElementById("tabs");
  scrim = document.createElement("div");
  scrim.className = "nav-scrim";
  scrim.hidden = true;
  scrim.setAttribute("aria-hidden", "true");
  const st = history.state;
  if (ours(st)) {
    entry = { d: st.d, n: st.n };
    if (hooks.isList(location.hash)) entry.d = 0;
  } else {
    // another document left this slot (reload, SW takeover, a killed
    // standalone page). Do not history.go into it.
    entry = { d: hooks.isList(location.hash) ? 0 : -1, n: valid(st) ? st.n : 0 };
    if (valid(st) && typeof hooks.recovered === "function") hooks.recovered("history");
  }
  remark();
  window.addEventListener("hashchange", onHash);
  window.addEventListener("pageshow", onShow);
  document.addEventListener("visibilitychange", onVisible);
  document.addEventListener("click", onClick);
  window.addEventListener("resize", syncPanes, { passive: true });
}

// announce tells the page of a change this module made with pushState or
// replaceState, which fire nothing: every listener of hashchange (a draft to
// save, a dialog to close, the camera to stop) hears it as it hears the
// browser's own.
function announce(how, dir, from) {
  announced = { how, dir };
  window.dispatchEvent(new HashChangeEvent("hashchange", { oldURL: from, newURL: location.href }));
}

// go navigates to an address of the page, and answers whether anything
// changed. how says who asked: "go" (a link or the page itself), "back" (the
// back control), "tab" (the tab bar, which swaps views), "swipe".
export function go(hash, how = "go") {
  if (!hooks) {
    location.hash = hash;
    return true;
  }
  const here = location.hash;
  if (pending) {
    // Let history land first, then honour the last explicit tab selection.
    if (how === "tab") pending.tab = hash;
    return true;
  }
  if (hash === here) return false;
  const from = location.href;
  if (hooks.isList(hash)) {
    if (hooks.isList(here)) {
      // the list under another spelling of its address
      history.replaceState(stamp(), "", hash);
      announce("replace", "none", from);
      return true;
    }
    if (entry.d > 0 && ours(history.state)) {
      // the list is below in this document: step back to it. The browser tells when it landed (onHash).
      pending = { how, timer: setTimeout(lost, TRAVERSE_MS) };
      history.go(-entry.d);
      return true;
    }
    // nothing of this page below (a reload, a link, a notification): the list takes this entry's place
    if (valid(history.state) && !ours(history.state) && typeof hooks.recovered === "function") hooks.recovered("history");
    entry = { d: 0, n: entry.n };
    history.replaceState(stamp(), "", hash);
    announce(how, "back", from);
    return true;
  }
  if (here === "#/notices" && hash.startsWith("#/notice/")) {
    entry = { d: entry.d < 0 ? -1 : entry.d + 1, n: entry.n + 1 };
    history.pushState({ ...stamp(), parent: here }, "", hash);
    announce(how, "forward", from);
    return true;
  }
  if (ours(history.state) && history.state.parent === "#/notices" && (hash === "#/notices" || how === "tab")) {
    pending = { how, parent: "#/notices", tab: hash, timer: setTimeout(lost, TRAVERSE_MS) };
    history.back();
    return true;
  }
  if (hooks.isList(here)) {
    entry = { d: 1, n: entry.n + 1 };
    history.pushState(stamp(), "", hash);
    announce(how, "forward", from);
    return true;
  }
  // from one page to another: the same entry, as far above the list as it was
  history.replaceState(stamp(), "", hash);
  announce("replace", "none", from);
  return true;
}

// lost: a step back did not land (the entries below were not what this page
// took them for). The list takes the place of the entry on show.
function lost() {
  const asked = pending;
  pending = null;
  if (!asked) return;
  if (!hooks.isList(location.hash)) {
    const from = location.href;
    entry = { d: 0, n: entry.n };
    history.replaceState(stamp(), "", asked.parent || HOME);
    announce(asked.how, "back", from);
  }
  if (asked.tab) go(asked.tab, "tab");
}

function onHash() {
  let nextTab;
  let now = announced;
  announced = null;
  if (!now) {
    // the browser moved: a step in the history, or an entry this module did not make (a typed address, a
    // notification's link), which then lies on top of the one before
    const asked = pending;
    if (asked) {
      nextTab = asked.tab;
      clearTimeout(asked.timer);
      pending = null;
    }
    if (asked && !ours(history.state) && !hooks.isList(location.hash)) {
      // history.go landed on another document's slot: take the list here
      const from = location.href;
      entry = { d: 0, n: entry.n };
      history.replaceState(stamp(), "", HOME);
      now = { how: asked.how, dir: "back" };
    } else {
      const st = history.state;
      const was = entry;
      let dir = "forward";
      if (ours(st)) {
        dir = st.n < was.n ? "back" : st.n > was.n ? "forward" : "none";
        entry = { d: st.d, n: st.n };
      } else if (valid(st)) {
        // another document's entry in this slot: never follow its d
        dir = "back";
        entry = { d: hooks.isList(location.hash) ? 0 : -1, n: was.n };
      } else entry = { d: was.d >= 0 ? was.d + 1 : -1, n: was.n + 1 };
      if (asked && !hooks.isList(location.hash) && asked.parent !== location.hash) {
        // the step back did not end on the list: the list takes this entry's place
        entry = { d: 0, n: entry.n };
        history.replaceState(stamp(), "", HOME);
        dir = "back";
      }
      now = { how: asked ? asked.how : "system", dir };
    }
  }
  if (hooks.isList(location.hash)) entry.d = 0;
  remark();
  intent = now;
  try {
    hooks.changed();
  } finally {
    intent = null;
  }
  remark(); // the page may have rewritten the entry (a pairing link taken out of the address)
  if (nextTab) go(nextTab, "tab");
}

// remark writes the entry's state into the history. The list has one
// address, HOME: a list entry whose address has none (the page opened at /,
// or a pairing link was taken out of it) is given it, so every way back to
// the list lands on the address its links name.
function remark() {
  const st = history.state;
  if (entry.d === 0 && !location.hash) history.replaceState(stamp(), "", HOME);
  else if (!ours(st) || st.d !== entry.d || st.n !== entry.n) history.replaceState(stamp(), "");
}

function onShow(e) {
  recover(e && e.persisted ? "bfcache" : "blank");
}

function onVisible() {
  if (document.visibilityState === "visible") recover("blank");
}

// isBlank is a stack with nothing the person can see: no #view, it is
// hidden, it has no size, or a leftover transform has it off screen.
function isBlank() {
  const v = top();
  if (!v || v.hidden) return true;
  const r = v.getBoundingClientRect();
  if (r.width < 8 || r.height < 8) return true;
  const t = getComputedStyle(v).transform;
  if (t && t !== "none") {
    try {
      const m = typeof DOMMatrixReadOnly === "function" ? new DOMMatrixReadOnly(t) : typeof DOMMatrix === "function" ? new DOMMatrix(t) : null;
      const w = stack && stack.clientWidth ? stack.clientWidth : r.width;
      if (m && Math.abs(m.m41) > w * 0.5) return true;
    } catch { /* a transform we cannot read is not treated as off screen */ }
  }
  return false;
}

// recover puts a visible view back after bfcache, freeze, or a stuck
// transition. why is a fixed word for client.metrics (blank | bfcache).
function recover(why) {
  if (!stack || !hooks) return false;
  const stuck = !!(stack.dataset.nav && !moving && !pending);
  const blank = isBlank();
  let v = top();
  const noPage = !v || !v.dataset.page;
  // an in-flight move is not a blank stack: settling it here aborts a
  // pairing slide and can leave the list on show.
  if (moving || pending) return false;
  if (!stuck && !blank && !noPage) return false;
  settle();
  delete stack.dataset.nav;
  stack.removeAttribute("data-over");
  if (scrim) {
    scrim.hidden = true;
    scrim.style.opacity = "";
    if (scrim.parentNode === stack) scrim.remove();
  }
  if (tabs) {
    tabs.style.transform = "";
    tabs.hidden = bare;
  }
  v = top();
  const layers = [...stack.querySelectorAll(":scope > .view")];
  let created = false;
  if (!v && layers.length) {
    v = layers[layers.length - 1];
    v.id = "view";
  }
  if (!v) {
    v = layer();
    v.id = "view";
    stack.append(v);
    created = true;
  }
  v.hidden = false;
  v.inert = false;
  v.style.transform = "";
  v.style.opacity = "";
  v.removeAttribute("data-role");
  for (const el of stack.querySelectorAll(":scope > .view")) {
    if (el === v) continue;
    if (wide() && kept && el === kept.el) continue;
    el.hidden = true;
    el.inert = true;
    el.style.transform = "";
    el.style.opacity = "";
    el.removeAttribute("data-role");
  }
  const keep = (el) => el === v || (kept && el === kept.el);
  const all = [...stack.querySelectorAll(":scope > .view")];
  for (let i = 0; all.length > MAX_VIEWS && i < all.length; ) {
    if (keep(all[i])) {
      i += 1;
      continue;
    }
    all[i].remove();
    all.splice(i, 1);
  }
  if (typeof hooks.recovered === "function") hooks.recovered(why === "bfcache" ? "bfcache" : why === "history" ? "history" : "blank");
  syncPanes();
  if (created || !v.dataset.page) hooks.changed();
  return true;
}

// In-page links go through go(): it decides between a new entry, the same
// entry and a step back.
function onClick(e) {
  if (e.defaultPrevented || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
  const a = e.target instanceof Element ? e.target.closest("a[href]") : null;
  if (!a || a.target === "_blank") return;
  const href = a.getAttribute("href");
  if (!href || !href.startsWith("#") || href.startsWith("#pair=")) return;
  e.preventDefault();
  const how = a.closest("#tabs") || a.classList.contains("brand") ? "tab" : a.classList.contains("back") ? "back" : "go";
  if (!go(href, how)) hooks.again?.(a);
}

// --- layers ----------------------------------------------------------------------

function layer() {
  const el = document.createElement("main");
  el.className = "view";
  el.tabIndex = -1;
  return el;
}

function dropKept() {
  if (!kept) return;
  kept.el.remove();
  kept = null;
  stack?.removeAttribute("data-sidebar");
}

// under answers the list's layer beneath the page on show, shown: the one
// kept when the list was left, at the place it was left at, or one painted
// now from the cache.
function under(key) {
  if (kept && kept.key === key) {
    kept.el.hidden = false;
    kept.el.inert = true;
    if (wide()) kept.top = kept.el.scrollTop;
    else if (kept.el.scrollTop !== kept.top) kept.el.scrollTop = kept.top;
    return kept.el;
  }
  dropKept();
  const el = layer();
  el.dataset.page = "list";
  el.inert = true;
  el.setAttribute("aria-hidden", "true");
  stack.insertBefore(el, top());
  hooks.paintList(el);
  kept = { el, key, top: 0 };
  return el;
}

// promote makes the list beneath the view on show.
function promote(leaving, list) {
  leaving.removeAttribute("id");
  leaving.inert = true;
  delete leaving.dataset.pane;
  list.id = "view";
  list.inert = false;
  list.hidden = false;
  delete list.dataset.pane;
  list.removeAttribute("aria-hidden");
  kept = null;
}

// show puts the layer for a page on show, before app.js renders it. page is
// the kind of view (list, conversation, confirm, new, approvals, tools, pair, error);
// o.key is the node and host whose list the page shows, o.bare whether the
// page goes without the tab bar. It answers {kept, moved}: kept when the
// view on show is now a list that already stands (app.js then reads it again
// in place and builds nothing), moved when the change is being shown by a
// transition.
export function show(page, o = {}) {
  const now = intent || { how: "render", dir: "none" };
  const key = o.key || "";
  // a swipe that was let go past the mark is already on its way to the list: it is not cut short
  const swiped = moving && moving.kind === "swipe" && moving.done && !moving.arrived && page === "list" ? moving : null;
  if (!swiped) settle();
  const el = top();
  const from = el.dataset.page || "";
  let moved = false;
  let had = false;
  if (page === "list" && from && from !== "list") {
    const list = under(key);
    promote(el, list);
    bare = !!o.bare;
    if (swiped) {
      swiped.arrived = true;
      if (swiped.rested) swiped.finish();
      moved = true;
    } else moved = play("pop", el, list, now, page);
    had = true;
  } else if (page !== "list" && from === "list") {
    if (wide()) {
      kept = { el, key, top: el.scrollTop };
      el.removeAttribute("id");
      el.inert = false;
      el.hidden = false;
      el.removeAttribute("aria-hidden");
      el.dataset.pane = "sidebar";
    } else {
      dropKept();
      kept = { el, key, top: el.scrollTop };
      el.removeAttribute("id");
      el.inert = true;
      el.setAttribute("aria-hidden", "true");
    }
    const fresh = layer();
    fresh.id = "view";
    if (wide()) fresh.dataset.pane = "main";
    bare = !!o.bare;
    fresh.toggleAttribute("data-bare", bare);
    stack.append(fresh);
    moved = wide() ? false : play("push", fresh, el, now, page);
  } else if (page !== "list" && !from && wide() && key) {
    const placeholder = el;
    const list = under(key);
    list.hidden = false;
    list.inert = false;
    list.removeAttribute("aria-hidden");
    list.dataset.pane = "sidebar";
    placeholder?.remove();
    const fresh = layer();
    fresh.id = "view";
    fresh.dataset.pane = "main";
    bare = !!o.bare;
    fresh.toggleAttribute("data-bare", bare);
    stack.append(fresh);
  } else {
    bare = !!o.bare;
    tabs.hidden = bare;
  }
  top().toggleAttribute("data-bare", bare);
  syncPanes();
  return { kept: had, moved };
}

export function listView() {
  return wide() && kept ? kept.el : null;
}

export function setListKey(key) {
  if (kept) kept.key = key;
}

// --- transitions -------------------------------------------------------------------

// A move is described by p: 0 with the moving layer in place over what lies
// beneath, 1 with it off to the right. A page enters from 1 to 0 and leaves
// from 0 to 1; a finger sets p directly.
const slideAt = (p) => `translate3d(${p * 100}%,0,0)`;
const underAt = (p) => `translate3d(${-SHIFT * (1 - p) * 100}%,0,0)`;

// parts is what a move moves: the layer on top, the one beneath, and the tab
// bar when the layer on top goes without it (the bar then shows beneath it,
// with the list). fade: reduced motion, where nothing slides.
function parts(mv, un) {
  const over = mv.hasAttribute("data-bare");
  return { mv, un, over, fade: hooks.reduced(), tabs: over ? tabs : null };
}

function pose(t, p) {
  if (t.fade) {
    t.mv.style.opacity = String(1 - Math.min(1, Math.max(0, p)));
    return;
  }
  t.mv.style.transform = slideAt(p);
  t.un.style.transform = underAt(p);
  const vis = Math.min(1, Math.max(0, p));
  scrim.style.opacity = String(DIM * (1 - vis));
  if (t.tabs) t.tabs.style.transform = underAt(vis);
}

function liveP(t) {
  if (t.fade) {
    const o = parseFloat(getComputedStyle(t.mv).opacity);
    return Number.isFinite(o) ? 1 - o : 0;
  }
  const w = stack.clientWidth || 1;
  return liveTx(t.mv).x / w;
}

function stage(kind, t) {
  stack.dataset.nav = kind;
  stack.toggleAttribute("data-over", t.over);
  t.mv.dataset.role = "moving";
  t.un.dataset.role = "under";
  t.un.hidden = false;
  scrim.hidden = t.fade;
  stack.insertBefore(scrim, t.mv);
  if (t.over) tabs.hidden = false;
}

function unstage(t) {
  delete stack.dataset.nav;
  stack.removeAttribute("data-over");
  for (const e of [t.mv, t.un]) {
    delete e.dataset.role;
    e.style.transform = "";
    e.style.opacity = "";
  }
  scrim.hidden = true;
  scrim.style.opacity = "";
  scrim.remove();
  tabs.style.transform = "";
  tabs.hidden = bare && !(wide() && kept);
}

// run animates a move from p0 to p1 and answers its animations.
function run(t, p0, p1, ms, ease) {
  const o = { duration: ms, easing: ease, fill: "both" };
  if (t.fade) return [t.mv.animate([{ opacity: 1 - p0 }, { opacity: 1 - p1 }], o)];
  const list = [
    t.mv.animate([{ transform: slideAt(p0) }, { transform: slideAt(p1) }], o),
    t.un.animate([{ transform: underAt(p0) }, { transform: underAt(p1) }], o),
    scrim.animate([{ opacity: DIM * (1 - p0) }, { opacity: DIM * (1 - p1) }], o),
  ];
  if (t.tabs) list.push(t.tabs.animate([{ transform: underAt(p0) }, { transform: underAt(p1) }], o));
  return list;
}

// over calls done when every animation of a move has ended, or a moment
// after they should have (a page that was not on screen meanwhile).
function over(anims, ms, done) {
  const timer = setTimeout(done, ms + 400);
  Promise.all(anims.map((a) => a.finished)).then(
    () => {
      clearTimeout(timer);
      done();
    },
    () => clearTimeout(timer),
  );
}

// lookOf is how a change of view is shown: "slide", "fade" (reduced motion)
// or "none" (the views swap). Entering a conversation, a confirmation or
// pairing slides; the tab pages swap, as a tab bar does. Every way back to
// the list slides, except by the tab bar, and except a step the system has
// shown itself.
function lookOf(kind, now, page) {
  if (wide()) return "none";
  const how = now.how;
  const slides = kind === "push" ? SLIDES_IN.has(page) && (how === "go" || how === "system") : how === "go" || how === "back" || how === "system";
  if (!slides) return "none";
  if (how === "system" && (systemShows() || performance.now() < edgeUntil)) {
    edgeUntil = -Infinity; // one touch of the system's makes one step
    return "none";
  }
  return hooks.reduced() ? "fade" : "slide";
}

// play shows a page entering over the list (push) or leaving it (pop), and
// answers whether anything moves. mv is the page's layer, un the list's.
function play(kind, mv, un, now, page) {
  const end = () => {
    if (kind === "push") un.hidden = !wide(); // the list rests beneath
    else mv.remove(); // the page that was left
  };
  if (lookOf(kind, now, page) === "none") {
    end();
    tabs.hidden = bare;
    return false;
  }
  const t = parts(mv, un);
  stage(kind, t);
  const [p0, p1] = kind === "push" ? [1, 0] : [0, 1];
  pose(t, p0);
  const ms = t.fade ? token("--motion-base", 150) : token("--nav-slide", 350);
  const anims = run(t, p0, p1, ms, easing());
  const me = (moving = {
    kind,
    grab() {
      if (moving !== me) return null;
      const p = liveP(t);
      pose(t, p);
      moving = null;
      for (const a of anims) a.cancel();
      return { t, p };
    },
    finish() {
      if (moving !== me) return;
      moving = null;
      for (const a of anims) a.cancel();
      unstage(t);
      end();
    },
  });
  over(anims, ms, () => me.finish());
  return true;
}

// settle ends whatever is moving at once, where it was going.
function settle() {
  if (moving) moving.finish();
}

// swipe begins a move led by a finger: the page on show follows it to the
// right and the list shows beneath. It answers null when there is nothing
// to go back to or something moves already; else a handle with the width
// the move spans, move(x) for where the finger is (px from where it took
// over) and end(done, v) for letting go: done goes back, as a tap on the
// back control would, from where the finger left the page and at least as
// fast as it moved (v, px/ms); otherwise the page springs back.
export function swipe() {
  if (!hooks || pending) return null;
  if (stack && stack.dataset.nav && !moving) return null;
  if (!moving && ours(history.state) && history.state.parent === "#/notices") {
    const detail = top();
    const width = stack.clientWidth || 1;
    return {
      width,
      move(distance) {
        if (!hooks.reduced()) detail.style.translate = `${rubber(Math.max(0, distance), width)}px`;
      },
      end(done) {
        detail.style.translate = "";
        if (done && detail === top() && history.state?.parent === "#/notices") go("#/notices", "swipe");
      },
    };
  }
  let grabbed = null;
  if (moving) {
    if (!moving.grab) return null;
    grabbed = moving.grab();
    if (!grabbed) return null;
  }
  const mv = top();
  const page = mv ? mv.dataset.page : "";
  if (!page || page === "list") {
    if (grabbed) {
      unstage(grabbed.t);
    }
    return null;
  }
  const key = hooks.listKey();
  if (!key) {
    if (grabbed) unstage(grabbed.t);
    return null;
  }
  const un = grabbed ? grabbed.t.un : under(key);
  const t = grabbed ? grabbed.t : parts(mv, un);
  const width = stack.clientWidth || 1;
  if (grabbed) stack.dataset.nav = "swipe";
  else stage("swipe", t);
  let p = grabbed ? grabbed.p : 0;
  let anims = [];
  pose(t, p);
  const me = (moving = {
    kind: "swipe",
    done: false, // let go past the mark: the page goes back
    arrived: false, // the history has landed on the list
    rested: false, // the move has ended
    grab() {
      if (moving !== me) return null;
      const cur = me.released ? liveP(t) : p;
      pose(t, cur);
      moving = null;
      for (const a of anims) a.cancel();
      return { t, p: cur };
    },
    finish() {
      if (moving !== me) return;
      moving = null;
      for (const a of anims) a.cancel();
      unstage(t);
      if (!me.done) {
        un.hidden = !wide(); // the page stays: the list rests beneath again
        return;
      }
      if (!me.arrived) promote(mv, un); // cut short before the history landed
      mv.remove();
    },
  });
  return {
    width,
    move(x) {
      if (moving !== me || me.released) return;
      if (t.fade) p = Math.min(1, Math.max(0, x / width));
      else if (x < 0) p = -rubber(-x, width) / width;
      else if (x > width) p = 1 + rubber(x - width, width) / width;
      else p = x / width;
      pose(t, p);
    },
    end(done, v = 0) {
      if (moving !== me || me.released) return;
      me.released = true;
      me.done = !!done;
      const to = done ? 1 : 0;
      const full = t.fade ? token("--motion-base", 150) : token("--nav-slide", 350);
      const ms = t.fade ? full : Math.max(120, Math.min(full, (Math.abs(to - p) * width) / Math.max(Math.abs(v), width / full)));
      anims = run(t, p, to, ms, easing());
      over(anims, ms, () => {
        me.rested = true;
        if (!me.done || me.arrived) me.finish();
      });
      if (done) {
        mv.inert = true;
        go(HOME, "swipe");
      }
    },
  };
}

// --- where the reader was ----------------------------------------------------------

const places = new Map(); // key -> a place in a conversation (placeIn), with when it was noted
const AT_END = 48; // px from the end of a thread within which a reader is at its newest line

// atEnd reports whether a scroller shows its end.
export const atEnd = (scroller) => scroller.scrollHeight - scroller.scrollTop - scroller.clientHeight < AT_END;

// A block is known again by how its text begins: a repaint makes new
// elements of the same messages.
const sigOf = (block) => (block.textContent || "").replace(/\s+/g, " ").trim().slice(0, 240);

// placeIn is where a reader is in a scroller of blocks (a thread's messages):
// the first block that shows at its top (how its text begins, how many blocks
// follow it, how far its top is above the scroller's) and how the last block
// begins. null when he is at the end: there is nothing to keep then.
export function placeIn(scroller, blocks) {
  if (!scroller || !blocks.length || atEnd(scroller)) return null;
  const top = scroller.getBoundingClientRect().top;
  const i = blocks.findIndex((b) => b.getBoundingClientRect().bottom > top);
  if (i < 0) return null;
  return { sig: sigOf(blocks[i]), fromEnd: blocks.length - 1 - i, by: top - blocks[i].getBoundingClientRect().top, last: sigOf(blocks[blocks.length - 1]) };
}

// goTo scrolls a scroller back to a place among its blocks. It answers null
// when the block is not there (it was older than what is painted, say), else
// {newer}: whether blocks came after the last one the reader had.
export function goTo(scroller, blocks, place) {
  if (!scroller || !place || !blocks.length) return null;
  const sigs = blocks.map(sigOf);
  const last = sigs.lastIndexOf(place.last);
  const want = (last >= 0 ? last : sigs.length - 1) - place.fromEnd;
  let i = sigs[want] === place.sig ? want : -1;
  if (i < 0) {
    // the block with that text nearest to where it was
    let best = Infinity;
    sigs.forEach((s, j) => {
      if (s === place.sig && Math.abs(j - want) < best) {
        best = Math.abs(j - want);
        i = j;
      }
    });
  }
  if (i < 0) return null;
  scroller.scrollTop += blocks[i].getBoundingClientRect().top - scroller.getBoundingClientRect().top + place.by;
  return { newer: last >= 0 && last < sigs.length - 1 };
}

// remember keeps where the reader was in a conversation (null: at its
// newest, nothing to keep); recall answers it while it is still fresh. A few
// are kept, for a few minutes.
export function remember(key, place) {
  places.delete(key);
  if (!place) return;
  places.set(key, { ...place, at: Date.now() });
  while (places.size > READ_KEEP) places.delete(places.keys().next().value);
}

export function recall(key) {
  const place = places.get(key);
  if (!place) return null;
  if (Date.now() - place.at > READ_MS) {
    places.delete(key);
    return null;
  }
  return place;
}
