// Runs the tools page's plugin section (web/app/plugins.js) on a small DOM
// and prints one JSON object. Arguments: dom.js, plugins.js.
import { pathToFileURL } from "node:url";

installDOM();
const dom = await import(pathToFileURL(process.argv[2]).href);
const plugins = await import(pathToFileURL(process.argv[3]).href);
const { el } = dom;

const deviceId = "dev_" + "A".repeat(24);
const phone = { id: deviceId, name: "手机" };

function installDOM() {
  class DOMNode {
    constructor() {
      this.parentElement = null;
      this.childNodes = [];
    }
    append(...nodes) {
      for (const n of nodes) {
        if (n == null || n === false) continue;
        const node = typeof n === "string" ? document.createTextNode(n) : n;
        if (node.parentElement) node.parentElement.childNodes = node.parentElement.childNodes.filter((c) => c !== node);
        node.parentElement = this;
        this.childNodes.push(node);
      }
    }
    replaceChildren(...nodes) {
      this.childNodes = [];
      this.append(...nodes);
    }
    get textContent() {
      if (this.nodeType === 3) return this.data;
      return this.childNodes.map((c) => c.textContent).join("");
    }
    set textContent(v) {
      this.childNodes = [];
      this.append(document.createTextNode(String(v)));
    }
  }
  class DOMText extends DOMNode {
    constructor(data) {
      super();
      this.nodeType = 3;
      this.data = String(data);
    }
  }
  class DOMElement extends DOMNode {
    constructor(tag) {
      super();
      this.nodeType = 1;
      this.tagName = String(tag).toUpperCase();
      this.attrs = {};
      this.listeners = {};
      this.className = "";
      this._value = "";
    }
    setAttribute(k, v) {
      this.attrs[k] = String(v);
    }
    getAttribute(k) {
      return Object.prototype.hasOwnProperty.call(this.attrs, k) ? this.attrs[k] : null;
    }
    hasAttribute(k) {
      return Object.prototype.hasOwnProperty.call(this.attrs, k);
    }
    removeAttribute(k) {
      delete this.attrs[k];
    }
    get id() {
      return this.getAttribute("id") || "";
    }
    get hidden() {
      return this.hasAttribute("hidden");
    }
    set hidden(v) {
      if (v) this.setAttribute("hidden", "");
      else this.removeAttribute("hidden");
    }
    get disabled() {
      return this.hasAttribute("disabled");
    }
    set disabled(v) {
      if (v) this.setAttribute("disabled", "");
      else this.removeAttribute("disabled");
    }
    get value() {
      if (this.tagName === "OPTION") {
        const raw = this.getAttribute("value");
        return raw == null ? this.textContent : raw;
      }
      if (this.tagName === "SELECT") {
        const opts = this.querySelectorAll("option");
        const sel = opts.find((o) => o.selected);
        return (sel || opts[0]) ? (sel || opts[0]).value : "";
      }
      return this._value;
    }
    set value(v) {
      if (this.tagName === "SELECT") {
        const want = v == null ? "" : String(v);
        let matched = false;
        for (const o of this.querySelectorAll("option")) {
          o.selected = o.value === want;
          if (o.selected) matched = true;
        }
        if (!matched) for (const o of this.querySelectorAll("option")) o.selected = false;
        return;
      }
      this._value = v == null ? "" : String(v);
    }
    addEventListener(type, fn) {
      (this.listeners[type] ||= []).push(fn);
    }
    click() {
      if (this.disabled) return;
      for (const fn of this.listeners.click || []) fn({ currentTarget: this, target: this, preventDefault() {} });
    }
    querySelectorAll(selector) {
      return queryAll(this, selector);
    }
    querySelector(selector) {
      return this.querySelectorAll(selector)[0] || null;
    }
    matches(selector) {
      return matchesCompound(this, selector);
    }
    getElementsByTagName(name) {
      const want = String(name).toUpperCase();
      const out = [];
      const walk = (n) => {
        for (const c of n.childNodes || []) {
          if (c.nodeType !== 1) continue;
          if (c.tagName === want) out.push(c);
          walk(c);
        }
      };
      walk(this);
      return out;
    }
    remove() {
      if (!this.parentElement) return;
      this.parentElement.childNodes = this.parentElement.childNodes.filter((c) => c !== this);
      this.parentElement = null;
    }
    appendChild(node) {
      if (node.parentElement) node.remove();
      node.parentElement = this;
      this.childNodes.push(node);
      return node;
    }
    insertBefore(node, before) {
      if (!before) return this.appendChild(node);
      if (node.parentElement) node.remove();
      node.parentElement = this;
      const at = this.childNodes.indexOf(before);
      if (at < 0) this.childNodes.push(node);
      else this.childNodes.splice(at, 0, node);
      return node;
    }
  }
  function classHas(node, name) {
    return String(node.className || "").split(/\s+/).includes(name);
  }
  function matchesCompound(node, sel) {
    let i = 0;
    let any = false;
    while (i < sel.length) {
      any = true;
      if (sel[i] === "[") {
        const end = sel.indexOf("]", i);
        if (end < 0) return false;
        const body = sel.slice(i + 1, end);
        const eq = body.indexOf("=");
        if (eq < 0) {
          if (!node.hasAttribute(body)) return false;
        } else {
          let v = body.slice(eq + 1).trim();
          if ((v.startsWith('"') && v.endsWith('"')) || (v.startsWith("'") && v.endsWith("'"))) v = v.slice(1, -1);
          if (node.getAttribute(body.slice(0, eq)) !== v) return false;
        }
        i = end + 1;
        continue;
      }
      if (sel[i] === ".") {
        const m = /^[A-Za-z0-9_-]+/.exec(sel.slice(i + 1));
        if (!m || !classHas(node, m[0])) return false;
        i += 1 + m[0].length;
        continue;
      }
      if (sel[i] === "#") {
        const m = /^[A-Za-z0-9_-]+/.exec(sel.slice(i + 1));
        if (!m || node.id !== m[0]) return false;
        i += 1 + m[0].length;
        continue;
      }
      const m = /^[A-Za-z0-9]+/.exec(sel.slice(i));
      if (!m || node.tagName !== m[0].toUpperCase()) return false;
      i += m[0].length;
    }
    return any;
  }
  function* descendants(root) {
    for (const c of root.childNodes || []) {
      if (c.nodeType === 1) {
        yield c;
        yield* descendants(c);
      }
    }
  }
  function queryAll(root, selector) {
    const found = [];
    for (const alt of selector.split(",")) {
      const parts = alt.trim().split(/\s+/).filter(Boolean);
      if (!parts.length) continue;
      let matched = [...descendants(root)].filter((node) => matchesCompound(node, parts[0]));
      for (const part of parts.slice(1)) {
        const next = [];
        for (const node of matched) for (const d of descendants(node)) if (matchesCompound(d, part)) next.push(d);
        matched = next;
      }
      for (const node of matched) if (!found.includes(node)) found.push(node);
    }
    return found;
  }
  globalThis.Node = DOMNode;
  globalThis.document = {
    createElement: (tag) => new DOMElement(tag),
    createElementNS: (_ns, tag) => new DOMElement(tag),
    createTextNode: (data) => new DOMText(data),
  };
}

