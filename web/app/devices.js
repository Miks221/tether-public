// The settings page's 设备 tab: one row per paired computer, the devices
// paired to the computer on show, and the key that lives in this browser.

import { el, uiIcon, shortWhen } from "./dom.js";
import * as conn from "./conn.js";
import { deviceLabel, grantCommand, rememberDevices } from "./hosts.js";

let root = null;
let env = null;
let open = "";
let armed = "";
let pop = "";
let moreOpen = false;
let listGen = 0; // a device.list from a draw that has been replaced is dropped
const cachedDevices = new Map();

export function paint(view, next) {
  root = view;
  env = next;
  draw();
}

// nodeFail shows a node error in Chinese. A refusal names the command to run;
// an unknown error keeps the node's words on a muted line.
function nodeFail(e, fallback, action) {
  if (e && e.code === "unauthorized" && action) {
    env.toast(grantCommand(env.device.id, action), "error");
    return;
  }
  const text = typeof env.errorText === "function" ? env.errorText(e) : (e && e.message) || "";
  const raw = e && e.code !== "unauthorized" && typeof env.errorRaw === "function" ? env.errorRaw(e) : "";
  env.toast(text || fallback, "error", raw);
}

function draw() {
  if (!root || !root.isConnected || !env) return;
  const rows = [];
  for (const link of env.links) rows.push(computer(link));
  root.replaceChildren(
    ...rows,
    el("section", { class: "device-local" },
      el("h2", {}, "本机密钥"),
      el("p", { class: "hint", id: "key-storage" }, env.device && env.device.key_storage === "non-exportable" ? "私钥不可导出，由浏览器保管" : "私钥可导出，存在本页的存储里"),
      el("details", { class: "device-more", open: moreOpen, ontoggle: (e) => { moreOpen = e.currentTarget.open; } },
        el("summary", {}, "重置本机密钥", uiIcon("chevron")),
        el("p", { class: "hint" }, "删掉这台设备上的密钥，所有电脑都要重新配对。"),
        el("div", { class: "row" }, env.reset),
      ),
    ),
  );
}

function statusOf(link) {
  return env.knownStatus(link).status || null;
}

function versionOf(status) {
  const v = status && status.update && status.update.current || "";
  return /^[0-9a-f]{8,}$/.test(v) ? v.slice(0, 7) : v;
}

function problems(status) {
  if (!status) return [];
  const out = [];
  const a = status.adapter;
  if (a && !a.patched) out.push("还没打补丁");
  if (a && a.patched && !a.verified) out.push("补丁已失效");
  if (a && a.patched && status.bridge_connected === false) out.push("旁路没连上");
  if (status.update && status.update.state === "failed") out.push("更新失败");
  if (status.hold) out.push("维护暂停中");
  return out.filter((s) => s.length <= 20);
}

function computer(link) {
  const id = link.node.id || "";
  const status = statusOf(link);
  const update = status && status.update || null;
  const name = link.node.name || "电脑";
  const mark = conn.newMark(conn.display(link, { onLine: navigator.onLine, now: Date.now() }).state);
  const head = el("div", { class: "device-row" },
    mark,
    el("button", { class: "device-name", type: "button", "aria-expanded": open === id ? "true" : "false", "aria-label": "展开", onclick: (e) => { e.stopPropagation(); toggle(id); } },
      el("span", { class: "device-name-text" }, name),
      uiIcon("chevron"),
    ),
    versionOf(status) ? el("span", { class: "device-version" }, versionOf(status)) : null,
  );
  if (update && update.available) {
    head.append(el("button", { class: "btn small device-update", type: "button", "aria-label": "更新", title: "更新 tether", onclick: (e) => { e.stopPropagation(); onUpdate(link, update); } }, uiIcon("up")));
  }
  const bad = problems(status);
  if (bad.length) {
    // what is wrong is a line of text; what to do about it is its own button
    head.append(el("span", { class: "device-issue" },
      el("span", { class: "device-problem", title: bad.join(" · ") }, bad.length === 1 ? bad[0] : `${bad.length} 个问题`),
      el("button", { class: "btn small device-bang", type: "button", "data-bang": "1", "aria-expanded": pop === id ? "true" : "false", onclick: (e) => { e.stopPropagation(); pop = pop === id ? "" : id; draw(); } }, "去处理")));
  }
  const body = el("div", { class: "device-body", hidden: open !== id });
  if (open === id) body.append(deviceList(link), autoSwitch(link, update), el("div", { class: "row device-actions" }, unpair(link)));
  const box = el("section", { class: "device-computer" }, head, updateNote(update));
  if (pop === id && bad.length) box.append(popover(link, bad));
  box.append(body);
  return box;
}

