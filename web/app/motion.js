// Shared motion helpers. New capabilities are feature-detected and fall back
// to the page's current behaviour: springs stay cubic-bezier until linear()
// is supported (CSS), View Transitions become an instant swap, FLIP and
// height motion no-op when element.animate is missing or motion is reduced.

export function reduced() {
  const m = document.documentElement.dataset.motion;
  if (m === "reduce") return true;
  if (m === "full") return false;
  return typeof window.matchMedia === "function" && window.matchMedia("(prefers-reduced-motion: reduce)").matches;
}

export function spring(name = "--spring-nav") {
  const s = getComputedStyle(document.documentElement);
  return (s.getPropertyValue(name) || s.getPropertyValue("--nav-ease") || "cubic-bezier(.32,.72,0,1)").trim();
}

export function ms(name, fallback) {
  const v = parseFloat(getComputedStyle(document.documentElement).getPropertyValue(name));
  return Number.isFinite(v) && v > 0 ? v : fallback;
}

// rubber is Apple's overscroll: the finger travels `over` px past an edge of
// width `dim`; the view follows less than that, never catching up.
export function rubber(over, dim, k = 0.55) {
  if (!over || dim <= 0) return 0;
  return (over * dim * k) / (dim + k * Math.abs(over));
}

export function liveTx(el) {
  if (!el) return { x: 0, y: 0 };
  const t = getComputedStyle(el).transform;
  if (!t || t === "none") return { x: 0, y: 0 };
  try {
    const m = new DOMMatrix(t);
    return { x: m.m41, y: m.m42 };
  } catch {
    return { x: 0, y: 0 };
  }
}

export function cancelAnims(el) {
  if (!el || !el.getAnimations) return;
  const list = el.getAnimations();
  for (let i = 0; i < list.length; i++) {
    try {
      list[i].cancel();
    } catch {
      /* already gone */
    }
  }
}

function canAnimate(el) {
  return !!(el && el.animate) && !reduced();
}

// play runs one WAAPI on el. Keys stay separate from other calls so tests
// that record the first keyframe's keys still see "transform" or "opacity".
export function play(el, frames, opts) {
  if (!canAnimate(el)) {
    if (opts && opts.onfinish) opts.onfinish();
    return null;
  }
  const a = el.animate(frames, {
    duration: opts && opts.duration != null ? opts.duration : ms("--motion-base", 150),
    easing: (opts && opts.easing) || spring(),
    fill: (opts && opts.fill) || "both",
  });
  const done = () => {
    try {
      a.cancel();
    } catch {
      /* already cancelled */
    }
    if (opts && opts.onfinish) opts.onfinish();
  };
  a.finished.then(done, () => {
    if (opts && opts.onfinish) opts.onfinish();
  });
  return a;
}

export function canVT() {
  return typeof document.startViewTransition === "function" && !reduced();
}

export function riseIn(nodes) {
  if (reduced() || !nodes || !nodes.length) return;
  const ease = spring("--spring-snappy");
  const dur = ms("--motion-base", 150);
  for (let i = 0; i < nodes.length; i++) {
    const el = nodes[i];
    if (!el || !el.animate) continue;
    el.animate([{ transform: "translate3d(0,8px,0)" }, { transform: "none" }], { duration: dur, easing: ease });
    el.animate([{ opacity: 0 }, { opacity: 1 }], { duration: dur, easing: ease });
  }
}

export function leaveOut(el, done) {
  if (!el) {
    if (done) done();
    return;
  }
  if (!canAnimate(el)) {
    if (done) done();
    return;
  }
  const ease = spring("--spring-snappy");
  const dur = ms("--motion-fast", 100);
  let left = 0;
  const once = () => {
    left += 1;
    if (left >= 2 && done) done();
  };
  const a = el.animate([{ transform: "none" }, { transform: "translate3d(0,6px,0)" }], { duration: dur, easing: ease, fill: "forwards" });
  const b = el.animate([{ opacity: 1 }, { opacity: 0 }], { duration: dur, easing: ease, fill: "forwards" });
  a.finished.then(once, once);
  b.finished.then(once, once);
}

export function popScale(el) {
  if (!canAnimate(el)) return;
  el.animate([{ transform: "scale(1)" }, { transform: "scale(1.08)" }, { transform: "scale(1)" }], {
    duration: ms("--motion-base", 150),
    easing: spring("--spring-snappy"),
  });
}

function keyOf(li) {
  return li.dataset.conversation || li.dataset.group || (li.dataset.host && li.classList.contains("software-group") ? "soft:" + li.dataset.host : "");
}

