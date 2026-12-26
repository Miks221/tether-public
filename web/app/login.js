// The tools page's 登录 section: one computer, one of four apps, then
// copy another computer's current sign-in, pick a pool entry, or paste.
// Pasted text is never written to storage, the cache, drafts, the URL,
// the console, a toast or an error.

import { el, switchField, uiIcon } from "./dom.js";
import { menuSelect } from "./dropdown.js";
import * as conn from "./conn.js";
import { cursorUsageChanged } from "./usage.js";

const APPS = [
  ["cursor", "Cursor"],
  ["kiro", "Kiro"],
  ["antigravity", "Antigravity"],
  ["codex", "Codex"],
];

const HEALTH = { ok: "可用", expired: "已过期", rejected: "被拒绝" };

let env = null;
let root = null;
let loadSeq = 0;
let loginPoll = 0;
let loginLink = ""; // the login URL, only in this closure
let restartArgs = null; // the switch to retry with restart; not stored
let lists = new Map(); // node id -> { fail, apps }

function clearLoginMemory() {
  loginPoll += 1;
  loginLink = "";
  restartArgs = null;
  const link = document.getElementById("login-link");
  if (link) {
    link.textContent = "";
    link.hidden = true;
  }
  const expect = document.getElementById("login-expect");
  if (expect) expect.value = "";
  const fail = document.getElementById("login-fail");
  if (fail) {
    fail.hidden = true;
    fail.textContent = "";
  }
  const again = document.getElementById("login-restart-switch");
  if (again) again.hidden = true;
}

export function unmountLogin() {
  loadSeq += 1;
  clearLoginMemory();
  clearPaste();
  env = null;
  root = null;
  lists = new Map();
}