function clock() {
  let t = 0;
  const timers = [];
  let n = 1;
  return {
    now: () => t,
    schedule(fn, ms) {
      const id = n++;
      timers.push({ id, fn, at: t + ms });
      return id;
    },
    cancel(id) {
      const i = timers.findIndex((x) => x.id === id);
      if (i >= 0) timers.splice(i, 1);
    },
    async advance(ms) {
      t += ms;
      for (;;) {
        const due = timers.filter((x) => x.at <= t).sort((a, b) => a.at - b.at || a.id - b.id);
        if (!due.length) break;
        const next = due[0];
        this.cancel(next.id);
        await next.fn();
      }
    },
  };
}

function caller(handler) {
  const calls = [];
  return {
    calls,
    async call(action, args) {
      calls.push({ action, args });
      return handler(action, args, calls);
    },
  };
}

function mount(device, call) {
  const time = clock();
  const panel = plugins.mountPluginSection({
    el,
    device,
    call,
    now: time.now,
    schedule: (fn, ms) => time.schedule(fn, ms),
    cancel: (id) => time.cancel(id),
  });
  return { panel, time };
}

function block(section, action) {
  const node = section.querySelector(`[data-action="${action}"]`);
  if (!node) throw new Error("missing action " + action);
  return node;
}
function buttonNamed(root, name) {
  return [...root.querySelectorAll("button")].find((b) => b.textContent === name) || null;
}
function click(root, name) {
  const b = buttonNamed(root, name);
  if (!b) throw new Error("missing button " + name);
  b.click();
  return b;
}
function setParam(section, action, name, value) {
  const node = block(section, action).querySelector(`[data-param="${name}"]`);
  if (!node) throw new Error("missing param " + name);
  if (node.getAttribute("role") === "switch") node.setAttribute("aria-checked", value ? "true" : "false");
  else node.value = value;
}
function count(calls, action) {
  return calls.filter((c) => c.action === action).length;
}
// flush lets a click's call() finish painting. The call itself is recorded
// before the first await; the result is painted on a later microtask.
async function flush() {
  for (let i = 0; i < 8; i++) await Promise.resolve();
}
function badTags(section) {
  return ["script", "a", "img", "b", "iframe", "link", "style", "object"].filter((tag) => section.querySelector(tag));
}

