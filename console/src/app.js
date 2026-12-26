// tether 值守端前端：只通过 run_tether 调本机 tether 的固定子命令，二维码由 qr_svg 在本机生成。
const invoke = window.__TAURI__.core.invoke;
const events = window.__TAURI__.event;
const $ = (id) => document.getElementById(id);
const esc = (s) => String(s == null ? "" : s).replace(/[&<>"]/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;" }[c]));

async function run(args, stdin) {
  try {
    return await invoke("run_tether", { args, stdinText: stdin ?? null });
  } catch (e) {
    return { code: -1, stdout: "", stderr: String(e) };
  }
}
function json(out) {
  try {
    return JSON.parse(out.stdout);
  } catch {
    return null;
  }
}
const errText = (r, fallback) => ((r.stderr || r.stdout || "").trim().split("\n").pop() || fallback);

// ---------- 权限目录：中文名称与必要说明（选定稿） ----------
const CATALOG = [
  ["Cursor", "cursor.status", "查看运行状态"],
  ["Cursor", "conversations.list", "查看对话列表"],
  ["Cursor", "conversation.read", "阅读对话内容"],
  ["Cursor", "conversation.subscribe", "实时接收对话进展"],
  ["Cursor", "conversation.send", "发送消息"],
  ["Cursor", "agent.continue", "让对话继续"],
  ["Cursor", "conversation.new", "新建对话并发送"],
  ["Cursor", "conversation.open", "打开已有对话"],
  ["Cursor", "cursor.open", "打开项目文件夹"],
  ["Cursor", "cursor.models", "查看可选模型"],
  ["Cursor", "cursor.model.select", "切换使用的模型", "也会更新新对话的默认模型"],
  ["Cursor", "queue.list", "查看待发送消息"],
  ["Cursor", "queue.prioritize", "把消息移到队首"],
  ["Cursor", "queue.move", "调整消息顺序"],
  ["Cursor", "queue.cancel", "取消待发送消息"],
  ["Cursor", "queue.edit", "编辑待发送消息"],
  ["Cursor", "approval.answer", "同意或拒绝操作请求", "替你回答 Cursor 的执行审批"],
  ["Cursor", "interrupt.handle", "处理报错和协议提示", "包含重试、继续和接受模型协议"],
  ["Cursor", "cursor.dismiss", "关闭提示卡片"],
  ["Cursor", "cursor.restart", "重启 Cursor", "可能打断当前工作"],
  ["Cursor", "cursor.patch", "安装或修复连接组件", "修改本机 Cursor 的连接补丁"],
  ["Kiro", "kiro.status", "查看运行状态"],
  ["Kiro", "kiro.conversations.list", "查看对话列表"],
  ["Kiro", "kiro.conversation.read", "阅读对话内容"],
  ["Kiro", "kiro.conversation.send", "发送消息"],
  ["Kiro", "kiro.conversation.new", "新建对话并发送"],
  ["Kiro", "kiro.conversation.interrupt", "停止当前生成"],
  ["Kiro", "kiro.interaction.respond", "回答提问和操作请求", "包含同意或拒绝执行操作"],
  ["Kiro", "kiro.open", "打开项目文件夹", "可能启动项目配置的工具服务"],
  ["Codex", "codex.status", "查看运行状态"],
  ["Codex", "codex.conversations.list", "查看对话列表"],
  ["Codex", "codex.conversation.read", "阅读对话内容"],
  ["Codex", "codex.conversation.send", "发送消息"],
  ["Codex", "codex.conversation.new", "新建对话并发送", "首轮在受限环境运行，审批发到手机"],
  ["Codex", "codex.conversation.continue", "让中途停下的任务继续", "不发新消息"],
  ["Codex", "codex.conversation.interrupt", "停止当前生成"],
  ["Codex", "codex.interaction.respond", "回答操作请求", "包含仅这一次、本对话都允许和拒绝"],
  ["Codex", "codex.open", "打开项目文件夹"],
  ["通用", "fs.find", "查找电脑上的文件", "仅查已配置的目录，只返回路径"],
  ["通用", "fs.directories", "浏览电脑上的文件夹", "列出此电脑用户可访问的目录名"],
  ["通用", "confirm.list", "查看待确认事项"],
  ["通用", "confirm.read", "阅读确认事项详情"],
  ["通用", "confirm.answer", "同意或拒绝确认事项", "信箱来信另要求合格手机或浏览器"],
  ["通用", "notice.list", "查看通知列表"],
  ["通用", "notice.read", "阅读通知", "打开即标为已读"],
  ["通用", "push.config", "读取通知设置"],
  ["通用", "push.subscribe", "开启消息通知"],
  ["通用", "push.unsubscribe", "关闭消息通知"],
  ["通用", "passkey.register", "登记通行密钥", "以后可用面容或指纹配对新设备"],
  ["通用", "client.metrics", "上报页面打开耗时", "只上报耗时，不包含消息内容"],
  ["通用", "model.ask", "直接向模型提问", "暂未接入", true],
  ["通用", "reply.suggest", "按上下文生成快捷回复", "会把最近几轮摘录发给配置的模型"],
  ["通用", "account.list", "查看号池", "只列账号和状态，不含登录凭据"],
  ["通用", "account.switch", "切换此电脑的 Cursor/Kiro 账号", "用号池里的账号登录此电脑"],
  ["通用", "account.capture", "把此电脑当前登录放进号池", "只回邮箱和状态，不回登录凭据"],
  ["通用", "account.token", "用提供的 Cursor 令牌登录此电脑", "令牌写入号池后用来切换，回复里不含令牌"],
];
const HOSTS = ["Cursor", "Kiro", "Codex", "通用"];
let catalog = CATALOG.slice(); // plus any action tether knows that the table does not
const row = (a) => catalog.find((r) => r[1] === a);

