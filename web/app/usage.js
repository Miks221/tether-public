// The usage gauge on a conversation: a dial beside 继续 (or beside send
// when this host has no 继续). A tap opens a popover. The popover draws
// whatever this phone last kept for the computer (tether.cache.v1, usage
// of that app) and then asks the node, redrawing when the answer arrives.
// A refusal the page asked for by itself is shown here and not toasted;
// a tap on 刷新 is a person's tap and may say so.

import { el, uiIcon } from "./dom.js";
import { HOSTS } from "./hosts.js";
import * as store from "./store.js";

const NS = "http://www.w3.org/2000/svg";

function svgEl(name, attrs) {
  const node = document.createElementNS(NS, name);
  for (const [k, v] of Object.entries(attrs)) node.setAttribute(k, v);
  return node;
}

// gaugeIcon is a semicircle dial and a needle. Both strokes are
// currentColor, so the button's own colour paints them.
function gaugeIcon() {
  const svg = svgEl("svg", { class: "usage-dial", viewBox: "0 0 24 24", "aria-hidden": "true" });
  svg.append(
    svgEl("path", { d: "M4.5 16.5a7.5 7.5 0 0 1 15 0", fill: "none", stroke: "currentColor", "stroke-width": "1.75", "stroke-linecap": "round" }),
    svgEl("path", { d: "M12 16.5 L16.2 10.2", fill: "none", stroke: "currentColor", "stroke-width": "1.75", "stroke-linecap": "round" }),
    svgEl("circle", { cx: "12", cy: "16.5", r: "1.35", fill: "currentColor" }),
  );
  return svg;
}

function num(n) {
  if (typeof n !== "number" || !Number.isFinite(n)) return "";
  const r = Math.round(n * 100) / 100;
  return String(r);
}

// resetWhen is the one reset line for every meter: how long until the shared
// instant, then that clock as M-D HH:MM. Days always keep the hour, even 0.
function resetWhen(iso, now = new Date()) {
  if (!iso) return "";
  const t = new Date(iso);
  if (Number.isNaN(t.getTime())) return "";
  const clock = `${t.getMonth() + 1}-${t.getDate()} ${String(t.getHours()).padStart(2, "0")}:${String(t.getMinutes()).padStart(2, "0")}`;
  const ms = t.getTime() - now.getTime();
  if (ms < 0) return `已重置 · ${clock}`;
  const mins = Math.floor(ms / 60000);
  const days = Math.floor(mins / 1440);
  const hours = Math.floor((mins % 1440) / 60);
  const m = mins % 60;
  let left;
  if (days > 0) left = `${days}天${hours}小时`;
  else if (hours > 0) left = m > 0 ? `${hours}小时${m}分钟` : `${hours}小时`;
  else if (m > 0) left = `${m}分钟`;
  else left = "不到1分钟";
  return `${left} · ${clock}`;
}

function soonestReset(meters) {
  let best = "";
  let bestT = Infinity;
  for (const m of meters) {
    if (!m?.resets_at) continue;
    const t = new Date(m.resets_at).getTime();
    if (Number.isNaN(t) || t >= bestT) continue;
    bestT = t;
    best = m.resets_at;
  }
  return best;
}

// agoPhrase is how long ago a report was fetched, in days, hours and minutes.
// A leftover minute under a day is dropped. This is the only elapsed-ago form.
function agoPhrase(iso, now = Date.now()) {
  const t = new Date(iso).getTime();
  if (Number.isNaN(t)) return "";
  const ms = now - t;
  if (ms < 60000) return "刚刚";
  const mins = Math.floor(ms / 60000);
  const days = Math.floor(mins / 1440);
  const hours = Math.floor((mins % 1440) / 60);
  const m = mins % 60;
  if (days > 0) return hours > 0 ? `${days}天${hours}小时前` : `${days}天前`;
  if (hours > 0) return m > 0 ? `${hours}小时${m}分钟前` : `${hours}小时前`;
  return `${m}分钟前`;
}