const col = "<img src=x>";
const long = "y".repeat(499) + "😀" + "z";
const out = {};

// The list: name, version, state, units, actions, risk tags. The name is
// markup and stays text.
{
  const link = caller(async (action) => {
    if (action !== "plugin.list") throw new Error("unexpected " + action);
    return {
      plugins: [
        {
          id: "demo",
          name: "<b>示例</b>",
          version: "1.2.0",
          status: "running",
          units: [
            { unit: "route", enabled: true, applied: false, needs: "reload" },
            { unit: "boot", enabled: false, applied: true, needs: "restart" },
          ],
          actions: [
            { name: "look", title: "查看", risk: "read", granted: true },
            { name: "edit", title: "修改", risk: "change", granted: false },
          ],
        },
      ],
    };
  });
  const { panel } = mount(phone, link.call);
  await panel.load();
  const text = panel.section.textContent;
  const edit = block(panel.section, "edit");
  const run = buttonNamed(edit, "运行");
  run.click();
  out.list = {
    hidden: panel.section.hidden,
    name: text.includes("<b>示例</b>"),
    version: text.includes("版本 1.2.0"),
    status: text.includes("运行中"),
    reload: text.includes("单元 route · 开 · 未套用 · 需要重新加载"),
    restart: text.includes("单元 boot · 关 · 已套用 · 需要重启"),
    badges: [...panel.section.querySelectorAll(".badge")].map((b) => b.textContent),
    tags: badTags(panel.section),
    granted: buttonNamed(block(panel.section, "look"), "运行").disabled,
    editDisabled: run.disabled,
    command: edit.querySelector(".mono").textContent,
    calls: link.calls.map((c) => c.action),
  };
}

// No id: the device's name. Neither: the placeholder, still as text.
{
  const list = async (action) => {
    if (action !== "plugin.list") throw new Error("unexpected " + action);
    return { plugins: [{ id: "demo", name: "示例", actions: [{ name: "edit", title: "修改", risk: "change", granted: false }] }] };
  };
  const named = caller(list);
  const { panel: byName } = mount({ name: "手机" }, named.call);
  await byName.load();
  const none = caller(list);
  const { panel: byNone } = mount({}, none.call);
  await byNone.load();
  out.grantFallback = {
    name: byName.section.querySelector(".mono").textContent,
    none: byNone.section.querySelector(".mono").textContent,
    noneTags: badTags(byNone.section),
  };
}