async function loadCapabilities() {
  const r = await run(["capabilities"]);
  if (r.code !== 0) return;
  const known = r.stdout.split("\n").map((l) => l.trim().replace(/^\*\s*/, "")).filter((a) => /^[a-z][a-z0-9._]*$/.test(a));
  for (const a of known) if (!row(a)) catalog.push(["通用", a, a]);
  catalog = catalog.filter((r) => known.length === 0 || known.includes(r[1]));
}

// ---------- 导航 ----------
let pageNow = "devices";
function page(name) {
  if (pageNow === "pair" && name !== "pair") hidePairing();
  pageNow = name;
  document.querySelectorAll("[data-panel]").forEach((p) => (p.hidden = p.dataset.panel !== name));
  document.querySelectorAll(".nav [data-page]").forEach((b) => (b.dataset.page === name ? b.setAttribute("aria-current", "page") : b.removeAttribute("aria-current")));
  $("devicebar").hidden = name !== "devices";
  if (name === "account") loadAccount();
}
document.addEventListener("click", (e) => {
  const b = e.target.closest("[data-page]");
  if (b) page(b.dataset.page);
});

// ---------- 设备权限 ----------
const ICON_PHONE = '<svg viewBox="0 0 24 24" aria-hidden="true"><rect x="6" y="2.5" width="12" height="19" rx="2.5"/><path d="M11 18.5h2"/></svg>';
const ICON_LAPTOP = '<svg viewBox="0 0 24 24" aria-hidden="true"><rect x="4" y="5" width="16" height="11" rx="1.5"/><path d="M2 19.5h20"/></svg>';
const state = { devices: [], sel: null, last: null, busy: false };
const kindOf = (d) => (d.key_storage && d.key_storage !== "exportable" ? "手机或浏览器" : "命令行设备");

async function loadDevices(selectId) {
  const r = await run(["devices", "list", "--json"]);
  if (r.code !== 0) {
    $("node-state").textContent = "· 节点没有运行";
    state.devices = [];
    renderDevices();
    setFeedback(errText(r, "读取设备失败"), true);
    return false;
  }
  $("node-state").textContent = "· 节点在运行";
  const j = json(r);
  state.devices = Array.isArray(j) ? j : [];
  if (selectId) state.sel = selectId;
  if (!state.devices.some((d) => d.id === state.sel)) state.sel = state.devices[0] ? state.devices[0].id : null;
  renderDevices();
  return true;
}

function current() {
  return state.devices.find((d) => d.id === state.sel) || null;
}