// keptPhrase is the last successful read, shown only while a newer read has
// failed and the previous numbers are still on the card.
function keptPhrase(report, now = Date.now()) {
  if (!report?.error) return "";
  const meters = Array.isArray(report.meters) ? report.meters : [];
  const balances = Array.isArray(report.balances) ? report.balances : [];
  if (!meters.length && !balances.length && !report.plan) return "";
  const phrase = agoPhrase(report.fetched_at, now);
  if (!phrase) return "";
  return "上次成功读取是 " + phrase;
}

// faultText is the one short line a report's error and reason become.
function faultText(app, report) {
  const word = report && report.error;
  const reason = report && report.reason;
  if (!word && !reason) return "";
  if (app === "cursor" && reason === "source_encrypted") return "Cursor 登录已加密，未找到同账号的有效用量授权。";
  if (app === "cursor" && reason === "source_device_bound") return "Cursor 登录仅限本机，未找到同账号的有效用量授权。";
  if (app === "antigravity" && (reason === "not_running" || word === "unavailable")) return "Antigravity 没开";
  if (word === "disabled" && app === "codex") return "Codex 走中转站，需在电脑上打开 [usage.codex] relay";
  if (word === "disabled" && app === "dsh") return "需配置 [usage.dsh] key_file";
  if (word === "rejected" && app === "dsh") return "密钥文件组可读，已拒绝";
  return {
    "not-logged-in": "还没登录",
    unavailable: "暂时读不到",
    network: "暂时没取到",
    rejected: "登录没有被接受",
    unsupported: "不支持",
  }[word] || "";
}

function isNum(n) {
  return typeof n === "number" && Number.isFinite(n);
}

function moneyText(n) {
  const v = Math.round(n * 100) / 100;
  return "$" + (Number.isInteger(v) ? String(v) : v.toFixed(2));
}

function meterPct(m) {
  if (typeof m.percent === "number" && Number.isFinite(m.percent)) return m.percent;
  if (m.unit === "usd") return null;
  if (typeof m.used === "number" && typeof m.limit === "number" && m.limit > 0) return (m.used / m.limit) * 100;
  return null;
}

// meterFigure is a percent, or dollars. Money is never written as a percent.
function meterFigure(m) {
  if (m.unit === "usd") {
    if (isNum(m.used) && isNum(m.limit)) return moneyText(m.used) + " / " + moneyText(m.limit);
    if (isNum(m.used)) return moneyText(m.used);
    if (isNum(m.limit)) return moneyText(m.limit);
    return "";
  }
  const pct = meterPct(m);
  if (pct != null) return num(pct) + "%";
  if (typeof m.used === "number" && typeof m.limit === "number") return [num(m.used) + " / " + num(m.limit), m.unit].filter(Boolean).join(" ");
  if (typeof m.used === "number") return [num(m.used), m.unit].filter(Boolean).join(" ");
  return "";
}

// meterBar is the bar width. A dollar amount with no limit has none.
function meterBar(m) {
  if (m.unit === "usd") {
    if (!isNum(m.used) || !isNum(m.limit) || m.limit <= 0) return null;
    return Math.max(0, Math.min(100, (m.used / m.limit) * 100));
  }
  const pct = meterPct(m);
  if (pct == null) return null;
  return Math.max(0, Math.min(100, pct));
}

