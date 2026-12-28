// menuSelect stands in for <select>. Callers set .value, .options and
// selectedIndex and listen for change, and the options stay real <option>
// nodes so those reads keep working. The control itself is a button and a
// listbox: the page has no native select.

import { el, uiIcon } from "./dom.js";
import { reduced } from "./motion.js";

let seq = 0;

export function menuSelect(attrs = {}) {
  const id = attrs.id || `ms-${++seq}`;
  const menuId = `${id}-list`;
  const label = attrs["aria-label"] || "";
  const rootAttrs = { ...attrs, id, class: ["menu-select", attrs.class].filter(Boolean).join(" ") };
  delete rootAttrs["aria-label"];
  const root = el("div", rootAttrs);
  const trigger = el("button", {
    type: "button",
    class: "menu-select-trigger",
    popovertarget: menuId,
    "aria-haspopup": "listbox",
    "aria-expanded": "false",
    "aria-controls": menuId,
  });
  if (label) trigger.setAttribute("aria-label", label);
  const valueEl = el("span", { class: "menu-select-value" });
  trigger.append(valueEl, uiIcon("chevron"));
  const menu = el("div", {
    id: menuId,
    class: "menu-select-menu",
    popover: "auto",
    role: "listbox",
  });
  if (label) menu.setAttribute("aria-label", label);
  root.append(trigger, menu);

  let index = -1;
  let active = -1;
  let off = false;
  let finishing = false;

  const optionNodes = () => [...root.getElementsByTagName("option")];

  function paintTrigger() {
    const o = optionNodes()[index];
    valueEl.textContent = o ? o.dataset?.shortLabel || o.textContent : "";
  }

  function paintMenu() {
    const list = optionNodes();
    menu.replaceChildren(...list.map((o, i) => {
      const b = el("button", {
        type: "button",
        class: "menu-select-option",
        role: "option",
        id: `${menuId}-o-${i}`,
        "data-i": String(i),
        "aria-selected": i === active ? "true" : "false",
        "aria-disabled": o.disabled ? "true" : "false",
        disabled: o.disabled,
      }, o.textContent);
      if (i === index) b.append(uiIcon("check"));
      b.addEventListener("pointerdown", (ev) => ev.stopPropagation());
      b.addEventListener("click", (ev) => {
        ev.preventDefault();
        ev.stopPropagation();
        commit(i);
      });
      return b;
    }));
    if (active >= 0) menu.setAttribute("aria-activedescendant", `${menuId}-o-${active}`);
    else menu.removeAttribute("aria-activedescendant");
  }

  function focusActive() {
    const b = menu.querySelector(`[role="option"][data-i="${active}"]`);
    if (b && !b.disabled) b.focus();
  }

  function place() {
    const r = trigger.getBoundingClientRect();
    const vw = document.documentElement.clientWidth;
    const vh = window.innerHeight;
    const margin = 8;
    menu.style.margin = "0";
    menu.style.right = "auto";
    menu.style.bottom = "auto";
    menu.style.maxWidth = `${vw - margin * 2}px`;
    menu.style.width = "max-content";
    const mw = Math.min(Math.max(menu.offsetWidth, Math.ceil(r.width), 160), vw - margin * 2);
    menu.style.width = `${mw}px`;
    menu.style.maxHeight = `${Math.max(44, vh - margin * 2)}px`;
    const h = menu.offsetHeight;
    let top = r.bottom + 4;
    let originY = "top";
    if (top + h > vh - margin && r.top - 4 - h >= margin) {
      top = r.top - 4 - h;
      originY = "bottom";
    }
    if (top < margin) top = margin;
    if (top + h > vh - margin) top = Math.max(margin, vh - margin - h);
    let left = r.right - mw;
    if (left < margin) left = margin;
    if (left + mw > vw - margin) left = Math.max(margin, vw - margin - mw);
    menu.style.top = `${top}px`;
    menu.style.left = `${left}px`;
    menu.style.setProperty("--menu-origin", `${originY} right`);
  }

  function onMove() {
    if (menu.matches(":popover-open")) place();
  }

  function mark(i) {
    index = i;
    optionNodes().forEach((o, n) => { o.selected = n === i; });
    paintTrigger();
  }

  function commit(i) {
    const list = optionNodes();
    const o = list[i];
    if (!o || o.disabled) return;
    const prev = index >= 0 && list[index] ? list[index].value : "";
    mark(i);
    active = i;
    hide();
    if ((list[i] ? list[i].value : "") !== prev) root.dispatchEvent(new Event("change", { bubbles: true }));
  }

  function hide() {
    if (menu.matches(":popover-open")) menu.hidePopover();
  }

  function step(from, dir) {
    const list = optionNodes();
    if (!list.length) return -1;
    let i = from;
    for (let n = 0; n < list.length; n++) {
      i = (i + dir + list.length) % list.length;
      if (!list[i].disabled) return i;
    }
    return -1;
  }

  function move(dir) {
    const next = step(active < 0 ? (dir > 0 ? -1 : 0) : active, dir);
    if (next < 0) return;
    active = next;
    paintMenu();
    focusActive();
    place();
  }

  function openAt(dir) {
    if (off || trigger.disabled || !optionNodes().length) return;
    active = index;
    if (!menu.matches(":popover-open")) menu.showPopover();
    if (dir) move(dir);
  }

  trigger.addEventListener("keydown", (e) => {
    if (e.key !== "ArrowDown" && e.key !== "ArrowUp" && e.key !== "Enter" && e.key !== " " && e.key !== "Escape") return;
    if (menu.matches(":popover-open")) {
      e.preventDefault();
      if (e.key === "Escape") {
        e.stopPropagation();
        hide();
      } else if (e.key === "Enter" || e.key === " ") commit(active);
      else move(e.key === "ArrowDown" ? 1 : -1);
      return;
    }
    if (e.key === "ArrowDown" || e.key === "ArrowUp") {
      e.preventDefault();
      openAt(e.key === "ArrowDown" ? 1 : -1);
    }
  });

  menu.addEventListener("keydown", (e) => {
    if (e.key === "ArrowDown" || e.key === "ArrowUp") {
      e.preventDefault();
      move(e.key === "ArrowDown" ? 1 : -1);
    } else if (e.key === "Escape") {
      e.preventDefault();
      e.stopPropagation();
      hide();
    }
  });

  menu.addEventListener("beforetoggle", (e) => {
    if (e.newState !== "closed") return;
    if (!e.cancelable || finishing || reduced()) {
      finishing = false;
      return;
    }
    e.preventDefault();
    menu.classList.add("is-closing");
    let ended = false;
    const end = () => {
      if (ended) return;
      ended = true;
      menu.removeEventListener("animationend", onEnd);
      finishing = true;
      if (menu.matches(":popover-open")) menu.hidePopover();
    };
    const onEnd = (ev) => {
      if (ev.target === menu && ev.animationName === "menu-lift") end();
    };
    menu.addEventListener("animationend", onEnd);
    setTimeout(end, 320);
  });

  menu.addEventListener("toggle", (e) => {
    if (e.newState === "open") {
      finishing = false;
      trigger.setAttribute("aria-expanded", "true");
      menu.classList.remove("is-closing");
      menu.classList.add("menu-pop");
      if (active < 0) active = index;
      paintMenu();
      place();
      focusActive();
      window.addEventListener("resize", onMove);
      window.addEventListener("scroll", onMove, true);
      requestAnimationFrame(place);
      return;
    }
    trigger.setAttribute("aria-expanded", "false");
    menu.classList.remove("menu-pop", "is-closing");
    window.removeEventListener("resize", onMove);
    window.removeEventListener("scroll", onMove, true);
    if (root.isConnected && !trigger.disabled) trigger.focus();
  });

  function takeOptions(nodes) {
    for (const o of optionNodes()) o.remove();
    for (const n of nodes.flat()) {
      if (n && n.nodeType === 1 && n.tagName === "OPTION") root.appendChild(n);
    }
    const list = optionNodes();
    const marked = list.findIndex((o) => o.selected);
    mark(marked >= 0 ? marked : (list.length ? 0 : -1));
    active = index;
    if (menu.matches(":popover-open")) paintMenu();
  }

  root.replaceChildren = (...nodes) => takeOptions(nodes);
  root.append = (...nodes) => {
    const list = optionNodes();
    let added = false;
    for (const n of nodes) {
      if (n && n.nodeType === 1 && n.tagName === "OPTION") {
        root.appendChild(n);
        added = true;
      }
    }
    if (!added) return;
    if (index < 0) mark(0);
    else paintTrigger();
    if (menu.matches(":popover-open")) paintMenu();
    return list;
  };
  root.add = (option, before) => {
    if (!option || option.nodeType !== 1) return;
    const list = optionNodes();
    let at = list.length;
    if (typeof before === "number") at = before;
    else if (before instanceof Node) at = list.indexOf(before);
    if (at < 0) at = list.length;
    const ref = list[at] || null;
    if (ref) root.insertBefore(option, ref);
    else root.appendChild(option);
    if (at <= index) index += 1;
    if (index < 0) index = 0;
    mark(index);
    if (menu.matches(":popover-open")) paintMenu();
  };

  Object.defineProperties(root, {
    value: {
      configurable: true,
      get() {
        const o = optionNodes()[index];
        return o ? o.value : "";
      },
      set(v) {
        const s = v == null ? "" : String(v);
        const i = optionNodes().findIndex((o) => o.value === s);
        mark(i);
        if (!menu.matches(":popover-open")) active = i;
        else paintMenu();
      },
    },
    options: {
      configurable: true,
      get() { return root.getElementsByTagName("option"); },
    },
    selectedIndex: {
      configurable: true,
      get() { return index; },
      set(v) {
        const list = optionNodes();
        const n = Number(v);
        if (!list.length || !Number.isFinite(n) || n < 0) mark(-1);
        else mark(Math.min(list.length - 1, n));
      },
    },
    selectedOptions: {
      configurable: true,
      get() {
        const o = optionNodes()[index];
        return o ? [o] : [];
      },
    },
    disabled: {
      configurable: true,
      get() { return off; },
      set(v) {
        off = !!v;
        trigger.disabled = off;
        if (off) hide();
      },
    },
  });

  return root;
}