function renderDevices() {
  const bar = $("devicebar");
  bar.innerHTML = "";
  for (const d of state.devices) {
    const b = document.createElement("button");
    b.type = "button";
    b.className = "device";
    b.setAttribute("aria-pressed", String(d.id === state.sel));
    b.innerHTML = (d.key_storage && d.key_storage !== "exportable" ? ICON_PHONE : ICON_LAPTOP) +
      `<span><strong>${esc(d.name || d.id)}</strong><small>${esc(kindOf(d))}</small></span><span class="tick" aria-hidden="true">✓</span>`;
    b.onclick = () => {
      state.sel = d.id;
      state.last = null;
      $("remove-confirm").hidden = true;
      renderDevices();
      setFeedback("");
    };
    bar.appendChild(b);
  }
  const d = current();
  $("devices-empty").hidden = !!d;
  $("devices-body").hidden = !d;
  if (!d) return;
  const grants = new Set(d.grants || []);
  $("dev-name").textContent = d.name || d.id;
  $("dev-kind").textContent = kindOf(d);
  $("dev-total").textContent = catalog.filter((r) => grants.has(r[1])).length;
  $("dev-of").textContent = `/ ${catalog.length} 项已授权`;
  $("undo").hidden = !state.last;
  $("groups").innerHTML = HOSTS.map((host) => {
    const rows = catalog.filter((r) => r[0] === host);
    if (!rows.length) return "";
    const on = rows.filter((r) => grants.has(r[1])).length;
    return `<section class="group" data-host="${host}"><div class="grouphead"><h2>${host}</h2><span class="groupcount">${on} / ${rows.length} 已允许</span></div><div class="permissions">` +
      rows.map((r) => {
        const dis = !!r[4];
        return `<label class="perm${dis ? " unavailable" : ""}"><input type="checkbox" data-action="${esc(r[1])}"${grants.has(r[1]) ? " checked" : ""}${dis ? " disabled" : ""}><span><span class="label">${esc(r[2])}</span>${r[3] ? `<span class="help">${esc(r[3])}</span>` : ""}</span></label>`;
      }).join("") + "</div></section>";
  }).join("");
}

function setFeedback(text, isErr) {
  $("feedback").innerHTML = isErr ? `<span class="err">${esc(text)}</span>` : esc(text);
}

// grant or ungrant one action; the box keeps its new state only when the
// node confirms it, otherwise it goes back
async function setGrant(d, action, on, isUndo) {
  state.busy = true;
  const r = await run(["devices", on ? "grant" : "ungrant", d.id, action, "--json"]);
  state.busy = false;
  const name = (row(action) || [, , action])[2];
  if (r.code !== 0) {
    renderDevices();
    setFeedback(`没有改成：${name}（${errText(r, "节点拒绝")}）`, true);
    return;
  }
  const j = json(r);
  if (j && Array.isArray(j.grants)) d.grants = j.grants;
  else d.grants = on ? [...new Set([...(d.grants || []), action])] : (d.grants || []).filter((a) => a !== action);
  state.last = isUndo ? null : { id: d.id, action, before: !on };
  renderDevices();
  setFeedback(isUndo ? "已撤回上一次改动" : `${on ? "已允许" : "已取消"}：${name}`);
}

$("groups").addEventListener("change", (e) => {
  const box = e.target.closest("[data-action]");
  const d = current();
  if (!box || !d) return;
  if (state.busy) {
    box.checked = !box.checked;
    return;
  }
  box.closest(".perm").classList.add("busy");
  setGrant(d, box.dataset.action, box.checked, false);
});
$("undo").onclick = () => {
  const l = state.last;
  const d = l && state.devices.find((x) => x.id === l.id);
  if (d && !state.busy) setGrant(d, l.action, l.before, true);
};
$("remove").onclick = () => ($("remove-confirm").hidden = false);
$("remove-cancel").onclick = () => ($("remove-confirm").hidden = true);
$("remove-final").onclick = async () => {
  const d = current();
  if (!d) return;
  const r = await run(["devices", "revoke", d.id]);
  $("remove-confirm").hidden = true;
  if (r.code !== 0) {
    setFeedback(`没有移除：${errText(r, "节点拒绝")}`, true);
    return;
  }
  state.last = null;
  await loadDevices();
  setFeedback(`已移除：${d.name || d.id}`);
};

// ---------- 连接设备 ----------
let pairTimer = null;
let pairPoll = null;
let pairKnown = new Set();

function hidePairing() {
  clearInterval(pairTimer);
  clearInterval(pairPoll);
  pairTimer = pairPoll = null;
  $("qr").innerHTML = "";
  $("qr").hidden = true;
  $("scan-idle").hidden = false;
  $("scan-meta").textContent = "";
  $("code-alt").hidden = true;
  $("pair-code").textContent = "";
  $("pair-issue").textContent = "生成二维码";
}

