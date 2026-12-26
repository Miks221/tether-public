// Reordering a list by its grips (the queue). A touch holds the grip for
// HOLD_MS before the row lifts, the way an iOS list in edit mode does; a
// mouse or pen lifts it once it moves. The lifted row follows the pointer,
// the rows it passes slide out of its way, and each place it takes is
// felt (haptic). Arrow keys on a grip move its row by one place.

const HOLD_MS = 250;
const SLOP = 8; // px a touch may wander while it is held before the hold counts as a scroll

let switchLabel = null;

// haptic: one tick. navigator.vibrate where there is one; iOS (Safari 18
// and later, its web views too) has none, but plays its selection tick
// when a switch control is toggled through its label.
export function haptic(ms = 10) {
  if (typeof navigator.vibrate === "function" && navigator.vibrate(ms)) return;
  if (!switchLabel) {
    const input = document.createElement("input");
    input.type = "checkbox";
    input.setAttribute("switch", "");
    input.id = "haptic-switch";
    input.tabIndex = -1;
    input.setAttribute("aria-hidden", "true");
    switchLabel = document.createElement("label");
    switchLabel.htmlFor = input.id;
    switchLabel.className = "haptic-switch";
    switchLabel.setAttribute("aria-hidden", "true");
    switchLabel.append(input);
    document.body.append(switchLabel);
  }
  switchLabel.click();
}

// sortable makes list's rows reorderable by the elements matching grip.
// moved(row, from, to) is told when a row is dropped at another place
// (0-based, the row is already there); settled() after every drag, moved
// or not, so whoever held back a redraw while it ran can do it now.
// allowed() is asked when a grip is pressed; false leaves the list as it is.
export function sortable(list, { grip, moved, settled = () => {}, allowed = () => true }) {
  list.addEventListener("pointerdown", (e) => {
    const handle = e.target instanceof Element ? e.target.closest(grip) : null;
    if (!handle || !list.contains(handle) || e.button !== 0 || list.dataset.sorting || !allowed()) return;
    start(list, handle, e, moved, settled);
  });
  list.addEventListener("keydown", (e) => {
    const handle = e.target instanceof Element ? e.target.closest(grip) : null;
    if (!handle || (e.key !== "ArrowUp" && e.key !== "ArrowDown") || !allowed()) return;
    const row = rowOf(list, handle);
    const rows = [...list.children];
    const from = rows.indexOf(row);
    const to = from + (e.key === "ArrowUp" ? -1 : 1);
    if (from < 0 || to < 0 || to >= rows.length) return;
    e.preventDefault();
    list.insertBefore(row, to > from ? rows[to].nextSibling : rows[to]);
    handle.focus();
    moved(row, from, to);
    settled();
  });
}

function rowOf(list, el) {
  while (el && el.parentElement !== list) el = el.parentElement;
  return el;
}

function start(list, handle, down, moved, settled) {
  const row = rowOf(list, handle);
  if (!row) return;
  const id = down.pointerId;
  const touch = down.pointerType === "touch";
  const y0 = down.clientY;
  let lifted = false;
  let timer = 0;
  let rows, from, to, tops, step;

  const lift = () => {
    lifted = true;
    rows = [...list.children];
    from = to = rows.indexOf(row);
    tops = rows.map((r) => r.offsetTop);
    // the place each row takes: its own height plus the gap to the next (borders included)
    step = row.offsetHeight + (rows[from + 1] ? rows[from + 1].offsetTop - tops[from] - row.offsetHeight : 0);
    list.dataset.sorting = "";
    row.dataset.lifted = "";
    try {
      handle.setPointerCapture(id);
    } catch {
      // the pointer went already
    }
    haptic(15);
  };
  const place = (y) => {
    const dy = y - y0;
    row.style.transform = `translateY(${dy}px)`;
    const centre = tops[from] + row.offsetHeight / 2 + dy;
    let next = from;
    while (next > 0 && centre < tops[next - 1] + rows[next - 1].offsetHeight / 2) next--;
    while (next < rows.length - 1 && centre > tops[next + 1] + rows[next + 1].offsetHeight / 2) next++;
    if (next === to) return;
    to = next;
    rows.forEach((r, i) => {
      if (r === row) return;
      const shift = from < to && i > from && i <= to ? -step : from > to && i >= to && i < from ? step : 0;
      r.style.transform = shift ? `translateY(${shift}px)` : "";
    });
    haptic(8);
  };
  const move = (e) => {
    if (e.pointerId !== id) return;
    const far = Math.abs(e.clientY - y0) > (touch ? SLOP : 3);
    // the events' own times decide whether the finger was held: on a busy page the timer can run before a move that came earlier
    if (touch && far && e.timeStamp - down.timeStamp < HOLD_MS) return stop();
    if (!lifted) {
      if (!far) return;
      lift();
    }
    e.preventDefault();
    place(e.clientY);
  };
  const end = (e) => {
    if (e.pointerId !== id) return;
    if (!lifted) return stop();
    const target = to;
    // the row glides to its place, then the list is reordered under it with no motion
    row.dataset.dropping = "";
    const landing = `translateY(${tops[target] - tops[from] + (target > from ? rows[target].offsetHeight - row.offsetHeight : 0)}px)`;
    const still = row.style.transform === landing || !parseFloat(getComputedStyle(row).transitionDuration);
    row.style.transform = landing;
    const done = (e) => {
      if (e && (e.target !== row || e.propertyName !== "transform")) return;
      clearTimeout(fallback);
      row.removeEventListener("transitionend", done);
      list.dataset.settling = "";
      rows.forEach((r) => (r.style.transform = ""));
      delete row.dataset.dropping;
      delete row.dataset.lifted;
      if (target !== from) list.insertBefore(row, target > from ? rows[target].nextSibling : rows[target]);
      void list.offsetHeight; // the new order lands before transitions come back
      delete list.dataset.settling;
      delete list.dataset.sorting;
      if (target !== from) {
        haptic(10);
        moved(row, from, target);
      }
      settled();
    };
    stop(true);
    // nothing to glide (already there, or reduced motion): no transitionend comes
    const fallback = setTimeout(done, still ? 0 : 400);
    if (!still) row.addEventListener("transitionend", done);
  };
  const stop = (keep) => {
    clearTimeout(timer);
    list.removeEventListener("pointermove", move);
    list.removeEventListener("pointerup", end);
    list.removeEventListener("pointercancel", cancel);
    handle.removeEventListener("contextmenu", hush);
    if (keep || !lifted) return;
    // cancelled: everything goes back where it was
    rows.forEach((r) => (r.style.transform = ""));
    delete row.dataset.lifted;
    delete list.dataset.sorting;
    settled();
  };
  const cancel = (e) => {
    if (e.pointerId === id) stop();
  };
  const hush = (e) => e.preventDefault();

  list.addEventListener("pointermove", move);
  list.addEventListener("pointerup", end);
  list.addEventListener("pointercancel", cancel);
  handle.addEventListener("contextmenu", hush);
  if (touch) timer = setTimeout(lift, HOLD_MS);
}
