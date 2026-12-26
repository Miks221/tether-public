// The touch gestures a phone user expects of the page:
//
//   - a swipe from the left edge goes back, the page following the finger
//     (nav.js moves the views; here is only the finger),
//   - a sideways swipe on the list moves to the next host tab, or the
//     previous one,
//   - a swipe to the left in a conversation steps back one level: from a
//     side chat or a subagent to its parent, and from a conversation to
//     the list,
//   - a sheet (any dialog.local-dialog) is dragged down by its header to
//     dismiss it, or by its content when that stands at its top,
//   - a pull down on the list at its top refreshes it,
//   - a drag down on a conversation's messages puts the keyboard away,
//   - a tap on the title of the view brings it home (nav.js's again does the
//     same for a link to the address on show: the brand, the list's tab).
//
// One passive touchstart listener on the document looks at where a touch
// begins and names the drags it could become; move, end and cancel are then
// heard on the touch's own target for as long as it lasts, so a page that
// is not touched pays nothing. The direction is read once, after the finger
// has travelled a little, and does not change after: a touch that turned
// out to scroll is left to the browser for good, and one that became a drag
// stays a drag. Only a drag that must keep the browser from scrolling under
// it (the edge swipe, a sheet) may cancel its moves; the others only watch.
// A touch that became a drag never ends as a tap: the click the browser may
// still make of it is dropped.
//
// Nothing here lays the page out while a finger moves: positions are read
// when a touch begins or is taken, and a move writes transform and opacity
// only.

import { uiIcon } from "./dom.js";
import * as nav from "./nav.js";
import { spring } from "./motion.js";

export const EDGE = 24; // px from the left edge within which a swipe back begins
export const SLOP = 10; // px a finger travels before its direction is read
const FINE_SLOP = 24; // mouse/pen in a tab: sloppy clicks must not become a drag
const LEAN = 1.2; // a drag goes one way when it went this many times further that way than across
const HOLD_MS = 500; // a finger that rested this long before it moved is a long press (a selection), not a drag
const DONE = 1 / 3; // let go past this part of the way, a move completes
const FLICK = 0.5; // or at this speed along its way, px/ms
const SPEED_MS = 100; // the speed is that of the last tenth of a second
const CLICK_MS = 400; // how long after a drag ends its click may still come
const PULL_AT = 64; // px the refresh mark comes down before letting go refreshes
const PULL_MAX = 96;
const PULL_GIVE = 0.5; // the mark comes down half as far as the finger
const PULL_REST = 40; // px the mark stands above the list's top edge while it is not pulled

let hooks = {
  refresh() {}, // refreshes the list that stands; a promise that settles when it is done
  away: () => false, // whether the node on show is not connected
  held: () => false, // says the page's one calm line when it is not, and answers whether it said it
  reduced: () => false, // whether motion is reduced
  home() {}, // brings the view on show home: the list to its top, a conversation to its newest line
  shiftList() {
    return false;
  }, // moves the list one host tab: 1 toward the later tabs, -1 toward 最近
  popLevel() {
    return false;
  }, // leaves a side chat or a subagent for its parent, or a conversation for the list
};
let menuOpen = false; // a menu of the page was open when the finger came down
let dropUntil = 0; // clicks before this time (performance.now) belong to a drag and are dropped

// goes is the rule for letting go: a move that covered at of span px at v
// px/ms completes when it is flicked on, or is past the mark and not flicked
// back.
export function goes(at, v, span) {
  return v >= FLICK || (at >= span * DONE && v > -FLICK);
}

export function start(h) {
  hooks = { ...hooks, ...h };
  // before the page's own listeners close a menu on this very touch
  document.addEventListener(
    "pointerdown",
    () => {
      menuOpen = !!document.querySelector("#node-menu:not([hidden])");
    },
    true,
  );
  document.addEventListener("touchstart", onStart, { capture: true, passive: true });
  document.addEventListener("pointerdown", onPointer, { capture: true });
  window.addEventListener(
    "click",
    (e) => {
      // a click that belongs to a drag (finger, mouse or pen) is dropped; a key's (pointerType "") is not
      if (performance.now() >= dropUntil) return;
      if (e.pointerType === "") return;
      dropUntil = 0;
      e.preventDefault();
      e.stopImmediatePropagation();
    },
    true,
  );
  document.addEventListener("click", (e) => {
    if (e.defaultPrevented || !(e.target instanceof Element)) return;
    if (e.target.closest("#view :is(.conv-title, h1)")) hooks.home();
  });
}

