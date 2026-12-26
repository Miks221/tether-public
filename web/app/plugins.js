// The tools page's 插件 section. A plugin's name, message, field, cell and
// manifest string is text from another program: it is only ever placed as a
// text node, never as HTML and never through the Markdown renderer.
// Grants stay on the computer; this page only shows the command.

import { menuSelect } from "./dropdown.js";

export const PLUGIN_RELOAD_MS = 300;
export const PLUGIN_POLL_MS = 10000;
export const PLUGIN_GIVE_UP_MS = 10 * 60 * 1000;

const TEXT_MAX = 500;
const ROW_MAX = 100;
const PATTERN_MAX = 256;
const ID_RE = /^[a-z][a-z0-9-]{1,31}$/;
const ACTION_RE = /^[a-z][a-z0-9_-]{0,31}$/;
const PARAM_RE = /^[a-z][a-z0-9_]{0,31}$/;
const JOB_RE = /^[A-Za-z0-9_-]{1,64}$/;

const STATUS_TEXT = {
  running: "运行中",
  stopped: "未运行",
  disabled: "已停用",
  tampered: "已被改动",
  broken: "握手失败",
  crashed: "已崩溃",
};

// pluginPlain is one plugin value as the page shows it: control characters
// become spaces, and a single value stops at 500 characters (code points).
export function pluginPlain(value) {
  if (value == null) return "";
  let s;
  if (typeof value === "string") s = value;
  else if (typeof value === "number" || typeof value === "boolean") s = String(value);
  else {
    try {
      s = JSON.stringify(value);
    } catch {
      s = "";
    }
  }
  if (!s) return "";
  s = s.replace(/[\u0000-\u001F\u007F\u0080-\u009F]/g, " ");
  const chars = Array.from(s);
  if (chars.length > TEXT_MAX) s = chars.slice(0, TEXT_MAX).join("");
  return s;
}

// deviceGrantName is the identifier the page already uses for this device:
// the id other grant commands use, else its name, else a placeholder.
export function deviceGrantName(device) {
  const id = device && typeof device.id === "string" ? device.id.trim() : "";
  const name = device && typeof device.name === "string" ? device.name.trim() : "";
  const raw = id || name;
  if (!raw) return "<设备>";
  return pluginPlain(raw);
}

export function grantCommand(device, pluginId, action) {
  const id = ID_RE.test(pluginId) ? pluginId : pluginPlain(pluginId);
  const name = ACTION_RE.test(action) ? action : pluginPlain(action);
  return `tether devices grant ${deviceGrantName(device)} plugin.${id}.${name}`;
}

// listIsAbsent is an older node, or one that has not granted plugin.list.
// Both look the same from the page: unauthorized, unsupported, or an
// unknown-action / not-granted message. The section stays hidden.
export function listIsAbsent(error) {
  const code = error && error.code;
  if (code === "unauthorized" || code === "unsupported") return true;
  const msg = String((error && error.message) || "");
  return /unknown action/i.test(msg) || /not granted/i.test(msg) || /not available/i.test(msg);
}

function keyOf(id, name) {
  return id + "\n" + name;
}

function patternOk(pattern, value) {
  if (!pattern) return true;
  if (typeof pattern !== "string" || pattern.length > PATTERN_MAX) return null;
  try {
    return new RegExp(pattern).test(value);
  } catch {
    return null;
  }
}

function isJobAck(res) {
  return !!res && res.running === true && typeof res.job === "string" && res.job !== "";
}

function unknownJob(error) {
  const msg = String((error && error.message) || "");
  return /no such job/i.test(msg) || msg.includes("没有这个任务");
}

function statusText(status) {
  return STATUS_TEXT[status] || pluginPlain(status);
}

function normalize(res) {
  const list = res && Array.isArray(res.plugins) ? res.plugins : [];
  return list.filter((p) => p && typeof p === "object").map((p) => ({
    id: typeof p.id === "string" ? p.id : "",
    name: p.name,
    version: p.version,
    status: typeof p.status === "string" ? p.status : "",
    reason: typeof p.reason === "string" ? p.reason : "",
    units: Array.isArray(p.units) ? p.units.filter((u) => u && typeof u === "object") : [],
    actions: Array.isArray(p.actions) ? p.actions.filter((a) => a && typeof a === "object" && typeof a.name === "string") : [],
  }));
}

