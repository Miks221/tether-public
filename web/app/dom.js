// The two helpers the page builds its elements with. Data from a node only
// ever goes in as text (a string child becomes a text node), never as markup.

import { toneElement } from "./tone-components.js";

export function el(tag, attrs, ...children) {
  const node = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v === undefined || v === null || v === false) continue;
    if (k === "class") node.className = v;
    else if (k.startsWith("on")) node.addEventListener(k.slice(2), v);
    else node.setAttribute(k, v === true ? "" : String(v));
  }
  for (const c of children.flat()) {
    if (c === undefined || c === null || c === false) continue;
    node.append(c instanceof Node ? c : document.createTextNode(String(c)));
  }
  return toneElement(node);
}

export function actionButton(label, { variant = "", ...attrs } = {}) {
  return el("button", { type: "button", ...attrs, class: ["btn", variant, attrs.class].filter(Boolean).join(" ") },
    el("span", { class: "action-label" }, label));
}

export function actionGroup(label, buttons, { balanced = false } = {}) {
  return el("div", { class: balanced ? "row action-group action-group-balanced" : "row action-group",
    role: "group", "aria-label": label }, ...buttons);
}

export function iconButton(button, name, label) {
  button.classList.add("icon-button");
  button.setAttribute("aria-label", label);
  button.title = label;
  button.replaceChildren(uiIcon(name));
  return button;
}

export function settingRow(id, title, control) {
  const group = control.tagName === "FIELDSET";
  if (group) control.setAttribute("aria-labelledby", id);
  return el("div", { class: "setting-item" },
    el("div", { class: "motion-setting-row" },
      el(group ? "span" : "label", { id, class: "motion-setting-label", for: group ? undefined : control.id }, title), control));
}

export function switchField(input, text, attrs = {}) {
  input.setAttribute("role", "switch");
  input.classList.add("switch-input");
  return el("label", { ...attrs, class: [attrs.class, "switch-field"].filter(Boolean).join(" "), for: input.id || undefined },
    el("span", { class: "switch-label" }, text),
    el("span", { class: "switch-control" }, input,
      el("span", { class: "switch-track", "aria-hidden": "true" }, el("span", { class: "switch-thumb" }))));
}

// shortWhen is a conversation's time as the list shows it, in as few
// characters as can be told apart: 刚刚, 5 分钟, 14:20 today, 昨天, 周三, 10-30.
export function shortWhen(ms, now = new Date()) {
  if (!ms) return "";
  const d = new Date(ms);
  const mins = Math.floor((now - d) / 60000);
  if (mins < 1) return "刚刚";
  if (mins < 60) return `${mins} 分钟`;
  const day = (x) => Math.floor(new Date(x.getFullYear(), x.getMonth(), x.getDate()) / 86400000);
  const back = day(now) - day(d);
  if (back <= 0) return d.toLocaleTimeString("zh-CN", { hour: "2-digit", minute: "2-digit", hour12: false });
  if (back === 1) return "昨天";
  if (back < 7) return "周" + "日一二三四五六"[d.getDay()];
  return `${d.getMonth() + 1}-${d.getDate()}`;
}