// couldAt names the drags a pointer at (x, y) on target may become.
// fine: a mouse or pen. In a browser tab those do not start a list swipe,
// a pull to refresh, or a level-back: a sloppy click must stay a click.
function couldAt(target, x, y, fine) {
  if (target.closest("#attention") || target.closest(".queue-grip")) return { could: [], edge: false, sheet: null };
  const atEdge = x <= EDGE;
  const could = [];
  const sheet = target.closest("dialog.local-dialog[open]");
  const modal = document.querySelector("dialog[open]");
  if (sheet) {
    if (!fine && grips(sheet, target, x, y)) could.push(sheetDrag(sheet));
  } else if (!modal && !menuOpen) {
    const view = document.getElementById("view");
    const page = view ? view.dataset.page : "";
    if (atEdge && page && page !== "list" && nav.ownsEdge() && !scrolledSideways(target)) could.push(edgeSwipe());
    if (view && view.contains(target) && !target.closest("textarea, input, select, [contenteditable='true']")) {
      if (page === "list") {
        if (!fine) {
          if (view.scrollTop <= 0 && !target.closest("#list-hosts")) could.push(pullRefresh(view));
          could.push(listSwipe(view, target, "left"));
          could.push(listSwipe(view, target, "right"));
        }
      } else if (page === "notices") {
        if (!fine && view.scrollTop <= 0) could.push(pullRefresh(view));
      } else if (page === "conversation") {
        if (!fine) {
          const away = keyboardAway(view, target);
          if (away) could.push(away);
          if (!target.closest("[data-swipe-own]")) could.push(levelBack(target));
        }
      }
    }
  }
  return { could, edge: atEdge && !sheet && !modal, sheet };
}

// onStart names what a touch could become, from where it begins.
function onStart(e) {
  dropUntil = 0;
  if (e.touches.length !== 1) return;
  const t = e.changedTouches[0];
  const target = e.target instanceof Element ? e.target : null;
  if (!target) return;
  const found = couldAt(target, t.clientX, t.clientY, false);
  if (found.could.length || found.edge) follow(e, found.could, found.edge);
}

// onPointer is the same recogniser for a mouse or a pen. Touch stays on
// touchstart so a phone does not hear both.
function onPointer(e) {
  if (e.pointerType === "touch" || e.button !== 0) return;
  dropUntil = 0;
  const target = e.target instanceof Element ? e.target : null;
  if (!target) return;
  const found = couldAt(target, e.clientX, e.clientY, true);
  // in a browser tab the left edge is the system's: do not follow a mouse
  // or pen there with an empty could-list, or a sloppy click is captured.
  if (found.could.length || (found.edge && nav.ownsEdge())) followPointer(e, found.could, found.edge);
}