// meterRow is a label and a figure. A percent, or dollars against a limit,
// sits over a full-width bar. Anything else is a key-value row. The reset
// is not on the row.
function meterRow(m) {
  const label = m.label || m.id || "";
  const w = meterBar(m);
  const figure = meterFigure(m);
  if (w == null) {
    if (!figure && !label) return null;
    return el("p", { class: figure ? "usage-kv" : "usage-kv usage-note" }, el("span", {}, label), el("span", {}, figure));
  }
  // the fill turns warn near the limit and danger at it; the total leads
  const level = w >= 100 ? " is-full" : w >= 85 ? " is-near" : "";
  const row = el("div", { class: "usage-meter" + (m.id === "total" ? " is-total" : "") + level });
  row.append(el("span", { class: "usage-label" }, label));
  row.append(el("span", { class: "usage-num" }, figure));
  row.append(el("meter", {
    class: "usage-bar", min: "0", max: "100", low: "0", high: "100", optimum: "100",
    value: String(w), "aria-label": label || "用量",
  }));
  return row;
}

// The gauge can mount while a switch is pending. A single generation covers
// its own reads, the warm-up and other tabs sharing this device's storage.
const warming = new Map();
function updateGauge(nodeId, epoch, report) {
  const event = new CustomEvent("cursor-usage", { cancelable: true, detail: { nodeId, epoch, report } });
  document.getElementById("usage-pop")?.dispatchEvent(event);
  return event.defaultPrevented; // only an active gauge for this computer handles it
}

// With no space for even the first marker, removing a missing key fires no
// storage event. Send only the paired node id, never a report or login data.
let quotaChannel;
if (typeof window !== "undefined" && typeof BroadcastChannel === "function") {
  try {
    quotaChannel = new BroadcastChannel("tether.usage.invalidate");
    quotaChannel.onmessage = ({ data: nodeId }) => {
      if (typeof nodeId !== "string" || !store.hasNode(localStorage, nodeId) || localStorage.getItem(store.cursorEpochKey(nodeId))) return;
      const epoch = store.cursorEpoch(localStorage, nodeId, { discardLocal: true });
      warming.delete(nodeId);
      updateGauge(nodeId, epoch, null);
    };
  } catch {
    // Some embedded browsers disable cross-tab messaging.
    console.warn("[usage] cross-tab fallback unavailable");
  }
}

export async function cursorUsageChanged(link, read) {
  const nodeId = link.node.id;
  if (!nodeId || link.closed || !store.hasNode(localStorage, nodeId)) return;
  const hadCard = warming.has(nodeId) || !!store.usageOf(localStorage, nodeId, "cursor");
  const epoch = store.resetCursorUsage(localStorage, nodeId);
  warming.delete(nodeId);
  const active = updateGauge(nodeId, epoch, null);
  if (!localStorage.getItem(store.cursorEpochKey(nodeId))) quotaChannel?.postMessage(nodeId);
  if (!read || (!hadCard && !active)) return;
  warming.set(nodeId, epoch);
  try {
    const report = await read();
    if (link.closed || warming.get(nodeId) !== epoch || report?.app !== "cursor" ||
        store.cursorEpoch(localStorage, nodeId) !== epoch || !store.hasNode(localStorage, nodeId)) return;
    store.putUsage(localStorage, nodeId, report, epoch);
    store.flush(localStorage);
    updateGauge(nodeId, epoch, report);
  } catch (err) {
    // Account changes stand even when this device may not read usage.
    if (!["unauthorized", "unsupported"].includes(err?.code)) console.warn("[usage] refresh unavailable");
  } finally {
    if (warming.get(nodeId) === epoch) warming.delete(nodeId);
  }
}