export function mountLogin(next) {
  unmountLogin();
  env = next;
  const app = "cursor";
  const bar = el("div", { class: "status-tabs", role: "tablist", "aria-label": "应用" });
  for (const [id, label] of APPS) {
    bar.append(el("button", { type: "button", class: "status-tab", role: "tab", "data-app": id, "aria-selected": String(id === app) }, label));
  }
  const nodeSel = menuSelect({ id: "login-node", "aria-label": "电脑" });
  const pick = menuSelect({ id: "login-pick", "aria-label": "切到" });
  const paste = el("textarea", {
    id: "login-paste",
    hidden: true,
    rows: "6",
    maxlength: "65536",
    autocomplete: "off",
    autocapitalize: "off",
    autocorrect: "off",
    spellcheck: "false",
  });
  const restart = el("input", { type: "checkbox", id: "login-restart" });
  const cli = el("input", { type: "checkbox", id: "login-cli" });
  const restartRow = switchField(restart, "先关掉应用再写入", { class: "account-check" });
  const cliRow = switchField(cli, "同时写入 Cursor CLI", { class: "account-check" });
  const expectEl = el("input", {
    id: "login-expect",
    type: "email",
    inputmode: "email",
    placeholder: "name@example.com",
    "aria-describedby": "login-expect-help",
    maxlength: "254",
    autocomplete: "off",
    autocapitalize: "off",
    autocorrect: "off",
    spellcheck: "false",
  });
  const expectLabel = el("label", { id: "login-expect-label", for: "login-expect" }, "指定登录邮箱（可选）");
  const go = el("button", { class: "btn primary", type: "button", id: "login-go", "data-needs-node": true }, "切换");
  const linkGo = el("button", { class: "btn", type: "button", id: "login-link-go" }, "获取登录链接");
  const restartBtn = el("button", { class: "btn", type: "button", id: "login-restart-switch", hidden: true }, "重启换号");
  const via = el("p", { id: "login-via", class: "hint", hidden: true });
  const note = el("p", { id: "login-switch-note", class: "hint", hidden: true }, "批准后会重启 Cursor");
  const linkEl = el("p", { id: "login-link", class: "hint", hidden: true });
  const fail = el("p", { id: "login-fail", class: "badge bad", hidden: true });
  const linkOptions = el("details", { id: "login-link-options", class: "login-link-options" },
    el("summary", {}, uiIcon("chevron"), "浏览器登录"),
    el("p", { class: "hint" }, "通过浏览器登录新的 Cursor 账号。"),
    expectLabel,
    expectEl,
    el("p", { id: "login-expect-help", class: "hint" }, "用于核对本次登录的账号，留空不限定邮箱。"),
    el("div", { class: "row" }, linkGo),
    via,
    note,
    linkEl,
    fail,
  );

  root = el(
    "section",
    { id: "account-section" },
    el("h2", {}, "登录"),
    el("p", { class: "hint" }, "把另一台在线电脑的登录、号池条目或粘贴的会话切到目标电脑。"),
    bar,
    el("div", { class: "account-panel" },
      el("label", {}, "电脑", nodeSel),
      el("label", {}, "切到", pick),
      paste,
      restartRow,
      cliRow,
      el("div", { class: "row mt-2" }, go, restartBtn),
      linkOptions,
    ),
  );

  const selectedApp = () => bar.querySelector('.status-tab[aria-selected="true"]')?.dataset.app || "cursor";

  const computers = () => (env.links || []).filter((l) => l?.node?.id && !l.guest);

  const fillNodes = () => {
    const before = nodeSel.value;
    const prefer = before || env.cur()?.node?.id || "";
    const rows = computers();
    nodeSel.replaceChildren(...rows.map((l) => el("option", { value: l.node.id }, l.node.name || "电脑")));
    if (prefer && [...nodeSel.options].some((o) => o.value === prefer)) nodeSel.value = prefer;
    else if (rows.length) nodeSel.value = rows[0].node.id;
    // a refresh that lands on a different computer drops the saved retry
    if (before && nodeSel.value !== before) dropRestart();
  };

  const showPaste = () => {
    paste.hidden = pick.value !== "paste";
    if (paste.hidden) paste.value = "";
  };

  const syncChecks = () => {
    const a = selectedApp();
    const cursor = a === "cursor";
    restartRow.hidden = a === "kiro";
    cliRow.hidden = !cursor;
    linkOptions.hidden = !cursor;
    if (restartRow.hidden) restart.checked = false;
    if (cliRow.hidden) cli.checked = false;
    if (!cursor) {
      expectEl.value = "";
      linkOptions.open = false;
    }
  };

  const fillPick = () => {
    const before = pick.value;
    const a = selectedApp();
    const nid = nodeSel.value;
    const rec = lists.get(nid);
    const failed = !rec || rec.fail;
    const card = (rec && rec.apps && rec.apps[a]) || {};
    const current = card.current;
    const keep = pick.value;
    const opts = [];
    let currentLabel = "当前：读不到";
    if (!failed) currentLabel = current ? `当前：${current.email || "该账号"}` : "当前：未登录";
    opts.push(el("option", { value: "", disabled: true }, currentLabel));
    for (const link of computers()) {
      if (link.node.id === nid || !link.ready) continue;
      const other = lists.get(link.node.id);
      if (!other || other.fail) continue;
      const oc = other.apps?.[a]?.current;
      if (!oc) continue;
      opts.push(el("option", { value: "copy:" + link.node.id }, `复制 ${link.node.name || "电脑"} 的登录（${oc.email || "该账号"}）`));
    }
    for (const e of card.entries || []) {
      const bits = ["号池", e.email || "该账号", HEALTH[e.health] || ""];
      if (current && e.id === current.id) bits.push("在用");
      opts.push(el("option", { value: "pool:" + e.id }, bits.filter(Boolean).join(" · ")));
    }
    opts.push(el("option", { value: "paste" }, "粘贴登录…"));
    pick.replaceChildren(...opts);
    if (keep && [...pick.options].some((o) => o.value === keep && !o.disabled)) pick.value = keep;
    else pick.selectedIndex = 0;
    showPaste();
    if (before && pick.value !== before) dropRestart();
  };

  const load = async () => {
    const seq = ++loadSeq;
    fillNodes();
    const jobs = computers().map(async (link) => {
      const id = link.node.id;
      if (!link.ready) return [id, { fail: true, apps: {} }];
      try {
        const r = await env.callGuarded(link, "account.list", {}, env.device?.id);
        return [id, { fail: false, apps: (r && r.apps) || {} }];
      } catch {
        return [id, { fail: true, apps: {} }];
      }
    });
    const rows = await Promise.all(jobs);
    if (seq !== loadSeq || !root) return;
    lists = new Map(rows);
    fillPick();
  };

  const extraArgs = (a) => {
    const o = {};
    if (a !== "kiro" && restart.checked) o.restart = true;
    if (a === "cursor" && cli.checked) o.targets = ["desktop", "cli"];
    return o;
  };

  const callManual = async (link, action, args) => {
    if (!link?.ready) throw new Error(conn.NOT_CONNECTED);
    const { callGuarded, device } = env;
    const refreshUsage = read => {
      void cursorUsageChanged(link, read).catch(() => console.warn("[usage] cache unavailable"));
    };
    let reply;
    try {
      reply = await callGuarded(link, action, args, device?.id, { manual: true });
    } catch (err) {
      if (action === "account.paste" && err?.message === "cursor-desktop-written-incomplete") refreshUsage(null);
      throw err;
    }
    const result = action === "account.login" ? reply?.result : reply;
    const changed = action === "account.paste"
      ? result?.app === "cursor" && result.targets?.includes("desktop")
      : result?.entry?.app === "cursor" && result.targets?.some(t => t.target === "desktop" && t.action === "written");
    const uncertain = result?.entry?.app === "cursor" && result.targets?.some(t =>
      t.target === "desktop" && t.action === "error" && t.method === "restart");
    if (changed || uncertain) {
      const read = () => callGuarded(link, "usage.get", { app: "cursor", refresh: true }, device?.id);
      refreshUsage(changed ? read : null);
    }
    return reply;
  };

  // 重启换号 retries what the page showed when needs-restart came back; any
  // change to the app, computer, pick or checks makes that retry stale
  const dropRestart = () => {
    restartArgs = null;
    restartBtn.hidden = true;
  };

  bar.addEventListener("click", (e) => {
    const tab = e.target.closest(".status-tab");
    if (!tab || !bar.contains(tab)) return;
    for (const t of bar.querySelectorAll(".status-tab")) t.setAttribute("aria-selected", String(t === tab));
    paste.value = "";
    dropRestart();
    syncChecks();
    fillPick();
    void load();
  });
  nodeSel.addEventListener("change", () => {
    paste.value = "";
    dropRestart();
    fillPick();
    void load();
  });
  pick.addEventListener("change", () => {
    dropRestart();
    showPaste();
  });
  restart.addEventListener("change", dropRestart);
  cli.addEventListener("change", dropRestart);
  const showError = (err) => {
    if (conn.notConnected(err)) throw err;
    throw Object.assign(new Error(friendlyError(err)), { code: err && err.code });
  };

  go.addEventListener("click", (e) => env.busy(e.currentTarget, async () => {
    try {
      await run();
    } catch (err) {
      showError(err);
    }
  }));

  linkGo.addEventListener("click", (e) => env.busy(e.currentTarget, async () => {
    try {
      await startLink();
    } catch (err) {
      showError(err);
    }
  }));

  restartBtn.addEventListener("click", (e) => env.busy(e.currentTarget, async () => {
    try {
      const dest = computers().find((l) => l.node.id === nodeSel.value) || null;
      const args = restartArgs;
      if (!dest?.ready || !args?.key) throw new Error(conn.NOT_CONNECTED);
      if (!(await env.askConfirm("先关掉这台电脑上的 Cursor 再写入？没保存的编辑会丢。"))) {
        dropRestart();
        return;
      }
      const retry = { key: args.key, app: args.app || "cursor", restart: true };
      if (Array.isArray(args.targets)) retry.targets = args.targets;
      const result = await callManual(dest, "account.switch", retry);
      if (env !== next) return;
      wrote(result);
      dropRestart();
      env.toast(`已切到 ${result?.entry?.email || "该账号"} · ${dest.node.name || "电脑"}`);
      await load();
    } catch (err) {
      showError(err);
    }
  }));

  function loginFailText(r) {
    const err = r?.error || "";
    if (err.includes("没等到新账号邮箱")) return "没等到新账号邮箱";
    if (err.includes("另一个账号") || err.includes("缓存邮箱")) return "Cursor 缓存邮箱要变成另一个账号，这次登录才算完成";
    return err || "登录没有完成";
  }

  async function startLink() {
    const dest = computers().find((l) => l.node.id === nodeSel.value) || null;
    if (!dest?.ready) throw new Error(conn.NOT_CONNECTED);
    const args = { app: "cursor", ...extraArgs("cursor") };
    const expect = expectEl.value.trim();
    if (expect) args.expect = expect;
    const ans = await callManual(dest, "account.login", args);
    if (env !== next) return;
    loginLink = String(ans?.url || "");
    via.hidden = false;
    via.textContent = String(ans?.via || "");
    note.hidden = ans?.switch !== "restart";
    linkEl.hidden = loginLink === "";
    linkEl.textContent = loginLink;
    fail.hidden = true;
    fail.textContent = "";
    const seq = ++loginPoll;
    const id = ans?.login_id;
    if (!id) return;
    const watch = async () => {
      while (seq === loginPoll && root) {
        let r;
        try {
          r = await callManual(dest, "account.login", { login_id: id, wait_ms: 5000 });
        } catch {
          return;
        }
        if (seq !== loginPoll || !root || !r) return;
        if (r.switch === "restart" && ans?.switch !== "restart") {
          note.hidden = false;
          note.textContent = "已改走重启";
        } else if (r.switch === "cold") {
          note.hidden = true;
        }
        if (r.state === "pending") continue;
        loginLink = "";
        linkEl.textContent = "";
        linkEl.hidden = true;
        if (r.state === "failed" && r.reason === "mismatch") {
          fail.hidden = false;
          fail.textContent = "换号失败：" + (r.error || "桌面已是批准者的号");
          return;
        }
        if (r.reason === "unavailable") {
          fail.hidden = false;
          fail.textContent = r.error || "维护暂停，现在不能换号";
          return;
        }
        if (r.state === "done") {
          env.toast("登录完成");
          await load();
          return;
        }
        fail.hidden = false;
        fail.textContent = loginFailText(r);
        return;
      }
    };
    void watch();
  }

  async function run() {
    const a = selectedApp();
    const dest = computers().find((l) => l.node.id === nodeSel.value) || null;
    if (!dest?.ready) throw new Error(conn.NOT_CONNECTED);
    const v = pick.value;
    if (!v) throw new Error("选一个要切到的登录");
    dropRestart();
    if (a !== "kiro" && restart.checked) {
      const name = APPS.find(([id]) => id === a)?.[1] || a;
      if (!(await env.askConfirm(`先关掉这台电脑上的 ${name} 再写入？没保存的编辑会丢。`))) return;
    }
    const switchTo = async (args) => {
      try {
        return await callManual(dest, "account.switch", args);
      } catch (err) {
        const msg = String((err && err.message) || "").trim();
        if (msg === "needs-restart") {
          restartArgs = { key: args.key, app: args.app || "cursor" };
          if (Array.isArray(args.targets)) restartArgs.targets = [...args.targets];
          restartBtn.hidden = false;
          return null;
        }
        throw err;
      }
    };

    let result;
    let email = "";
    let detected = a;
    if (v === "paste") {
      const text = paste.value;
      if (!text.trim()) throw new Error("先把登录内容粘贴进来");
      result = await callManual(dest, "account.paste", { text, ...extraArgs(a) });
      email = result?.email || "";
      if (result?.app) detected = result.app;
    } else if (v.startsWith("copy:")) {
      const src = computers().find((l) => l.node.id === v.slice(5));
      if (!src) throw new Error("来源电脑不在了");
      const added = await callManual(src, "account.capture", { app: a });
      const entry = (added?.entries || [])[0];
      if (!entry?.id) throw new Error("来源电脑没有读到可同步的登录");
      reachedCloud(added);
      result = await switchTo({ key: entry.id, app: entry.app || a, ...extraArgs(a) });
      if (!result) return;
      email = entry.email || "";
    } else if (v.startsWith("pool:")) {
      result = await switchTo({ key: v.slice(5), app: a, ...extraArgs(a) });
      if (!result) return;
      email = result?.entry?.email || "";
      if (!email) {
        const rec = lists.get(dest.node.id);
        const hit = (rec?.apps?.[a]?.entries || []).find((e) => e.id === v.slice(5));
        if (hit) email = hit.email || "";
      }
    } else {
      throw new Error("选一个要切到的登录");
    }
    if (env !== next) return;
    wrote(result);
    const who = email || "该账号";
    const pc = dest.node.name || "电脑";
    const lines = [`已切到 ${who} · ${pc}`];
    if (v === "paste" && detected && detected !== a) lines[0] += ` · ${APPS.find(([id]) => id === detected)?.[1] || detected}`;
    for (const n of notesOf(result)) {
      if (n === "codex-custom-provider") lines.push("这台电脑的 Codex 用的是自定义 provider，这个登录不影响当前模型");
      if (n === "fresh-entry") lines.push("Antigravity 之前没在这台电脑登录过，打开后可能要再确认一次");
    }
    env.toast(lines.join("。"));
    paste.value = "";
    pick.value = "";
    showPaste();
    await load();
  }

  fillNodes();
  syncChecks();
  fillPick();
  void load();
  return root;
}