// follow hears the touch that began with start until it ends. could is the
// drags it may become, each {dir: "left" | "right" | "down", block, take()}: take
// answers the drag's {move(d), end({at, v, cancelled})} or null. d and at
// are px along the drag's way since it was taken, v its speed in px/ms.
// edge: the touch began at the left edge. The system took it if it ends in
// a touchcancel (the page's drag springs back); where the system owns the
// edge, it also had one the page did not take. Either way nav.js is told.
function follow(start, could, edge) {
  const first = start.changedTouches[0];
  const id = first.identifier;
  const target = start.target;
  const x0 = first.clientX;
  const y0 = first.clientY;
  const t0 = start.timeStamp;
  let drag = null; // what the touch became
  let block = false;
  let sideways = false;
  let sign = 1; // left is measured back along x, so letting go still reads a positive distance
  let from = 0;
  let at = 0;
  let left = false; // it turned out to be no drag of the page's
  const trail = []; // where the drag was lately, and when
  const mine = (list) => {
    for (const t of list) if (t.identifier === id) return t;
    return null;
  };
  const speed = (now) => {
    const last = trail[trail.length - 1];
    if (trail.length < 2 || now - last.t > SPEED_MS) return 0; // the finger rested before it let go
    let i = trail.length - 2;
    while (i > 0 && last.t - trail[i].t < SPEED_MS) i -= 1;
    return last.t > trail[i].t ? (last.at - trail[i].at) / (last.t - trail[i].t) : 0;
  };
  const stop = () => {
    target.removeEventListener("touchmove", move);
    target.removeEventListener("touchend", end);
    target.removeEventListener("touchcancel", cancel);
  };
  const over = (e, cancelled) => {
    stop();
    if (drag) {
      dropUntil = performance.now() + CLICK_MS;
      drag.end({ at, v: speed(e.timeStamp), cancelled });
    }
    const taken = e.type === "touchcancel"; // a second finger ends the touch too, but that is the page's doing
    if (edge && (taken || (!drag && !nav.ownsEdge()))) nav.edgeTouched(taken);
  };
  const move = (e) => {
    const t = mine(e.changedTouches);
    if (!t) return;
    if (e.touches.length > 1) {
      over(e, true); // a second finger: no drag
      return;
    }
    if (!drag) {
      const dx = t.clientX - x0;
      const dy = t.clientY - y0;
      if (left || Math.hypot(dx, dy) < SLOP) return;
      const ax = Math.abs(dx);
      const ay = Math.abs(dy);
      const dir = dx > ay * LEAN ? "right" : -dx > ay * LEAN ? "left" : dy > ax * LEAN ? "down" : "";
      if (dir && e.timeStamp - t0 < HOLD_MS) {
        for (const c of could) {
          if (c.dir !== dir) continue;
          drag = c.take();
          if (drag) {
            block = !!c.block;
            break;
          }
        }
      }
      if (!drag) {
        left = true;
        if (edge) target.removeEventListener("touchmove", move); // only how it ends is still of interest
        else stop();
        return;
      }
      sideways = dir === "right" || dir === "left";
      sign = dir === "left" ? -1 : 1;
      from = sideways ? t.clientX : t.clientY;
      dropUntil = Infinity;
    }
    if (block && e.cancelable) e.preventDefault();
    at = sign * ((sideways ? t.clientX : t.clientY) - from);
    trail.push({ at, t: e.timeStamp });
    if (trail.length > 16) trail.shift();
    drag.move(at);
  };
  const end = (e) => {
    if (mine(e.changedTouches)) over(e, false);
  };
  const cancel = (e) => {
    if (mine(e.changedTouches)) over(e, true);
  };
  target.addEventListener("touchmove", move, { passive: !could.some((c) => c.block) });
  target.addEventListener("touchend", end, { passive: true });
  target.addEventListener("touchcancel", cancel, { passive: true });
}