function paramsOf(action) {
  return Array.isArray(action.params) ? action.params.filter((p) => p && typeof p === "object") : [];
}

function formProblem(params) {
  for (const p of params) {
    if (!PARAM_RE.test(p.name || "")) return "参数名无法填写";
    if (p.type === "enum") {
      if (!Array.isArray(p.values) || !p.values.length || p.values.some((v) => typeof v !== "string")) return `页面填不了参数 ${pluginPlain(p.name)}`;
    } else if (p.type !== "bool" && p.type !== "string" && p.type !== "int") {
      return `页面填不了参数 ${pluginPlain(p.name)}`;
    }
  }
  return "";
}

function shownValue(param, value) {
  if (param && param.type === "bool") return value ? "开" : "关";
  return pluginPlain(value);
}

function columnList(result) {
  if (Array.isArray(result.columns) && result.columns.length) return result.columns;
  const cols = [];
  const seen = new Set();
  const rows = Array.isArray(result.rows) ? result.rows : [];
  for (const row of rows) {
    if (!row || typeof row !== "object" || Array.isArray(row)) continue;
    for (const k of Object.keys(row)) {
      if (!seen.has(k)) {
        seen.add(k);
        cols.push(k);
      }
    }
  }
  cols.sort();
  return cols;
}

// mountPluginSection builds the tools-page section. call is the link's call.
// now / schedule / cancel are the clock, so a test can move time.
// load asks plugin.list. note takes a plugin.changed or plugin.job event.
// reconnect asks again after the connection returns. stop ends the asking.
export function mountPluginSection({ el, device, call, now, schedule, cancel }) {
  const body = el("div");
  const section = el("section", { id: "plugins", hidden: true, "aria-labelledby": "plugins-title" }, el("h2", { id: "plugins-title" }, "插件"), body);
  const runs = new Map();
  const drafts = new Map();
  let alive = true;
  let lastPlugins = null;
  let loadTicket = 0;
  let reloadTimer = 0;

  function ensure(key) {
    let run = runs.get(key);
    if (!run) {
      run = { phase: "idle", ticket: 0, timer: 0 };
      runs.set(key, run);
    }
    return run;
  }

  function arm(key) {
    const run = runs.get(key);
    if (!alive || !run || run.phase !== "running") return;
    cancel(run.timer);
    run.timer = schedule(() => poll(key), PLUGIN_POLL_MS);
  }

  function renderResult(result) {
    const box = el("div", { class: "plugin-result" });
    if (!result || typeof result !== "object" || Array.isArray(result)) {
      const message = pluginPlain(result);
      box.append(el("p", {}, message || "完成"));
      return box;
    }
    let any = false;
    if (result.message != null && result.message !== "") {
      const message = pluginPlain(result.message);
      if (message) {
        any = true;
        box.append(el("p", {}, message));
      }
    }
    const fields = result.fields;
    if (fields && typeof fields === "object" && !Array.isArray(fields)) {
      const keys = Object.keys(fields);
      if (keys.length) {
        any = true;
        box.append(el("dl", { class: "status-summary" }, ...keys.map((k) => el("div", {}, el("dt", {}, pluginPlain(k)), el("dd", {}, pluginPlain(fields[k]))))));
      }
    }
    const rows = Array.isArray(result.rows) ? result.rows : [];
    const cols = columnList(result);
    if (cols.length && (rows.length || (Array.isArray(result.columns) && result.columns.length))) {
      any = true;
      const shown = rows.slice(0, ROW_MAX);
      box.append(
        el(
          "div",
          { class: "plugin-scroll" },
          el(
            "table",
            {},
            el("thead", {}, el("tr", {}, ...cols.map((c) => el("th", {}, pluginPlain(c))))),
            el("tbody", {}, ...shown.map((row) => el("tr", {}, ...cols.map((c) => el("td", {}, pluginPlain(row && typeof row === "object" && !Array.isArray(row) ? row[c] : "")))))),
          ),
        ),
      );
      if (rows.length > ROW_MAX) box.append(el("p", { class: "hint" }, `还有 ${rows.length - ROW_MAX} 行没有显示`));
    }
    if (!any) box.append(el("p", { class: "hint" }, "完成"));
    return box;
  }

  function renderArgs(params, args) {
    const entries = Object.entries(args || {});
    if (!entries.length) return null;
    return el(
      "dl",
      { class: "status-summary" },
      ...entries.map(([k, v]) => {
        const param = (params || []).find((p) => p.name === k);
        return el("div", {}, el("dt", {}, pluginPlain(k)), el("dd", {}, shownValue(param, v)));
      }),
    );
  }

  function renderUnit(unit) {
    const parts = ["单元 " + pluginPlain(unit.unit || ""), unit.enabled ? "开" : "关", unit.applied ? "已套用" : "未套用"];
    if (unit.needs === "reload") parts.push("需要重新加载");
    else if (unit.needs === "restart") parts.push("需要重启");
    else if (unit.needs) parts.push(pluginPlain(unit.needs));
    if (unit.reason) parts.push(pluginPlain(unit.reason));
    return el("p", { class: "hint" }, parts.join(" · "));
  }

  function renderForm(plugin, action, key) {
    const draft = drafts.get(key) || {};
    const wrap = el("div");
    for (const p of paramsOf(action)) {
      const label = pluginPlain(p.name);
      const fid = `plugin-${plugin.id}-${action.name}-${p.name}`;
      if (p.type === "bool") {
        const on = draft[p.name] === true;
        const btn = el(
          "button",
          { type: "button", class: "motion-toggle", role: "switch", id: fid, "aria-checked": on ? "true" : "false", "aria-label": label, "data-param": p.name },
          el("span", { class: "switch-track", "aria-hidden": "true" }, el("span", { class: "switch-thumb" })),
        );
        btn.addEventListener("click", () => {
          const next = btn.getAttribute("aria-checked") !== "true";
          btn.setAttribute("aria-checked", next ? "true" : "false");
          const d = drafts.get(key) || {};
          d[p.name] = next;
          drafts.set(key, d);
        });
        wrap.append(el("div", { class: "motion-setting-row" }, el("p", { class: "motion-setting-label" }, label), btn));
        continue;
      }
      if (p.type === "enum") {
        const opts = [el("option", { value: "" }, p.required ? "请选择" : "不填")];
        for (const v of p.values || []) opts.push(el("option", { value: v }, pluginPlain(v)));
        const sel = menuSelect({ id: fid, "data-param": p.name, "aria-label": label });
        sel.replaceChildren(...opts);
        if (typeof draft[p.name] === "string") sel.value = draft[p.name];
        sel.addEventListener("change", () => {
          const d = drafts.get(key) || {};
          d[p.name] = sel.value;
          drafts.set(key, d);
        });
        wrap.append(el("label", {}, label, sel));
        continue;
      }
      if (p.type === "int") {
        const input = el("input", { id: fid, type: "number", step: "1", inputmode: "numeric", "data-param": p.name, "aria-label": label, autocapitalize: "off", spellcheck: "false" });
        if (draft[p.name] != null && draft[p.name] !== "") input.value = String(draft[p.name]);
        input.addEventListener("input", () => {
          const d = drafts.get(key) || {};
          d[p.name] = input.value;
          drafts.set(key, d);
        });
        wrap.append(el("label", { for: fid }, label), input);
        continue;
      }
      const input = el("input", { id: fid, type: "text", "data-param": p.name, "aria-label": label, autocapitalize: "off", spellcheck: "false" });
      if (typeof draft[p.name] === "string") input.value = draft[p.name];
      input.addEventListener("input", () => {
        const d = drafts.get(key) || {};
        d[p.name] = input.value;
        drafts.set(key, d);
      });
      wrap.append(el("label", { for: fid }, label), input);
    }
    return wrap;
  }

  function renderConfirm(plugin, action, run) {
    const ok = el("button", { class: "btn danger", type: "button" }, "确认运行");
    const cancelBtn = el("button", { class: "btn", type: "button" }, "取消");
    ok.addEventListener("click", () => {
      if (run.phase !== "confirm") return;
      void start(plugin, action, run.args || {});
    });
    cancelBtn.addEventListener("click", () => {
      if (run.phase !== "confirm") return;
      run.phase = run.result ? "done" : "idle";
      paint(lastPlugins || []);
    });
    return el(
      "div",
      { class: "plugin-confirm" },
      el("p", {}, `确认运行 ${run.pluginName} 的 ${run.actionTitle}？`),
      renderArgs(paramsOf(action), run.args),
      el("div", { class: "row" }, cancelBtn, ok),
    );
  }

  function renderAction(plugin, action) {
    const key = keyOf(plugin.id, action.name);
    const run = runs.get(key);
    const title = pluginPlain(action.title || action.name);
    const block = el("div", { class: "plugin-action", "data-plugin": plugin.id, "data-action": action.name });
    const risk = action.risk === "read" ? el("span", { class: "badge" }, "读取") : action.risk === "change" ? el("span", { class: "badge ask" }, "变更") : action.risk ? el("span", { class: "badge" }, pluginPlain(action.risk)) : null;
    block.append(el("div", { class: "row" }, el("span", {}, title), risk));
    const granted = action.granted === true;
    const callable = granted && (action.risk === "read" || action.risk === "change") && ID_RE.test(plugin.id) && ACTION_RE.test(action.name);
    if (!callable) {
      if (!granted) block.append(el("p", { class: "hint" }, "这台设备还不能运行，要在电脑上运行 ", el("span", { class: "mono" }, grantCommand(device, plugin.id, action.name))));
      else block.append(el("p", { class: "hint" }, "这个动作不能从这里运行"));
      block.append(el("div", { class: "row" }, el("button", { class: "btn", type: "button", disabled: true }, "运行")));
      return block;
    }
    if (run && run.phase === "confirm") {
      block.append(renderConfirm(plugin, action, run));
      return block;
    }
    if (run && (run.phase === "running" || run.phase === "sending")) {
      block.append(el("p", { class: "hint" }, "正在运行"));
      const args = renderArgs(paramsOf(action), run.args);
      if (args) block.append(args);
      block.append(el("div", { class: "row" }, el("button", { class: "btn", type: "button", disabled: true, "data-state": "loading", "aria-busy": "true" }, "运行中")));
      return block;
    }
    const problem = formProblem(paramsOf(action));
    if (problem) {
      block.append(el("p", { class: "hint" }, problem));
      block.append(el("div", { class: "row" }, el("button", { class: "btn", type: "button", disabled: true }, "运行")));
      return block;
    }
    if (paramsOf(action).length) block.append(renderForm(plugin, action, key));
    if (run && run.formError) block.append(el("p", { class: "form-error", role: "alert" }, run.formError));
    if (run && run.phase === "error" && run.error) block.append(el("p", { class: "form-error", role: "alert" }, run.error));
    if (run && run.unauthorized) block.append(el("p", { class: "hint" }, "要在电脑上运行 ", el("span", { class: "mono" }, grantCommand(device, plugin.id, action.name))));
    if (run && run.phase === "done") block.append(renderResult(run.result));
    const button = el("button", { class: "btn", type: "button" }, "运行");
    button.addEventListener("click", () => askRun(plugin, action));
    block.append(el("div", { class: "row" }, button));
    return block;
  }

  function renderPlugin(plugin) {
    const card = el("div", { class: "plugin-card" });
    const title = plugin.name != null && plugin.name !== "" ? plugin.name : plugin.id || "插件";
    card.append(el("h3", {}, pluginPlain(title)));
    const meta = [];
    if (plugin.version != null && plugin.version !== "") meta.push("版本 " + pluginPlain(plugin.version));
    if (plugin.status) meta.push(statusText(plugin.status));
    if (plugin.reason) meta.push(pluginPlain(plugin.reason));
    if (meta.length) card.append(el("p", { class: "hint" }, meta.join(" · ")));
    for (const unit of plugin.units) card.append(renderUnit(unit));
    for (const action of plugin.actions) card.append(renderAction(plugin, action));
    return card;
  }

  function renderOrphan(run) {
    const block = el("div", { class: "plugin-action" });
    block.append(el("div", { class: "row" }, el("span", {}, `${run.pluginName || "插件"} · ${run.actionTitle || "动作"}`)));
    if (run.phase === "running" || run.phase === "sending") {
      block.append(el("div", { class: "row" }, el("button", { class: "btn", type: "button", disabled: true, "data-state": "loading" }, "运行中")));
    } else if (run.phase === "error") {
      block.append(el("p", { class: "form-error", role: "alert" }, run.error || "失败"));
    } else if (run.phase === "done") {
      block.append(renderResult(run.result));
    }
    return block;
  }

  function paint(plugins, listError) {
    if (!alive) return;
    const present = new Set();
    for (const plugin of plugins) for (const action of plugin.actions) present.add(keyOf(plugin.id, action.name));
    for (const [key, run] of runs) {
      if (present.has(key)) continue;
      if (run.phase === "confirm") run.phase = run.result ? "done" : "idle";
      if (run.phase === "idle") runs.delete(key);
    }
    const extras = [];
    for (const [key, run] of runs) {
      if (present.has(key)) continue;
      if (run.phase === "running" || run.phase === "sending" || run.phase === "done" || run.phase === "error") extras.push(renderOrphan(run));
    }
    const head = listError ? [el("p", { class: "hint" }, pluginPlain(listError) || "没读到插件")] : [];
    if (!plugins.length && !extras.length && !listError) {
      body.replaceChildren(el("p", { class: "hint" }, "这台电脑没有启用的插件"));
      return;
    }
    body.replaceChildren(...head, ...plugins.map(renderPlugin), ...extras);
  }

  function snapshot(block, params, key) {
    const d = drafts.get(key) || {};
    for (const p of params) {
      if (!PARAM_RE.test(p.name || "")) continue;
      const node = block.querySelector(`[data-param="${p.name}"]`);
      if (!node) continue;
      d[p.name] = p.type === "bool" ? node.getAttribute("aria-checked") === "true" : node.value;
    }
    drafts.set(key, d);
  }

  function collect(block, params) {
    const args = {};
    for (const p of params) {
      const node = block.querySelector(`[data-param="${p.name}"]`);
      if (!node) return { error: `缺少参数 ${pluginPlain(p.name)}` };
      if (p.type === "bool") {
        args[p.name] = node.getAttribute("aria-checked") === "true";
        continue;
      }
      if (p.type === "enum") {
        const v = node.value;
        if (!v) {
          if (p.required) return { error: `请选择${pluginPlain(p.name)}` };
          continue;
        }
        if (!p.values.includes(v)) return { error: `${pluginPlain(p.name)} 不在允许的取值里` };
        args[p.name] = v;
        continue;
      }
      if (p.type === "string") {
        const v = node.value;
        if (!v) {
          if (p.required) return { error: `请填写${pluginPlain(p.name)}` };
          continue;
        }
        const ok = patternOk(p.pattern, v);
        if (ok === null) return { error: `${pluginPlain(p.name)} 的格式要求无法核对` };
        if (!ok) return { error: `${pluginPlain(p.name)} 的格式不对` };
        args[p.name] = v;
        continue;
      }
      const v = String(node.value ?? "").trim();
      if (!v) {
        if (p.required) return { error: `请填写${pluginPlain(p.name)}` };
        continue;
      }
      if (!/^-?\d+$/.test(v)) return { error: `${pluginPlain(p.name)} 要填整数` };
      const n = Number(v);
      if (!Number.isSafeInteger(n)) return { error: `${pluginPlain(p.name)} 这个整数太大` };
      args[p.name] = n;
    }
    return { args };
  }

  function askRun(plugin, action) {
    const key = keyOf(plugin.id, action.name);
    const run = runs.get(key);
    if (run && (run.phase === "sending" || run.phase === "running" || run.phase === "confirm")) return;
    const block = body.querySelector(`[data-plugin="${plugin.id}"][data-action="${action.name}"]`);
    if (!block) return;
    const params = paramsOf(action);
    snapshot(block, params, key);
    const got = collect(block, params);
    if (got.error) {
      const cur = ensure(key);
      cur.formError = got.error;
      paint(lastPlugins || []);
      return;
    }
    if (action.risk === "change") {
      const cur = ensure(key);
      cur.phase = "confirm";
      cur.args = { ...got.args };
      cur.formError = "";
      cur.pluginName = pluginPlain(plugin.name != null && plugin.name !== "" ? plugin.name : plugin.id);
      cur.actionTitle = pluginPlain(action.title || action.name);
      paint(lastPlugins || []);
      return;
    }
    void start(plugin, action, got.args);
  }

  async function start(plugin, action, args) {
    const key = keyOf(plugin.id, action.name);
    const run = ensure(key);
    if (run.phase === "sending" || run.phase === "running") return;
    run.phase = "sending";
    run.args = { ...args };
    run.formError = "";
    run.error = "";
    run.unauthorized = false;
    run.result = null;
    run.pluginName = pluginPlain(plugin.name != null && plugin.name !== "" ? plugin.name : plugin.id);
    run.actionTitle = pluginPlain(action.title || action.name);
    paint(lastPlugins || []);
    let res;
    try {
      res = await call(`plugin.${plugin.id}.${action.name}`, run.args);
    } catch (e) {
      if (!alive || runs.get(key) !== run) return;
      run.phase = "error";
      run.unauthorized = !!(e && e.code === "unauthorized");
      run.error = pluginPlain(e && e.message) || "失败";
      paint(lastPlugins || []);
      return;
    }
    if (!alive || runs.get(key) !== run) return;
    if (isJobAck(res)) {
      if (!JOB_RE.test(res.job)) {
        run.phase = "error";
        run.error = "没有拿到可以继续查看的任务";
        paint(lastPlugins || []);
        return;
      }
      run.phase = "running";
      run.job = res.job;
      run.started = now();
      run.ticket = 0;
      arm(key);
      paint(lastPlugins || []);
      return;
    }
    run.phase = "done";
    run.result = res && typeof res === "object" ? res : { message: res };
    paint(lastPlugins || []);
  }

  async function poll(key) {
    const run = runs.get(key);
    if (!alive || !run || run.phase !== "running") return;
    const ticket = (run.ticket || 0) + 1;
    run.ticket = ticket;
    if (now() - run.started >= PLUGIN_GIVE_UP_MS) {
      cancel(run.timer);
      run.timer = 0;
      run.phase = "error";
      run.error = "用时超过 10 分钟，不再继续查看";
      paint(lastPlugins || []);
      return;
    }
    let view;
    try {
      view = await call("plugin.job", { job: run.job });
    } catch (e) {
      if (!alive || runs.get(key) !== run || run.ticket !== ticket || run.phase !== "running") return;
      if (unknownJob(e)) {
        cancel(run.timer);
        run.timer = 0;
        run.phase = "error";
        run.error = pluginPlain(e && e.message) || "没有这个任务";
        paint(lastPlugins || []);
        return;
      }
      arm(key);
      return;
    }
    if (!alive || runs.get(key) !== run || run.ticket !== ticket || run.phase !== "running") return;
    if (view && view.running === true) {
      arm(key);
      return;
    }
    cancel(run.timer);
    run.timer = 0;
    if (view && view.error) {
      run.phase = "error";
      run.error = pluginPlain(view.error.message || view.error.code) || "失败";
      paint(lastPlugins || []);
      return;
    }
    const result = view && Object.prototype.hasOwnProperty.call(view, "result") ? view.result : null;
    run.phase = "done";
    run.result = result && typeof result === "object" ? result : { message: result == null ? "" : result };
    paint(lastPlugins || []);
  }

  async function load() {
    const ticket = ++loadTicket;
    let res;
    try {
      res = await call("plugin.list", {});
    } catch (e) {
      if (!alive || ticket !== loadTicket) return;
      if (listIsAbsent(e)) {
        section.hidden = true;
        body.replaceChildren();
        return;
      }
      section.hidden = false;
      if (!lastPlugins) {
        body.replaceChildren(el("p", { class: "hint" }, pluginPlain(e && e.message) || "没读到插件"));
        return;
      }
      paint(lastPlugins, e && e.message);
      return;
    }
    if (!alive || ticket !== loadTicket) return;
    lastPlugins = normalize(res);
    section.hidden = false;
    paint(lastPlugins);
  }

  function note(frame) {
    if (!alive || !frame) return Promise.resolve();
    if (frame.event === "plugin.changed") {
      cancel(reloadTimer);
      reloadTimer = schedule(() => load(), PLUGIN_RELOAD_MS);
      return Promise.resolve();
    }
    if (frame.event !== "plugin.job") return Promise.resolve();
    const data = frame.data || {};
    const id = typeof data.job === "string" ? data.job : "";
    if (!id) return Promise.resolve();
    const waits = [];
    for (const [key, run] of runs) {
      if (run.phase === "running" && run.job === id) {
        cancel(run.timer);
        waits.push(poll(key));
      }
    }
    return Promise.all(waits);
  }

  function reconnect() {
    if (!alive) return Promise.resolve();
    const waits = [load()];
    for (const [key, run] of runs) {
      if (run.phase === "running") {
        cancel(run.timer);
        waits.push(poll(key));
      }
    }
    return Promise.all(waits);
  }

  function stop() {
    if (!alive) return;
    alive = false;
    cancel(reloadTimer);
    for (const run of runs.values()) cancel(run.timer);
  }

  return { section, load, note, reconnect, stop };
}