// The form. A bad string never reaches the node; the good click sends one object.
{
  const link = caller(async (action, args) => {
    if (action === "plugin.list") {
      return {
        plugins: [
          {
            id: "demo",
            name: "示例",
            actions: [
              {
                name: "fill",
                title: "填写",
                risk: "read",
                granted: true,
                params: [
                  { name: "name", type: "string", required: true, pattern: "^[a-z]{2}$" },
                  { name: "kind", type: "enum", required: true, values: ["a", "b"] },
                  { name: "n", type: "int", required: true },
                  { name: "on", type: "bool" },
                  { name: "extra", type: "string" },
                ],
              },
            ],
          },
        ],
      };
    }
    if (action === "plugin.demo.fill") return { message: "好" };
    throw new Error("unexpected " + action);
  });
  const { panel } = mount(phone, link.call);
  await panel.load();
  const section = panel.section;
  const step = (name, value, expect) => {
    if (name) setParam(section, "fill", name, value);
    click(block(section, "fill"), "运行");
    if (expect && !section.textContent.includes(expect)) throw new Error("form: " + expect);
  };
  step("", "", "请填写name");
  step("name", "ZZ", "格式不对");
  step("name", "ab", "请选择kind");
  step("kind", "b", "请填写n");
  step("n", "1.5", "要填整数");
  step("n", "9007199254740993", "太大");
  setParam(section, "fill", "name", "ab");
  setParam(section, "fill", "kind", "b");
  setParam(section, "fill", "n", "3");
  setParam(section, "fill", "on", true);
  click(block(section, "fill"), "运行");
  out.form = {
    calls: link.calls.filter((c) => c.action === "plugin.demo.fill").map((c) => c.args),
  };
}

// A change waits for the in-page confirm. A read does not.
{
  const link = caller(async (action) => {
    if (action === "plugin.list") {
      return {
        plugins: [
          {
            id: "demo",
            name: "示例",
            actions: [
              { name: "edit", title: "修改", risk: "change", granted: true, params: [{ name: "text", type: "string", required: true }] },
              { name: "peek", title: "看看", risk: "read", granted: true },
            ],
          },
        ],
      };
    }
    return { message: "好" };
  });
  const { panel } = mount(phone, link.call);
  await panel.load();
  const section = panel.section;
  setParam(section, "edit", "text", "你好");
  click(block(section, "edit"), "运行");
  const asked = section.textContent;
  click(section, "取消");
  const afterCancel = count(link.calls, "plugin.demo.edit");
  setParam(section, "edit", "text", "你好");
  click(block(section, "edit"), "运行");
  click(section, "确认运行");
  const editCalls = link.calls.filter((c) => c.action === "plugin.demo.edit").map((c) => c.args);
  const beforePeek = section.textContent.includes("确认运行");
  click(block(section, "peek"), "运行");
  out.confirm = {
    asked: asked.includes("确认运行") && asked.includes("示例") && asked.includes("修改") && asked.includes("你好"),
    callsBeforeAccept: afterCancel,
    editCalls,
    peekAsked: beforePeek,
    peekCalls: link.calls.filter((c) => c.action === "plugin.demo.peek").map((c) => c.args),
  };
}

// A job: the event, then the fetched result. A different job id does not fetch.
{
  const job = "job_0123456789abcdef";
  const link = caller(async (action, args) => {
    if (action === "plugin.list") return { plugins: [{ id: "demo", name: "示例", actions: [{ name: "peek", title: "看看", risk: "read", granted: true }] }] };
    if (action === "plugin.demo.peek") return { job, running: true };
    if (action === "plugin.job") return { job: args.job, running: false, state: "done", result: { message: "完成了" } };
    throw new Error("unexpected " + action);
  });
  const { panel } = mount(phone, link.call);
  await panel.load();
  click(block(panel.section, "peek"), "运行");
  await flush();
  const running = buttonNamed(block(panel.section, "peek"), "运行中");
  const before = count(link.calls, "plugin.job");
  await panel.note({ event: "plugin.job", data: { job: "job_someoneelse" } });
  const ignored = count(link.calls, "plugin.job");
  await panel.note({ event: "plugin.job", data: { plugin: "demo", action: "peek", job, state: "done" } });
  out.jobEvent = {
    running: !!(running && running.disabled && running.getAttribute("data-state") === "loading"),
    before,
    ignored,
    fetched: count(link.calls, "plugin.job"),
    showed: panel.section.textContent.includes("完成了"),
    stillRunning: !!buttonNamed(panel.section, "运行中"),
  };
}