// Cursor Glass glyphs on a shared 16px grid. All icons inherit the control colour.
const iconPaths = {
  "arrow": "M208.49,120.49a12,12,0,0,1-17,0L140,69V216a12,12,0,0,1-24,0V69L64.49,120.49a12,12,0,0,1-17-17l72-72a12,12,0,0,1,17,0l72,72A12,12,0,0,1,208.49,120.49Z",
  "tool": "M10.53 0.381836C11.1776 0.415247 11.7961 0.564516 12.364 0.807617C12.5544 0.88935 12.692 1.06025 12.7312 1.26367C12.7703 1.46696 12.7064 1.67663 12.5603 1.82324L10.4431 3.94141V3.94238C9.99684 4.38866 9.99684 5.11134 10.4431 5.55762H10.4421C10.8885 6.00362 11.6123 6.00369 12.0583 5.55762L14.1755 3.44043L14.2341 3.38867C14.3752 3.27897 14.5581 3.23428 14.7361 3.26855C14.9395 3.30791 15.1105 3.44529 15.1921 3.63574C15.4701 4.28477 15.6257 4.99972 15.6257 5.75C15.6257 8.62563 13.3668 10.9739 10.5271 11.1182L10.2507 11.125C9.65226 11.125 9.0761 11.0249 8.53784 10.8438L4.68921 14.6924C3.75504 15.6258 2.24039 15.626 1.3064 14.6924V14.6914C0.37335 13.7573 0.372475 12.2426 1.3064 11.3086L5.15503 7.45898C4.97481 6.92128 4.87573 6.34674 4.87573 5.75C4.87573 2.78147 7.2822 0.375 10.2507 0.375L10.53 0.381836ZM10.2507 1.625C7.97256 1.625 6.12573 3.47183 6.12573 5.75C6.12573 6.32678 6.24333 6.87443 6.45581 7.37109C6.55607 7.60558 6.50397 7.87801 6.32397 8.05859L2.19116 12.1924V12.1934C1.74572 12.6389 1.74493 13.3613 2.19019 13.8076C2.63615 14.2533 3.36037 14.2535 3.8064 13.8076L7.94019 9.6748L8.01147 9.61328C8.18785 9.48383 8.42233 9.45498 8.62769 9.54297C9.12545 9.75618 9.67401 9.875 10.2507 9.875L10.4626 9.86914C12.642 9.75843 14.3757 7.95677 14.3757 5.75C14.3757 5.51662 14.3555 5.28799 14.3181 5.06543L12.9431 6.44141V6.44238C12.0089 7.3766 10.4937 7.37581 9.55933 6.44238H9.55835C8.62392 5.50795 8.62392 3.99205 9.55835 3.05762L10.9333 1.68164C10.7803 1.65609 10.624 1.63903 10.4656 1.63086L10.2507 1.625Z",
  "chat": "M8.25195 0.375C12.3251 0.375 15.627 3.6769 15.627 7.75C15.627 11.8231 12.3251 15.125 8.25195 15.125H1.50195C1.15686 15.1249 0.876953 14.8451 0.876953 14.5V7.75C0.876953 3.67696 4.17894 0.375099 8.25195 0.375ZM8.25195 1.625C4.86929 1.6251 2.12695 4.36732 2.12695 7.75V13.875H8.25195C11.6347 13.875 14.377 11.1327 14.377 7.75C14.377 4.36726 11.6347 1.625 8.25195 1.625Z",
  "folder": "M6.5 1.875C6.72325 1.875 6.92936 1.99419 7.04102 2.1875L8.01562 3.875H14C14.8974 3.875 15.625 4.60257 15.625 5.5V12.5C15.625 13.3975 14.8975 14.125 14 14.125H2C1.10273 14.1248 0.375033 13.3973 0.375 12.5V3.5C0.374999 2.60255 1.10255 1.87502 2 1.875H6.5ZM2 3.125C1.79291 3.12502 1.625 3.29291 1.625 3.5V12.5C1.62501 12.707 1.79307 12.8748 2 12.875H14C14.2071 12.875 14.375 12.7071 14.375 12.5V5.5C14.375 5.2929 14.2071 5.125 14 5.125H7.6543C7.43116 5.12486 7.22486 5.00576 7.11328 4.8125L6.13965 3.125H2Z",
  "stop": "M13 0.875C14.1736 0.875 15.125 1.82639 15.125 3V13C15.125 14.1736 14.1736 15.125 13 15.125H3C1.8264 15.125 0.875 14.1736 0.875 13V3C0.875 1.8264 1.82639 0.875 3 0.875H13ZM3 2.125C2.51675 2.125 2.125 2.51675 2.125 3V13C2.125 13.4832 2.51675 13.875 3 13.875H13C13.4832 13.875 13.875 13.4832 13.875 13V3C13.875 2.51675 13.4832 2.125 13 2.125H3Z",
  // the same square filled: stop, where it stands in for send
  "square": "M3 0.875H13C14.1736 0.875 15.125 1.82639 15.125 3V13C15.125 14.1736 14.1736 15.125 13 15.125H3C1.8264 15.125 0.875 14.1736 0.875 13V3C0.875 1.8264 1.82639 0.875 3 0.875Z",
  // a filled triangle with soft corners: resume a turn that stopped midway
  "play": "M4.5 2.62v10.76c0 .5.55.8.97.53l8.36-5.38a.63.63 0 0 0 0-1.06L5.47 2.09a.63.63 0 0 0-.97.53Z",
  "sparkle": "M7.2 1.6c.36 2.74 1.66 4.04 4.4 4.4-2.74.36-4.04 1.66-4.4 4.4-.36-2.74-1.66-4.04-4.4-4.4 2.74-.36 4.04-1.66 4.4-4.4ZM12.4 9.6c.18 1.36.82 2 2.2 2.2-1.38.18-2.02.82-2.2 2.2-.18-1.38-.82-2.02-2.2-2.2 1.38-.2 2.02-.84 2.2-2.2Z",
  // codicon copy and check, the glyphs of Cursor's Copy message button
  "copy": "M4 4 5.01 2.99H10.4L14.03 6.56V13.97L13.01 14.99H5.01L4 13.97ZM13.01 6.99 10.03 4H5.01V13.97H13.01ZM2.99 1.01 2.03 1.97V12L2.99 13.01V1.97H9.44L8.43 1.01Z",
  "check": "M14.45 3.31 5.97 13.33 5.17 13.28 1.81 8.53 2.61 7.95 5.6 12.16 13.65 2.67Z",
  "pencil": "M13.23 1.01H11.79L3.52 9.23 3.36 9.49 1.01 13.6 2.4 14.99 6.51 12.64 6.77 12.48 14.99 4.21V2.77ZM2.4 13.6 3.95 10.61 5.39 12.05ZM6.24 11.52 4.48 9.76 12.48 1.76 14.24 3.52Z"
};
const iconLines = {
  monitor: "M2.5 2.5h11a1 1 0 0 1 1 1V10a1 1 0 0 1-1 1h-11a1 1 0 0 1-1-1V3.5a1 1 0 0 1 1-1ZM8 11v2.5m-3 0h6",
  sun: "M8 4.8a3.2 3.2 0 1 0 0 6.4 3.2 3.2 0 1 0 0-6.4ZM8 1v1.5M8 13.5V15M1 8h1.5M13.5 8H15M3 3l1.1 1.1M11.9 11.9 13 13M3 13l1.1-1.1M11.9 4.1 13 3",
  moon: "M14 9.5A6.2 6.2 0 0 1 6.5 2 6.2 6.2 0 1 0 14 9.5Z",
  pause: "M8 1.8a6.2 6.2 0 1 0 0 12.4A6.2 6.2 0 0 0 8 1.8ZM6.25 5.8v4.4m3.5-4.4v4.4",
  question: "M6.3 5.75A1.8 1.8 0 0 1 8.12 4.3a1.75 1.75 0 0 1 1.86 1.64c0 1.7-2 1.55-2 3M8 11.05h.01M14.4 7.5c0 3.3-2.8 6-6.4 6a7 7 0 0 1-2.8-.6l-3.6 1 .88-3.23a5.52 5.52 0 0 1-.88-3.17c0-3.3 2.86-6 6.4-6s6.4 2.7 6.4 6Z",
  chevron: "m6 3 5 5-5 5",
  close: "m4 4 8 8M12 4l-8 8",
  grip: "M3 5h10M3 8h10M3 11h10",
  terminal: "m3 4.5 3.5 3.5L3 11.5M8 11.5h5",
  enter: "M13 3.5v4a2 2 0 0 1-2 2H3.5M6 7 3.5 9.5 6 12",
  trash: "M3 4.5h10M6.5 4.5V3h3v1.5M4.5 4.5l.6 8.5h5.8l.6-8.5",
  edit: "M3 13.2 10.7 5.5l1.8 1.8L4.8 15H3zM11.2 3.8 13.2 5.8",
  plus: "M8 3v10M3 8h10",
  minus: "M3 8h10",
  // drawn after Cursor's Share glyph (arrow-square-from-up): a tray with rounded corners and an arrow leaving it
  share: "M8 9.75V1.75M5.25 4.5 8 1.75l2.75 2.75M5.25 7H4.5A1.75 1.75 0 0 0 2.75 8.75v3.75A1.75 1.75 0 0 0 4.5 14.25h7a1.75 1.75 0 0 0 1.75-1.75V8.75A1.75 1.75 0 0 0 11.5 7h-.75",
  refresh: "M13 6a5.2 5.2 0 1 0 .2 3M13 2.5V6H9.5",
  sliders: "M3.5 2v3m0 3v6M8 2v7m0 3v2M12.5 2v3m0 3v6M2 5h3v3H2zm4.5 4h3v3h-3zM11 5h3v3h-3z",
  scan: "M6 2H2v4m8-4h4v4M2 10v4h4m8-4v4h-4M4 8h8",
  thought: "M5.5 12h5M6 14h4M5 10c0-2-2-2-2-5a5 5 0 0 1 10 0c0 3-2 3-2 5",
  approve: "M8 1.8a6.2 6.2 0 1 0 0 12.4A6.2 6.2 0 0 0 8 1.8zM5.2 8.1l1.8 1.8 3.8-3.9",
  bell: "M8 1.4v1.1M3.6 7a4.4 4.4 0 0 1 8.8 0c0 2 .6 3.1 1.5 4.2v.6H2.1v-.6C3 10.1 3.6 9 3.6 7ZM6.5 13.6a1.8 1.8 0 0 0 3 0",
  devices: "M6 1.5h4a1 1 0 0 1 1 1v11a1 1 0 0 1-1 1H6a1 1 0 0 1-1-1v-11a1 1 0 0 1 1-1zM7 12.2h2",
  up: "M8 12.5V4M4.5 7.5 8 4l3.5 3.5",
  // a picture frame with a hill and a sun: add pictures to a message
  image: "M2.5 3h11a1 1 0 0 1 1 1v8a1 1 0 0 1-1 1h-11a1 1 0 0 1-1-1V4a1 1 0 0 1 1-1zM1.5 11l3.5-3.5 3 3 2-2 3.5 3.5M10.5 6.2h.01",
};
export function uiIcon(name) {
  const svg = document.createElementNS("http://www.w3.org/2000/svg", "svg");
  svg.setAttribute("class", "ui-icon icon-" + name);
  svg.setAttribute("viewBox", name === "arrow" ? "0 0 256 256" : "0 0 16 16");
  svg.setAttribute("aria-hidden", "true");
  svg.setAttribute("focusable", "false");
  const path = document.createElementNS(svg.namespaceURI, "path");
  path.setAttribute("d", iconPaths[name] || iconLines[name] || iconLines.plus);
  path.setAttribute("fill", iconPaths[name] ? "currentColor" : "none");
  if (!iconPaths[name]) {
    path.setAttribute("stroke", "currentColor");
    path.setAttribute("stroke-width", "1.25");
    path.setAttribute("stroke-linecap", "round");
    path.setAttribute("stroke-linejoin", "round");
  }
  svg.append(path);
  return svg;
}