function followPointer(start, could, edge) {
  const id = start.pointerId;
  const target = start.target;
  const x0 = start.clientX;
  const y0 = start.clientY;
  const t0 = start.timeStamp;
  let drag = null;
  let block = false;
  let sideways = false;
  let sign = 1;
  let from = 0;
  let at = 0;
  let left = false;
  const trail = [];
  const speed = (now) => {
    const last = trail[trail.length - 1];
    if (trail.length < 2 || now - last.t > SPEED_MS) return 0;
    let i = trail.length - 2;
    while (i > 0 && last.t - trail[i].t < SPEED_MS) i -= 1;
    return last.t > trail[i].t ? (last.at - trail[i].at) / (last.t - trail[i].t) : 0;
  };
  const stop = () => {
    document.removeEventListener("pointermove", move, true);
    document.removeEventListener("pointerup", end, true);
    document.removeEventListener("pointercancel", cancel, true);
  };
  const over = (e, cancelled) => {
    stop();
    if (drag) {
      dropUntil = performance.now() + CLICK_MS;
      drag.end({ at, v: speed(e.timeStamp), cancelled });
    }
    const taken = e.type === "pointercancel";
    if (edge && (taken || (!drag && !nav.ownsEdge()))) nav.edgeTouched(taken);
  };
  const move = (e) => {
    if (e.pointerId !== id) return;
    if (!drag) {
      const dx = e.clientX - x0;
      const dy = e.clientY - y0;
      if (left || Math.hypot(dx, dy) < FINE_SLOP) return;
      const ax = Math.abs(dx);
      const ay = Math.abs(dy);
      const dir = dx > ay * LEAN ? "right" : -dx > ay * LEAN ? "left" : dy > ax * LEAN ? "down" : "";
      if (dir && e.timeStamp - t0 < HOLD_MS) {
        for (const c of could) {
          if (c.dir !== dir) continue;
          drag = c.take();
          if (drag) {
            block = !!c.block;
            try {
              if (target.setPointerCapture) target.setPointerCapture(id);
            } catch {
              /* capture is best-effort */
            }
            break;
          }
        }
      }
      if (!drag) {
        left = true;
        if (edge) document.removeEventListener("pointermove", move, true);
        else stop();
        return;
      }
      sideways = dir === "right" || dir === "left";
      sign = dir === "left" ? -1 : 1;
      from = sideways ? e.clientX : e.clientY;
      dropUntil = Infinity;
    }
    if (block && e.cancelable) e.preventDefault();
    at = sign * ((sideways ? e.clientX : e.clientY) - from);
    trail.push({ at, t: e.timeStamp });
    if (trail.length > 16) trail.shift();
    drag.move(at);
  };
  const end = (e) => {
    if (e.pointerId === id) over(e, false);
  };
  const cancel = (e) => {
    if (e.pointerId === id) over(e, true);
  };
  document.addEventListener("pointermove", move, { capture: true, passive: !could.some((c) => c.block) });
  document.addEventListener("pointerup", end, { capture: true, passive: true });
  document.addEventListener("pointercancel", cancel, { capture: true, passive: true });
}

// --- sideways moves ------------------------------------------------------------------

// canScroll reports whether target sits in something that still has room to
// scroll in dir, so a table or a code block keeps a sideways drag.
function canScroll(target, dir) {
  for (let e = target; e && e !== document.body; e = e.parentElement) {
    if (e.scrollWidth <= e.clientWidth + 1) continue;
    const ox = getComputedStyle(e).overflowX;
    if (ox !== "auto" && ox !== "scroll" && ox !== "overlay") continue;
    if (dir === "left" && e.scrollLeft + e.clientWidth < e.scrollWidth - 1) return true;
    if (dir === "right" && e.scrollLeft > 1) return true;
  }
  return false;
}

const LIST_SPAN = 96; // a list swipe completes past a third of this, or when flicked

// listSwipe moves the list one host tab. The list follows the finger a short
// way; letting go past the mark, or with a flick, asks the page to change
// tab, and the list then comes in from that side. At the first or last tab
// the list comes back.
function listSwipe(view, target, dir) {
  return {
    dir,
    block: true,
    take() {
      if (view.dataset.page !== "list" || canScroll(target, dir)) return null;
      const ul = document.getElementById("conv-list");
      if (!ul) return null;
      const step = dir === "left" ? 1 : -1;
      const toward = dir === "left" ? -1 : 1;
      const still = hooks.reduced();
      for (const a of ul.getAnimations ? ul.getAnimations() : []) a.cancel();
      const pose = (d) => {
        if (still) return;
        ul.style.transform = `translate3d(${toward * Math.min(48, Math.max(0, d))}px,0,0)`;
      };
      const release = () => {
        const from = ul.style.transform;
        ul.style.transform = "";
        if (still || !from || !ul.animate) return;
        const a = ul.animate([{ transform: from }, { transform: "none" }], { duration: 180, easing: ease(), fill: "both" });
        a.finished.then(() => a.cancel(), () => {});
      };
      return {
        move: pose,
        end({ at, v, cancelled }) {
          const done = !cancelled && goes(Math.max(0, at), v, LIST_SPAN);
          if (!done || !hooks.shiftList(step)) release();
          else ul.style.transform = "";
        },
      };
    },
  };
}