// usageControl is the dial and its popover for one conversation view.
// call is guardedCall: (action, args, manual) => promise. tell, when a
// person asked and the node refused, says the sentence the guard built.
export function usageControl({ host, link, call, tell }) {
  const button = el("button", {
    class: "btn usage-gauge", type: "button",
    "aria-expanded": "false", "aria-controls": "usage-pop",
  });
  button.append(gaugeIcon(), el("span", { class: "usage-word" }, "用量"));
  const pop = el("div", { class: "usage-pop", id: "usage-pop", hidden: true, role: "dialog", "aria-label": "用量" });

  const refresh = el("button", { class: "btn usage-refresh", type: "button", "data-needs-node": "true", title: "刷新用量" });
  refresh.addEventListener("click", ev => { ev.stopPropagation(); pull(true); });
  let report = null;
  const cached = link.node?.id ? store.usageOf(localStorage, link.node.id, host) : null;
  if (cached) report = cached;
  let note = "";
  let open = false;
  let pulling = null;
  const nodeId = link.node?.id;
  const cursor = host === "cursor" && !!nodeId;
  let epoch = cursor ? store.cursorEpoch(localStorage, nodeId) : "";
  function syncCursor(next, value) {
    if (next !== epoch) {
      pulling = null;
      refresh.removeAttribute("aria-busy");
      epoch = next;
    }
    report = value;
    note = "";
    paint();
  }
  if (cursor) {
    pop.addEventListener("cursor-usage", event => {
      const { detail } = event;
      if (detail.nodeId !== nodeId) return;
      event.preventDefault();
      syncCursor(detail.epoch, detail.report);
    });
    window.addEventListener("storage", onStorage);
  }
  function onStorage(ev) {
    if (!pop.isConnected) return window.removeEventListener("storage", onStorage);
    if (ev.key !== null && ![store.cursorEpochKey(nodeId), store.STORE, store.CACHE].includes(ev.key)) return;
    const next = store.cursorEpoch(localStorage, nodeId);
    if (!store.hasNode(localStorage, nodeId)) return syncCursor(next, null);
    if (epoch !== next || (!report && ev.key === store.CACHE)) syncCursor(next, store.usageOf(localStorage, nodeId, host));
  }

  let closing = false;
  function setOpen(on) {
    if (on) {
      closing = false;
      pop.classList.remove("is-closing");
      pop.hidden = false;
      pop.classList.add("menu-pop");
      open = true;
      button.setAttribute("aria-expanded", "true");
      return;
    }
    if (!open && pop.hidden) return;
    open = false;
    button.setAttribute("aria-expanded", "false");
    if (document.documentElement.dataset.motion === "reduce" || pop.hidden) {
      pop.hidden = true;
      pop.classList.remove("menu-pop", "is-closing");
      closing = false;
      return;
    }
    if (closing) return;
    closing = true;
    pop.classList.add("is-closing");
    const finish = () => {
      if (!closing) return;
      closing = false;
      pop.hidden = true;
      pop.classList.remove("menu-pop", "is-closing");
    };
    pop.addEventListener("animationend", function onEnd(ev) {
      if (ev.target !== pop || ev.animationName !== "menu-lift") return;
      pop.removeEventListener("animationend", onEnd);
      finish();
    });
    setTimeout(finish, 400);
  }

  function paint() {
    const was = open;
    const focused = document.activeElement === refresh;
    pop.replaceChildren();
    const label = HOSTS[host]?.label || host;
    const who = link.node?.name || "这台电脑";
    const when = report?.fetched_at ? agoPhrase(report.fetched_at) : "";
    refresh.replaceChildren(when || "刷新", uiIcon("refresh"));
    refresh.setAttribute("aria-label", when ? `刷新用量，上次读取：${when}` : "刷新用量");
    pop.append(el("div", { class: "usage-heading" },
      el("p", { class: "usage-title", title: `${label} · ${who}` }, label, el("span", { class: "usage-where" }, " · " + who)), refresh));
    if (focused) refresh.focus({ preventScroll: true });
    const kept = report ? keptPhrase(report) : "";
    pop.classList.toggle("is-stale", !!kept);
    if (report) {
      const bits = [report.account, report.plan].filter((s) => typeof s === "string" && s);
      if (bits.length) pop.append(el("p", { class: "usage-meta" }, bits.join(" · ")));
      const meters = Array.isArray(report.meters) ? report.meters : [];
      const bars = el("div", { class: "usage-group usage-bars" });
      const rest = el("div", { class: "usage-group usage-rest" });
      for (const m of meters) {
        const row = meterRow(m);
        if (row) (row.classList.contains("usage-meter") ? bars : rest).append(row);
      }
      for (const b of Array.isArray(report.balances) ? report.balances : []) {
        const value = [num(b.amount), b.currency].filter((s) => s !== "" && s != null).join(" ");
        const name = typeof b.label === "string" ? b.label : "";
        if (name || value) rest.append(el("p", { class: "usage-kv" }, el("span", {}, name), el("span", {}, value)));
      }
      const reset = resetWhen(soonestReset(meters));
      if (reset) rest.append(el("p", { class: "usage-kv usage-reset" }, el("span", {}, "重置"), el("span", {}, reset)));
      if (bars.childElementCount) pop.append(bars);
      if (rest.childElementCount) pop.append(rest);
      const err = faultText(host, report);
      if (err || kept) {
        const status = el("div", { class: "usage-status" });
        if (err) status.append(el("p", { class: "usage-fault" }, err));
        if (kept) status.append(el("p", { class: "usage-kept" }, kept + "，上面是那时的数字"));
        if (host === "cursor" && ["source_encrypted", "source_device_bound"].includes(report.reason)) {
          status.append(el("a", { class: "usage-account", href: "#/tools/accounts" }, "管理账号"));
        }
        pop.append(status);
      }
    }
    if (note) pop.append(el("div", { class: "usage-status" }, el("p", { class: "usage-fault" }, note)));
    if (was) setOpen(true);
  }

  function stale(rep) {
    if (!rep?.fetched_at) return true;
    const t = new Date(rep.fetched_at).getTime();
    if (Number.isNaN(t)) return true;
    if (rep.error) return true;
    return Date.now() - t >= 60000;
  }

  async function pull(manual) {
    if (pulling || (cursor && warming.get(nodeId) === epoch)) return;
    const ticket = pulling = {};
    const live = () => pop.isConnected && !link.closed && pulling === ticket && (!cursor || (
      epoch === store.cursorEpoch(localStorage, nodeId) && store.hasNode(localStorage, nodeId)));

    refresh.setAttribute("aria-busy", "true");
    try {
      const res = await call("usage.get", { app: host, refresh: !!manual }, !!manual);
      if (!live()) return;
      if (res && typeof res === "object" && res.app === host) {
        report = res;
        note = "";
        if (nodeId) store.putUsage(localStorage, nodeId, res, epoch);
      }
    } catch (e) {
      if (!live()) return;
      if (e && (e.code === "unauthorized" || e.code === "unsupported")) {
        note = typeof e.message === "string" ? e.message : "";
        if (manual && tell && note) tell(note);
      } else if (!report) {
        note = "暂时没取到";
      }
    } finally {
      if (pulling === ticket) {
        pulling = null;
        refresh.removeAttribute("aria-busy");
      }
    }
    paint();
  }

  function onDoc(ev) {
    if (!pop.isConnected) {
      document.removeEventListener("click", onDoc);
      document.removeEventListener("keydown", onKey);
      window.removeEventListener("storage", onStorage);
      return;
    }
    if (!open) return;
    const t = ev.target;
    if (t instanceof Node && (pop.contains(t) || button.contains(t))) return;
    setOpen(false);
  }
  function onKey(ev) {
    if (!pop.isConnected) {
      document.removeEventListener("click", onDoc);
      document.removeEventListener("keydown", onKey);
      window.removeEventListener("storage", onStorage);
      return;
    }
    if (ev.key === "Escape" && open) setOpen(false);
  }
  document.addEventListener("click", onDoc);
  document.addEventListener("keydown", onKey);
  button.addEventListener("click", (ev) => {
    ev.stopPropagation();
    const opening = !open;
    setOpen(opening);
    if (opening && stale(report)) pull(false);
  });

  paint();
  pull(false);
  return { button, pop };
}