function updateNote(update) {
  if (!update) return null;
  if (update.state === "staged") return el("p", { class: "hint" }, "已就位，等 tether 手上没有在途的投递就重启");
  if (update.state === "waiting-idle") return el("p", { class: "hint" }, "等各宿主空闲后重启");
  return null;
}

function toggle(id) {
  open = open === id ? "" : id;
  armed = "";
  draw();
}

function popover(link, bad) {
  const buttons = el("div", { class: "row" });
  if (bad.some((s) => s.includes("补丁"))) {
    buttons.append(el("button", { class: "btn small", type: "button", onclick: (e) => { e.stopPropagation(); onPatch(link); } }, "打补丁"));
  }
  if (bad.includes("更新失败")) {
    buttons.append(el("button", { class: "btn small", type: "button", onclick: (e) => { e.stopPropagation(); onRetry(link); } }, "重试更新"));
  }
  return el("div", { class: "device-pop", onclick: (e) => e.stopPropagation() },
    ...bad.map((s) => el("p", {}, s)),
    buttons);
}

async function onPatch(link) {
  if (!await env.askConfirm("给电脑上的 Cursor 打补丁？会换一把新的桥密钥。")) return;
  try {
    await link.call("cursor.patch", { op: "apply" });
    env.toast("已打补丁");
  } catch (e) {
    nodeFail(e, "没打上", "cursor.patch");
  }
}

async function onRetry(link) {
  try {
    await link.call("node.update.check", { refresh: true });
  } catch (e) {
    nodeFail(e, "没查到");
  }
}

async function onUpdate(link, update) {
  const latest = update.latest || "新版本";
  if (!await env.askConfirm(`更新到 ${latest}？电脑会换上已签名的版本并重启 tether。`)) return;
  try {
    await link.call("node.update.apply", {});
    env.toast("已开始更新");
  } catch (e) {
    nodeFail(e, "没更新", "node.update.apply");
  }
}

function deviceList(link) {
  const box = el("div", { class: "device-list" });
  const key = link.node.id || "";
  const gen = ++listGen;
  const paintRows = (rows) => {
    box.replaceChildren(...(rows.length ? rows.map((d) => deviceRow(link, d)) : [el("p", { class: "hint page-empty" }, "没有设备")]));
  };
  if (cachedDevices.has(key)) paintRows(cachedDevices.get(key));
  else box.append(el("p", { class: "hint" }, "读取中"));
  const apply = (rows) => {
    if (gen !== listGen) return;
    rememberDevices(rows);
    cachedDevices.set(key, rows);
    // rebuilding now would drop the button askConfirm is still watching
    if (!box.isConnected || document.querySelector("dialog[open]")) return;
    paintRows(rows);
  };
  link.call("device.list", {}).then((r) => {
    apply(Array.isArray(r) ? r : []);
  }).catch((e) => {
    if (gen !== listGen || !box.isConnected || document.querySelector("dialog[open]")) return;
    const text = e && e.code === "unauthorized" ? grantCommand(env.device.id, "device.list") : (typeof env.errorText === "function" ? env.errorText(e) : (e && e.message) || "没读到");
    const line = el("p", { class: "hint" }, text || "没读到");
    const raw = e && e.code !== "unauthorized" && typeof env.errorRaw === "function" ? env.errorRaw(e) : "";
    if (raw) line.append(document.createTextNode(" "), el("span", { class: "hint" }, raw));
    box.replaceChildren(line);
  });
  return box;
}