$("pair-issue").onclick = async () => {
  hidePairing();
  $("pair-feedback").hidden = true;
  $("pair-issue").disabled = true;
  const r = await run(["pair", "--no-wait", "--json"]);
  $("pair-issue").disabled = false;
  const j = json(r);
  if (r.code !== 0 || !j) {
    showPairFeedback(`没有生成：${errText(r, "节点没有运行")}`, true);
    return;
  }
  if (j.fingerprint) $("fingerprint").textContent = j.fingerprint;
  if (j.code) {
    $("pair-code").textContent = j.code;
    $("code-alt").hidden = false;
  }
  if (j.link) {
    try {
      $("qr").innerHTML = await invoke("qr_svg", { text: j.link });
      $("qr").hidden = false;
      $("scan-idle").hidden = true;
    } catch (e) {
      showPairFeedback(`二维码生成失败：${e}`, true);
    }
  } else {
    showPairFeedback(j.link_error ? `没有二维码：${j.link_error}；可以用配对码` : "没有配置 relay，只能用配对码", true);
  }
  const until = j.link_expires_at || j.expires_at;
  const tick = () => {
    const left = Math.max(0, Math.round((until - Date.now()) / 1000));
    $("scan-meta").textContent = left > 0 ? `一次性 · ${Math.floor(left / 60)}:${String(left % 60).padStart(2, "0")} 后失效` : "已失效，请重新生成";
    if (left <= 0) {
      $("qr").hidden = true;
      $("scan-idle").hidden = false;
      clearInterval(pairTimer);
      clearInterval(pairPoll);
    }
  };
  if (until) {
    tick();
    pairTimer = setInterval(tick, 1000);
  }
  $("pair-issue").textContent = "重新生成";
  pairKnown = new Set(state.devices.map((d) => d.id));
  pairPoll = setInterval(async () => {
    const lr = await run(["devices", "list", "--json"]);
    const list = json(lr);
    if (!Array.isArray(list)) return;
    const fresh = list.find((d) => !pairKnown.has(d.id));
    if (!fresh) return;
    hidePairing();
    await loadDevices(fresh.id);
    page("devices");
    setFeedback(`已连接：${fresh.name || fresh.id}，请检查它的权限`);
  }, 3000);
};

function showPairFeedback(text, isErr) {
  const el = $("pair-feedback");
  el.textContent = text;
  el.classList.toggle("err", !!isErr);
  el.hidden = false;
}

// ---------- Kiro 账号 ----------
let droppedPath = null;
let fileText = null;
let accounts = [];

if (events) {
  events.listen("tauri://drag-enter", () => document.body.classList.add("dragover"));
  events.listen("tauri://drag-leave", () => document.body.classList.remove("dragover"));
  events.listen("tauri://drag-drop", (e) => {
    document.body.classList.remove("dragover");
    const p = ((e.payload && e.payload.paths) || [])[0];
    if (!p) return;
    page("account");
    droppedPath = p;
    fileText = null;
    $("acct-input").value = "";
    note("已选文件：" + p.split(/[\\/]/).pop());
    parse();
  });
}
$("acct-file").onchange = (e) => {
  const f = e.target.files && e.target.files[0];
  if (!f) return;
  const reader = new FileReader();
  reader.onload = () => {
    fileText = String(reader.result || "");
    droppedPath = null;
    $("acct-input").value = "";
    note("已选文件：" + f.name);
    parse();
  };
  reader.readAsText(f);
  e.target.value = "";
};
$("acct-input").addEventListener("input", () => {
  if ($("acct-input").value.trim()) {
    droppedPath = fileText = null;
    note("");
  }
});
function note(t) {
  $("drop-note").textContent = t;
  $("drop-note").hidden = !t;
}
function input() {
  if (droppedPath) return { args: ["--file", droppedPath], stdin: null };
  if (fileText) return { args: [], stdin: fileText };
  const t = $("acct-input").value.trim();
  return t ? { args: [], stdin: t } : null;
}
function clearInput() {
  $("acct-input").value = "";
  droppedPath = fileText = null;
  note("");
  accounts = [];
  $("acct-list").innerHTML = "";
  $("switch-area").hidden = true;
}
function out(lines) {
  $("acct-out").innerHTML = lines.map((l) => `<div class="${l.cls || ""}">${esc(l.text)}</div>`).join("");
}

async function parse() {
  const inp = input();
  if (!inp) {
    out([{ cls: "err", text: "先粘贴账号 JSON，或选择、拖入账号文件" }]);
    return;
  }
  const r = await run(["kiro", "account", "parse", "--json", ...inp.args], inp.stdin);
  const j = json(r);
  accounts = Array.isArray(j) ? j : [];
  $("acct-list").innerHTML = accounts.map((a, i) =>
    `<label class="acct-opt"><input type="radio" name="acct" value="${a.index}"${i === 0 ? " checked" : ""}><span class="email">${esc(a.email || "邮箱待核验")}</span><span class="tag">${a.kind === "builder_id" ? "Builder ID" : esc(a.provider)}</span></label>`).join("");
  $("switch-area").hidden = !accounts.length;
  out(accounts.length ? [] : [{ cls: "err", text: errText(r, "没有找到账号") }]);
}
$("btn-parse").onclick = parse;