function notesOf(result) {
  const out = [];
  if (result?.note) out.push(result.note);
  if (Array.isArray(result?.notes)) out.push(...result.notes);
  return out;
}

function reachedCloud(added) {
  const sync = added?.sync;
  if (!sync?.cloud) throw new Error("来源电脑没有连上号池云端，同步不过去");
  if (!sync.online || sync.dirty) throw new Error("登录留在来源电脑上了，云端没同步上，目标还切不了");
}

function wrote(result) {
  const failed = (result?.targets || []).filter((t) => t && t.action === "error");
  if (!failed.length) return;
  const why = failed.map((t) => String(t.reason || "").replace(/eyJ[A-Za-z0-9_-]+/g, "…")).filter(Boolean).join("；");
  throw new Error(why ? `写入没完成：${why}` : "写入没完成");
}

function clearPaste() {
  const t = document.getElementById("login-paste");
  if (t) t.value = "";
}

function friendlyError(e) {
  const code = e && e.code;
  const msg = String((e && e.message) || "");
  const detail = String((e && e.detail) || "");
  // the node answers these with one fixed word; a longer sentence that
  // happens to contain the word is something else and is shown as it is
  const word = (detail || msg).trim();
  if (code === "unauthorized" || msg.includes("tether devices grant")) return msg;
  if (word === "running") return "应用开着，勾上「先关掉应用再写入」再试";
  if (word === "still-running") return "应用没能退出，手动关掉它再试";
  if (word === "busy") return "Codex 有对话在生成，等它结束再切";
  if (word === "cursor-desktop-written-incomplete") return "Cursor 桌面登录已写入，但后续操作失败。请检查应用是否已启动、账号是否已保存。";
  if (word === "unrecognized") return "没认出这是哪个应用的登录";
  if (word === "unsupported") return "这台电脑上还不支持切这个应用";
  return msg || "失败";
}