export function measureList(ul) {
  const map = new Map();
  if (!ul) return map;
  for (let i = 0; i < ul.children.length; i++) {
    const li = ul.children[i];
    const k = keyOf(li);
    if (!k || li.hidden) continue;
    map.set(k, li.getBoundingClientRect());
  }
  return map;
}

function listOnShow(ul) {
  const layer = ul && ul.closest(".view");
  return !!(layer && layer.id === "view" && !layer.hidden);
}

function dropLeaving(leaving) {
  if (!leaving) return;
  for (let i = 0; i < leaving.length; i++) leaving[i].remove();
}

// flipList moves reused rows from their previous box to the new one
// (transform only). New rows rise. Leaving rows scale away, then go.
// First paint, a hidden kept list, a nav in flight, or reduced motion: no-op
// (leaving rows are still removed so they do not linger).
export function flipList(ul, first, leaving) {
  if (!ul || !first || !first.size || reduced() || !listOnShow(ul)) {
    dropLeaving(leaving);
    return;
  }
  const stack = document.getElementById("stack");
  if (stack && stack.dataset.nav) {
    dropLeaving(leaving);
    return;
  }
  const ease = spring("--spring-snappy");
  const dur = ms("--motion-medium", 200);
  const rising = [];
  const moves = [];
  for (let i = 0; i < ul.children.length; i++) {
    const li = ul.children[i];
    if (leaving && leaving.indexOf(li) >= 0) continue;
    const k = keyOf(li);
    const a = k && first.get(k);
    if (!a) {
      if (k) rising.push(li);
      continue;
    }
    const b = li.getBoundingClientRect();
    const dx = a.left - b.left;
    const dy = a.top - b.top;
    if (Math.abs(dx) < 1 && Math.abs(dy) < 1) continue;
    if (!li.animate) continue;
    moves.push({ li, dx, dy });
  }
  if (rising.length) riseIn(rising);
  for (let i = 0; i < moves.length; i++) {
    const m = moves[i];
    m.li.animate([{ transform: "translate(" + m.dx + "px," + m.dy + "px)" }, { transform: "none" }], { duration: dur, easing: ease });
  }
  if (leaving) {
    for (let i = 0; i < leaving.length; i++) {
      const li = leaving[i];
      if (!li.animate) {
        li.remove();
        continue;
      }
      li.style.transformOrigin = "50% 0%";
      const a = li.animate([{ transform: "none" }, { transform: "scaleY(0)" }], { duration: ms("--motion-fast", 100), easing: ease, fill: "forwards" });
      const b = li.animate([{ opacity: 1 }, { opacity: 0 }], { duration: ms("--motion-fast", 100), easing: ease, fill: "forwards" });
      const gone = () => li.remove();
      Promise.all([a.finished, b.finished]).then(gone, gone);
    }
  }
  if (moves.length) {
    window.__listFlips = (window.__listFlips || 0) + moves.length;
    ul.dataset.flip = String((Number(ul.dataset.flip) || 0) + moves.length);
  }
}

export function heightOpen(el, from, to) {
  if (!canAnimate(el) || Math.abs(to - from) < 1) return;
  const prev = el.style.overflow;
  el.style.overflow = "hidden";
  const a = el.animate([{ height: from + "px" }, { height: to + "px" }], {
    duration: ms("--motion-base", 150),
    easing: spring("--spring-snappy"),
  });
  const clear = () => {
    el.style.overflow = prev;
    try {
      a.cancel();
    } catch {
      /* already cancelled */
    }
  };
  a.finished.then(clear, clear);
}

// zoomFrom FLIP-zooms el from the box of fromEl. Missing animate: the
// viewer is just shown. close() reverses toward fromEl if it is still on
// the page, else fades.
export function zoomFrom(el, fromEl, closing) {
  if (!canAnimate(el)) return null;
  const to = el.getBoundingClientRect();
  let dx = 0,
    dy = 0,
    sx = 0.92,
    sy = 0.92;
  if (fromEl && fromEl.isConnected) {
    const from = fromEl.getBoundingClientRect();
    if (from.width > 1 && from.height > 1 && to.width > 1 && to.height > 1) {
      dx = from.left + from.width / 2 - (to.left + to.width / 2);
      dy = from.top + from.height / 2 - (to.top + to.height / 2);
      sx = from.width / to.width;
      sy = from.height / to.height;
    }
  }
  const start = { transform: "translate(" + dx + "px," + dy + "px) scale(" + sx + "," + sy + ")" };
  const end = { transform: "none" };
  return el.animate(closing ? [end, start] : [start, end], {
    duration: closing ? ms("--motion-fast", 100) : ms("--motion-medium", 200),
    easing: spring("--spring-snappy"),
    fill: "both",
  });
}