function deviceRow(link, d) {
  const when = [];
  const paired = Number(d.added) || Number(d.paired_at) || 0;
  if (paired) when.push("配对 " + shortWhen(paired));
  const seen = Number(d.last_seen) || 0;
  if (seen) when.push("最近 " + shortWhen(seen));
  const who = el("div", { class: "device-who" },
    el("span", { class: "device-who-name" }, `${deviceLabel(d)} · ${kindOf(d.kind)}`),
    when.length ? el("span", { class: "hint device-when" }, when.join(" · ")) : null,
  );
  const row = el("div", { class: "device-one" }, who);
  if (d.self) row.append(el("span", { class: "hint device-self" }, "本机"));
  else row.append(stepButton("revoke:" + d.id, "撤销", () => revoke(link, d)));
  return row;
}

function kindOf(k) {
  if (k === "phone") return "手机";
  if (k === "cli") return "命令行";
  return "其他";
}

function unpair(link) {
  return stepButton("unpair:" + (link.node.id || ""), "取消配对", () => doUnpair(link));
}

function autoSwitch(link, update) {
  const on = !!(update && update.auto);
  const button = el("button", {
    class: "motion-toggle", type: "button", role: "switch", "aria-checked": on ? "true" : "false",
    onclick: (e) => { e.stopPropagation(); setAuto(link, button, !on); },
  }, el("span", { class: "switch-track", "aria-hidden": "true" }, el("span", { class: "switch-thumb" })));
  return el("div", { class: "motion-setting-row" },
    el("p", { class: "motion-setting-label" }, "自动更新"),
    button);
}

async function setAuto(link, button, on) {
  try {
    await link.call("node.update.auto", { on });
    button.setAttribute("aria-checked", on ? "true" : "false");
    env.toast(on ? "已开启自动更新" : "已关闭自动更新");
  } catch (e) {
    nodeFail(e, "没改成", "node.update.auto");
  }
}

function stepButton(key, label, go) {
  const isArmed = armed === key;
  const shown = isArmed ? "确定？" : label;
  return el("button", {
    class: isArmed ? "btn small danger" : "btn small", type: "button",
    onclick: (e) => {
      e.stopPropagation();
      if (armed !== key) { armed = key; draw(); return; }
      armed = "";
      go();
    },
  }, shown);
}

async function revoke(link, d) {
  if (!await env.askConfirm(`撤销 ${deviceLabel(d)}？它不能再连这台电脑。`)) return;
  try {
    await link.call("device.revoke", { id: d.id });
    const key = link.node.id || "";
    if (cachedDevices.has(key)) cachedDevices.set(key, cachedDevices.get(key).filter((x) => x.id !== d.id));
    env.toast("已撤销");
    draw();
  } catch (e) {
    nodeFail(e, "没撤销", "device.revoke");
  }
}

async function doUnpair(link) {
  const key = link.node.id || "";
  if (!link.ready) {
    if (await env.askConfirm("电脑不在线，只在本机忘掉")) { cachedDevices.delete(key); env.forgetNode(link); }
    return;
  }
  if (!await env.askConfirm("这台电脑会撤销本机，页面也会忘掉它")) return;
  try {
    await link.call("device.unpair", {});
  } catch (e) {
    nodeFail(e, "没取消");
    return;
  }
  cachedDevices.delete(key);
  env.forgetNode(link);
}

document.addEventListener("click", (e) => {
  if (!pop || e.target.closest("dialog")) return;
  pop = "";
  draw();
});
document.addEventListener("keydown", (e) => {
  if (e.key !== "Escape" || !pop) return;
  pop = "";
  draw();
});