// The event never arrives; the timed ask finds the result.
{
  const link = caller(async (action, args) => {
    if (action === "plugin.list") return { plugins: [{ id: "demo", name: "示例", actions: [{ name: "peek", title: "看看", risk: "read", granted: true }] }] };
    if (action === "plugin.demo.peek") return { job: "job_poll", running: true };
    if (action === "plugin.job") return { job: args.job, running: false, state: "done", result: { message: "轮询到了" } };
    throw new Error("unexpected " + action);
  });
  const { panel, time } = mount(phone, link.call);
  await panel.load();
  click(block(panel.section, "peek"), "运行");
  await flush();
  const before = count(link.calls, "plugin.job");
  await time.advance(plugins.PLUGIN_POLL_MS - 1);
  const early = count(link.calls, "plugin.job");
  await time.advance(1);
  out.jobPoll = { before, early, fetched: count(link.calls, "plugin.job"), showed: panel.section.textContent.includes("轮询到了") };
}

// The connection returns, so the page asks without waiting for the interval.
{
  const link = caller(async (action, args) => {
    if (action === "plugin.list") return { plugins: [{ id: "demo", name: "示例", actions: [{ name: "peek", title: "看看", risk: "read", granted: true }] }] };
    if (action === "plugin.demo.peek") return { job: "job_back", running: true };
    if (action === "plugin.job") return { job: args.job, running: false, state: "done", result: { message: "回来了" } };
    throw new Error("unexpected " + action);
  });
  const { panel, time } = mount(phone, link.call);
  await panel.load();
  click(block(panel.section, "peek"), "运行");
  await flush();
  await panel.reconnect();
  out.jobReconnect = { fetched: count(link.calls, "plugin.job"), showed: panel.section.textContent.includes("回来了"), advanced: false };
  await time.advance(plugins.PLUGIN_POLL_MS);
  out.jobReconnect.after = count(link.calls, "plugin.job");
}

// Ten minutes with no result, then stop asking. Leaving the page stops earlier.
{
  const runningList = async (action) => {
    if (action === "plugin.list") return { plugins: [{ id: "demo", name: "示例", actions: [{ name: "peek", title: "看看", risk: "read", granted: true }] }] };
    if (action === "plugin.demo.peek") return { job: "job_slow", running: true };
    if (action === "plugin.job") return { job: "job_slow", running: true, state: "running" };
    throw new Error("unexpected " + action);
  };
  const slow = caller(runningList);
  const { panel, time } = mount(phone, slow.call);
  await panel.load();
  click(block(panel.section, "peek"), "运行");
  await flush();
  await time.advance(plugins.PLUGIN_GIVE_UP_MS);
  out.jobGiveUp = { fetched: count(slow.calls, "plugin.job"), showed: panel.section.textContent.includes("用时超过 10 分钟") };
  await time.advance(plugins.PLUGIN_POLL_MS);
  out.jobGiveUp.after = count(slow.calls, "plugin.job");

  const left = caller(runningList);
  const gone = mount(phone, left.call);
  await gone.panel.load();
  click(block(gone.panel.section, "peek"), "运行");
  await flush();
  gone.panel.stop();
  await gone.time.advance(plugins.PLUGIN_POLL_MS);
  out.jobLeft = { fetched: count(left.calls, "plugin.job") };
}

// The node does not know the job.
{
  const link = caller(async (action) => {
    if (action === "plugin.list") return { plugins: [{ id: "demo", name: "示例", actions: [{ name: "peek", title: "看看", risk: "read", granted: true }] }] };
    if (action === "plugin.demo.peek") return { job: "job_gone", running: true };
    throw Object.assign(new Error("no such job"), { code: "bad_request" });
  });
  const { panel, time } = mount(phone, link.call);
  await panel.load();
  click(block(panel.section, "peek"), "运行");
  await flush();
  await time.advance(plugins.PLUGIN_POLL_MS);
  const once = count(link.calls, "plugin.job");
  await time.advance(plugins.PLUGIN_POLL_MS);
  out.jobUnknown = { once, again: count(link.calls, "plugin.job"), showed: panel.section.textContent.includes("no such job") };
}