$("t-cli").onchange = () => {
  if (!$("t-cli").checked) $("t-crew").checked = false;
};
$("t-crew").onchange = () => {
  if ($("t-crew").checked) $("t-cli").checked = true;
};

const TARGET = { ide: "桌面应用", cli: "命令行工具", crew: "Crew" };
const REASON = { follows_cli: "跟随命令行工具", crew_has_own_login: "Crew 有自己的登录，没有改动", write_failed: "写入失败，已恢复原登录", restored: "已恢复" };
const targetLines = (ts) => (ts || []).map((t) => ({
  cls: t.action === "written" ? "ok" : t.action === "error" ? "err" : "warn",
  text: `${TARGET[t.target] || t.target}：${t.action === "written" ? "已切换" : t.action === "error" ? "失败" : "未改动"}${t.reason && REASON[t.reason] ? "（" + REASON[t.reason] + "）" : ""}`,
}));

$("btn-switch").onclick = async () => {
  const inp = input();
  if (!inp) return;
  const targets = ["ide", "cli", "crew"].filter((t) => $("t-" + t).checked);
  if (!targets.length) {
    out([{ cls: "err", text: "至少勾选一个要切换的应用" }]);
    return;
  }
  const picked = document.querySelector('input[name="acct"]:checked');
  const args = ["kiro", "account", "switch", "--json", "--targets", targets.join(",")];
  if (picked) args.push("--pick", picked.value);
  $("btn-switch").disabled = true;
  out([{ text: "正在刷新并核验账号…" }]);
  const r = await run([...args, ...inp.args], inp.stdin);
  $("btn-switch").disabled = false;
  const j = json(r);
  const lines = [];
  if (j && j.account) {
    lines.push({ text: `账号：${j.email || "邮箱未知"}` + (j.verified && j.subscription ? ` · ${j.subscription}` : "") + (j.verified && j.usage ? ` · 用量 ${j.usage}` : "") });
    lines.push(...targetLines(j.targets));
  }
  if (r.code !== 0) lines.push({ cls: "err", text: errText(r, "切换失败") });
  out(lines);
  if (j && (j.targets || []).some((t) => t.action === "written")) {
    clearInput();
    loadAccount();
  }
};

$("btn-undo").onclick = async () => {
  const r = await run(["kiro", "account", "undo", "--json"]);
  const j = json(r);
  if (!j) {
    out([{ cls: "warn", text: errText(r, "没有可恢复的登录") }]);
    return;
  }
  out([{ cls: "ok", text: "已恢复上次登录" }, ...targetLines(j.targets)]);
  loadAccount();
};

const when = (s) => new Date(s).toLocaleString("zh-CN", { hour12: false, month: "numeric", day: "numeric", hour: "2-digit", minute: "2-digit" });
const PROVIDER = { github: "GitHub", google: "Google" };
function idLine(v) {
  if (!v || !v.present) return "未登录";
  const p = v.kind === "builder_id" ? "Builder ID" : PROVIDER[String(v.provider || "").toLowerCase()] || v.provider || "社交登录";
  return p + (v.expires ? ` · 令牌到 ${when(v.expires)}` : "");
}
async function loadAccount() {
  const r = await run(["kiro", "account", "status", "--json"]);
  const j = json(r);
  if (!j) {
    $("acct-current").textContent = "读取失败";
    $("acct-current-sub").textContent = errText(r, "");
    return;
  }
  const last = j.last_switch;
  $("acct-current").textContent = (last && last.email) || (j.ide && j.ide.present ? "当前登录" : "没有登录");
  $("acct-current-sub").textContent = [last ? `上次切换 ${when(last.at)}` : "", j.same_account ? "桌面应用与命令行工具是同一账号" : j.ide && j.cli && j.ide.present && j.cli.present ? "桌面应用与命令行工具不是同一账号" : ""].filter(Boolean).join(" · ");
  const crew = { follows_cli: "跟随命令行工具", own_login: "有自己的登录", not_installed: "没有安装" }[j.crew] || j.crew;
  $("acct-rows").innerHTML = `<div><b>桌面应用</b>${esc(idLine(j.ide))}</div><div><b>命令行工具</b>${esc(idLine(j.cli))}</div><div><b>Crew</b>${esc(crew)}</div>`;
}

// ---------- 启动 ----------
(async () => {
  await loadCapabilities();
  await loadDevices();
  page("devices");
})();