// levelBack steps out of a conversation on a swipe to the left: a side chat
// or a subagent returns to the conversation it belongs to, and that
// conversation returns to the list. A wide table that can still scroll
// keeps the drag.
function levelBack(target) {
  return {
    dir: "left",
    block: true,
    take() {
      const view = document.getElementById("view");
      if (!view || view.dataset.page !== "conversation" || canScroll(target, "left")) return null;
      const sel = window.getSelection();
      if (sel && !sel.isCollapsed) return null;
      const width = Math.max(1, view.clientWidth);
      return {
        move() {},
        end({ at, v, cancelled }) {
          if (!cancelled && goes(Math.max(0, at), v, width)) hooks.popLevel();
        },
      };
    },
  };
}

// --- the swipe back ----------------------------------------------------------------

// A touch inside something that is scrolled sideways (a code block, a
// table) belongs to it: the way back to its start comes first.
function scrolledSideways(target) {
  for (let e = target; e && e !== document.body; e = e.parentElement) if (e.scrollLeft > 0) return true;
  return false;
}

function edgeSwipe() {
  return {
    dir: "right",
    block: true,
    take() {
      const s = nav.swipe();
      if (!s) return null;
      return {
        move: (d) => s.move(d),
        end: ({ at, v, cancelled }) => s.end(!cancelled && goes(at, v, s.width), v),
      };
    },
  };
}

// --- sheets --------------------------------------------------------------------------

// grips says whether a touch at (x, y) on target may drag a sheet: on its
// header (its first block) always; on its content only where that stands at
// its top, so a list in a sheet still scrolls. A touch on the backdrop is
// not on the sheet: a tap there closes it, a drag there does nothing.
function grips(dialog, target, x, y) {
  const box = dialog.getBoundingClientRect();
  if (x < box.left || x > box.right || y < box.top || y > box.bottom) return false;
  const head = dialog.firstElementChild;
  if (head && y <= head.getBoundingClientRect().bottom) return true;
  for (let e = target; e && e !== dialog; e = e.parentElement) if (e.scrollTop > 0) return false;
  return dialog.scrollTop <= 0;
}

const ease = () => spring("--spring-nav");
const ms = (name, fallback) => {
  const v = parseFloat(getComputedStyle(document.documentElement).getPropertyValue(name));
  return Number.isFinite(v) && v > 0 ? v : fallback;
};

// sheetDrag: the sheet follows the finger down and its backdrop fades with
// it (--sheet-fade, which the backdrop's opacity reads). Let go past a third
// of its height or flicked down, it leaves and is closed the way Escape
// closes it; otherwise it comes back. With reduced motion the sheet stays
// where it is and only the backdrop tells.
function sheetDrag(dialog) {
  return {
    dir: "down",
    block: true,
    take() {
      if (dialog.dataset.closing) return null;
      const r = dialog.getBoundingClientRect();
      const span = Math.max(1, window.innerHeight - r.top); // how far down it is off the screen
      const still = hooks.reduced();
      let y = 0;
      const pose = () => {
        if (!still) dialog.style.transform = `translate3d(0,${y}px,0)`;
        dialog.style.setProperty("--sheet-fade", String(1 - Math.min(1, y / span)));
      };
      const clear = () => {
        dialog.style.transform = "";
        dialog.style.removeProperty("--sheet-fade");
      };
      dialog.dataset.drag = "";
      return {
        move(d) {
          y = Math.max(0, d);
          pose();
        },
        end({ at, v, cancelled }) {
          const done = !cancelled && goes(Math.max(0, at), v, r.height);
          const to = done ? span : 0;
          const rest = () => {
            if (!done) {
              clear();
              return;
            }
            dialog.addEventListener("close", clear, { once: true });
            dismiss(dialog);
            if (dialog.open && !dialog.dataset.closing) clear(); // a sheet that would not go stays
          };
          delete dialog.dataset.drag; // the backdrop goes the rest of the way by its own transition
          dialog.style.setProperty("--sheet-fade", done ? "0" : "1");
          if (still || !dialog.animate) {
            rest();
            return;
          }
          const full = ms("--nav-slide", 350);
          const time = Math.max(120, Math.min(full, Math.abs(to - y) / Math.max(Math.abs(v), span / full)));
          const a = dialog.animate([{ transform: `translate3d(0,${y}px,0)` }, { transform: `translate3d(0,${to}px,0)` }], { duration: time, easing: ease(), fill: "both" });
          dialog.style.transform = `translate3d(0,${to}px,0)`;
          a.finished.then(
            () => {
              a.cancel();
              rest();
            },
            () => {},
          );
        },
      };
    },
  };
}