// Markup in a message, a field and a cell stays text. Rows past 100 are cut.
{
  const link = caller(async (action) => {
    if (action === "plugin.list") return { plugins: [{ id: "demo", name: "示例", actions: [{ name: "peek", title: "看看", risk: "read", granted: true }] }] };
    if (action === "plugin.demo.peek") {
      const rows = [{ [col]: "<script>alert(1)</script>" }];
      for (let i = 0; i < 99; i++) rows.push({ [col]: "x" });
      rows.push({ [col]: "omitted-row" });
      return {
        message: "见 <b>这里</b>\n\u0000尾",
        fields: { note: '<a href="https://evil.example">点</a>', long },
        columns: [col],
        rows,
      };
    }
    throw new Error("unexpected " + action);
  });
  const { panel } = mount(phone, link.call);
  await panel.load();
  click(block(panel.section, "peek"), "运行");
  await flush();
  const text = panel.section.textContent;
  const shown = [...panel.section.querySelectorAll("dd")].map((d) => d.textContent).find((s) => s.includes("😀")) || "";
  out.markup = {
    tags: badTags(panel.section),
    message: text.includes("见 <b>这里</b>  尾") && !text.includes("\n") && !text.includes("\u0000"),
    field: text.includes('<a href="https://evil.example">点</a>'),
    cell: text.includes("<script>alert(1)</script>"),
    column: text.includes(col),
    omitted: text.includes("omitted-row"),
    rows: text.includes("还有 1 行没有显示"),
    cells: panel.section.querySelectorAll("td").length,
    cut: Array.from(shown).length === 500 && Array.from(shown).at(-1) === "😀",
    scroll: !!panel.section.querySelector(".plugin-scroll"),
  };
}

// An old node, and a node that has not granted the list: no section, no error.
{
  const cases = [];
  for (const err of [
    { code: "unauthorized", message: "被拒绝：设备未配对" },
    { code: "unsupported", message: "plugin.list is not available on this node yet" },
    { code: "bad_request", message: 'unknown action "plugin.list"' },
  ]) {
    const link = caller(async () => {
      throw Object.assign(new Error(err.message), { code: err.code });
    });
    const { panel } = mount(phone, link.call);
    await panel.load();
    const text = panel.section.textContent;
    cases.push({
      hidden: panel.section.hidden,
      hint: !!panel.section.querySelector(".hint"),
      error: !!panel.section.querySelector(".form-error"),
      leaked: text.includes("被拒绝") || text.includes("unknown action") || text.includes("not available"),
    });
  }
  out.old = cases;
  const real = caller(async () => {
    throw Object.assign(new Error("插件目录读不了"), { code: "unavailable" });
  });
  const { panel } = mount(phone, real.call);
  await panel.load();
  out.listError = { hidden: panel.section.hidden, showed: panel.section.textContent.includes("插件目录读不了") };
}

// No enabled plugin.
{
  const link = caller(async () => ({ plugins: [] }));
  const { panel } = mount(phone, link.call);
  await panel.load();
  out.empty = { hidden: panel.section.hidden, text: panel.section.querySelector(".hint")?.textContent || "" };
}

// plugin.changed reloads, debounced, and a running action keeps its state.
{
  let version = "1";
  const link = caller(async (action) => {
    if (action === "plugin.list") return { plugins: [{ id: "demo", name: "甲", version, actions: [{ name: "peek", title: "看看", risk: "read", granted: true }] }] };
    if (action === "plugin.demo.peek") return { job: "job_keep", running: true };
    throw new Error("unexpected " + action);
  });
  const { panel, time } = mount(phone, link.call);
  await panel.load();
  click(block(panel.section, "peek"), "运行");
  await flush();
  version = "2";
  await panel.note({ event: "plugin.changed", data: { plugin: "demo" } });
  await panel.note({ event: "plugin.changed", data: { plugin: "demo" } });
  const before = count(link.calls, "plugin.list");
  await time.advance(plugins.PLUGIN_RELOAD_MS - 1);
  const early = count(link.calls, "plugin.list");
  await time.advance(1);
  out.changed = {
    before,
    early,
    lists: count(link.calls, "plugin.list"),
    version: panel.section.textContent.includes("版本 2"),
    running: !!buttonNamed(panel.section, "运行中"),
    jobs: count(link.calls, "plugin.job"),
  };
}

console.log(JSON.stringify(out));
