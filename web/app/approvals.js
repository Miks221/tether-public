// Standalone approvals page. The narrow list and the wide inspector share the
// same controls. A resize never remounts a form or rebinds a node action.
import { el, shortWhen, uiIcon } from "./dom.js";

let selected = "";
let position = 0;
const rendered = new WeakMap();

export function isApprovalNotice(data) {
  return data.type === "approval" || data.class === "approval" || data.class === "model-terms";
}

export function mountApprovals(view) {
  const toggle = (label, completed) => el("button", {
    class: "approval-tab", type: "button", "aria-pressed": String(!completed),
    onclick: () => {
      pending.setAttribute("aria-pressed", String(!completed));
      history.setAttribute("aria-pressed", String(completed));
      host.hidden = completed;
      log.hidden = !completed;
      view.scrollTop = 0;
    },
  }, label, el("span"));
  const pending = toggle("待处理", false);
  const history = toggle("已处理", true);
  const host = el("div", { id: "approvals-host" },
    el("p", { id: "approvals-empty", class: "hint page-empty", hidden: true }, "没有待处理的。"));
  const log = el("section", { class: "approval-log", hidden: true, "aria-label": "已处理" });
  view.replaceChildren(
    el("div", { class: "approval-heading" }, el("h1", {}, "审批"),
      el("div", { class: "approval-tabs", role: "group", "aria-label": "处理状态" }, pending, history)),
    host, log,
  );
}

function age(at) {
  return at ? el("time", { class: "approval-time", "data-updated": at }, shortWhen(at)) : null;
}

function entry(item, pick) {
  const { title, label, source, machine, project, at, icon, tone, message, activity, actions, open, dismiss } = item;
  const id = `approval-detail-${++position}`;
  const status = () => el("span", { class: "approval-status" }, uiIcon(icon), label);
  const from = [machine, source].filter(Boolean).join(" · ");
  const choose = el("button", {
    type: "button", class: "approval-pick", "data-kind": tone, "aria-controls": id, onclick: () => pick(item.key),
  }, el("span", { class: "approval-pick-top" }, status(), age(at)),
  el("span", { class: "approval-name" }, title), el("span", { class: "approval-from" }, from));
  const meta = el("div", { class: "approval-meta" }, el("span", { class: "approval-label" }, label),
    el("span", {}, from), project ? el("span", { class: "approval-project" }, uiIcon("folder"), project) : null, age(at));
  const head = el("div", { class: "approval-identity" },
    el("span", { class: "approval-glyph", "aria-hidden": "true" }, uiIcon(icon)),
    el("div", {}, el("h2", { class: "kind" }, title), meta));
  const progress = activity ? el("div", { class: "approval-progress" }, el("span", {}, "最近进展"), el("p", {}, activity)) : null;
  const body = message ? el("p", { class: "body" }, message) : null;
  const copy = el("div", { class: "approval-copy" }, body, progress);
  const controls = el("div", { class: "approval-controls" }, open, dismiss, actions);
  const card = el("article", { id, class: `card approval-entry ${tone}`, "data-kind": tone, "aria-label": title },
    el("div", { class: "approval-wide approval-top" }, status(), age(at)), head, body || progress ? copy : null, controls);
  return { card, choose };
}

// Keep selection by node + request, not by row number. Updating a different
// card should not discard focus, scroll position or the selected action's busy state.
export function paintApprovals(view, box, pending, history) {
  const [waiting, completed] = view.querySelectorAll(".approval-tab span");
  waiting.textContent = pending.length;
  completed.textContent = history.length;
  const log = view.querySelector(".approval-log");
  let state = rendered.get(log);
  if (!state || state.queue.parentNode !== box) {
    const queue = el("div", { class: "approval-queue", role: "group", "aria-label": "待处理列表" });
    const details = el("div", { class: "approval-details" });
    box.replaceChildren(queue, details);
    state = { queue, details, rows: new Map() };
    rendered.set(log, state);
  }
  const historyKey = JSON.stringify(history);
  if (state.historyKey !== historyKey) {
    state.historyKey = historyKey;
    const caption = history.length
      ? el("p", { class: "hint" }, "近 24 小时的确认，以及本次打开期间处理的审批。")
      : el("p", { class: "hint page-empty" }, "还没有处理记录。");
    log.replaceChildren(caption, ...history.map(row => el("div", { class: "approval-result" }, uiIcon("approve"),
      el("div", {}, el("strong", {}, row.title), el("p", {}, [row.result, row.machine].filter(Boolean).join(" · "), row.at ? " · " : "", age(row.at))),
      row.href ? el("a", { class: "btn small", href: row.href }, "查看") : null)));
  }
  const { queue, details, rows } = state;
  const pick = key => {
    selected = key;
    for (const [k, row] of rows) {
      row.choose.setAttribute("aria-pressed", String(key === k));
      row.card.toggleAttribute("data-selected", key === k);
    }
  };
  const keys = new Set(pending.map(item => item.key));
  const oldIndex = [...queue.children].indexOf(rows.get(selected)?.choose);
  for (const [key, row] of rows) {
    if (keys.has(key)) continue;
    row.choose.remove();
    row.card.remove();
    rows.delete(key);
  }
  for (const [index, item] of pending.entries()) {
    const { owner, open, actions, dismiss, ...model } = item;
    const sig = JSON.stringify([model, open?.getAttribute("href"), actions.map(a => a.textContent)]);
    let row = rows.get(item.key);
    if (row?.sig !== sig || row.owner !== owner) {
      row?.choose.remove();
      row?.card.remove();
      row = { ...entry(item, pick), sig, owner };
      rows.set(item.key, row);
    }
    if (queue.children[index] !== row.choose) queue.insertBefore(row.choose, queue.children[index] || null);
    if (details.children[index] !== row.card) details.insertBefore(row.card, details.children[index] || null);
  }
  const next = Math.max(0, Math.min(oldIndex, pending.length - 1));
  pick(keys.has(selected) ? selected : pending[next]?.key || "");
}