// dismiss closes a sheet its own way: the cancel that Escape sends, which
// every sheet of the page answers by closing itself.
function dismiss(dialog) {
  if (dialog.dispatchEvent(new Event("cancel", { cancelable: true })) && dialog.open) dialog.close("cancel");
}

// --- pull to refresh -------------------------------------------------------------------

let mark = null; // the refresh mark, made at the first pull and kept

function pullMark() {
  if (!mark) {
    mark = document.createElement("div");
    mark.className = "pull-mark";
    mark.setAttribute("aria-hidden", "true");
    mark.hidden = true;
    mark.append(uiIcon("refresh"));
    document.getElementById("stack").append(mark);
  }
  return mark;
}

// pullRefresh: on the list at its top, a drag down brings the page's
// refresh mark down with it (half as far as the finger); let go once the
// mark is all the way down, the list's own refresh runs, once, and the mark
// turns until it is done. While the node is not connected nothing is shown
// or asked: letting go says the page's one calm line.
function pullRefresh(view) {
  return {
    dir: "down",
    take() {
      if (view.scrollTop > 0) return null;
      const give = (d) => Math.min(PULL_MAX, Math.max(0, d) * PULL_GIVE);
      if (hooks.away()) {
        return {
          move() {},
          end({ at, cancelled }) {
            if (!cancelled && give(at) >= PULL_AT) hooks.held();
          },
        };
      }
      const m = pullMark();
      if (m.dataset.state === "loading") return null; // one refresh at a time
      const icon = m.firstElementChild;
      const still = hooks.reduced();
      for (const a of m.getAnimations ? m.getAnimations() : []) a.cancel();
      m.hidden = false;
      const pose = (y) => {
        m.style.transform = `translate3d(0,${(still ? PULL_AT : y) - PULL_REST}px,0)`;
        m.style.opacity = String(Math.min(1, y / PULL_AT));
        icon.style.transform = still ? "" : `rotate(${y * 3}deg)`;
        m.toggleAttribute("data-armed", y >= PULL_AT);
      };
      pose(0);
      const leave = () => {
        delete m.dataset.state;
        m.removeAttribute("data-armed");
        icon.style.transform = "";
        const gone = () => {
          m.hidden = true;
          m.style.transform = "";
          m.style.opacity = "";
        };
        if (still || !m.animate) {
          gone();
          return;
        }
        const a = m.animate([{ transform: m.style.transform, opacity: m.style.opacity || "1" }, { transform: `translate3d(0,${-PULL_REST}px,0)`, opacity: 0 }], { duration: ms("--motion-medium", 200), easing: ease(), fill: "both" });
        a.finished.then(
          () => {
            a.cancel();
            gone();
          },
          () => {},
        );
      };
      return {
        move(d) {
          pose(give(d)); // a finger that went back up past where it began pulls nothing
        },
        end({ at, cancelled }) {
          if (cancelled || give(at) < PULL_AT) {
            leave();
            return;
          }
          pose(PULL_AT);
          icon.style.transform = "";
          m.dataset.state = "loading";
          Promise.resolve()
            .then(() => hooks.refresh())
            .then(leave, leave);
        },
      };
    },
  };
}

// --- the keyboard ------------------------------------------------------------------------

// keyboardAway: while a field of the conversation has the focus (the
// keyboard is up), a drag down that begins on the messages takes the focus
// from it, and the keyboard goes, as in Messages. A touch that began in the
// field itself scrolls the field; a long press is a selection (follow does
// not take one); and while something is selected the drag may be moving the
// selection, so it is left alone.
function keyboardAway(view, target) {
  const field = document.activeElement;
  if (!(field instanceof HTMLTextAreaElement || field instanceof HTMLInputElement) || !view.contains(field)) return null;
  if (!target.closest(".conversation-scroll")) return null;
  const sel = window.getSelection();
  if (sel && !sel.isCollapsed) return null;
  return {
    dir: "down",
    take() {
      field.blur();
      return { move() {}, end() {} };
    },
  };
}
