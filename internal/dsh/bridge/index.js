// tether's bridge inside DSH. It dials the tether node on this computer and,
// after the node proves it holds the key named by tether.json, calls the
// host's session services. It never reads a credential service and never
// writes message text to a log.
"use strict";
const crypto = require("crypto");
const fs = require("fs");
const path = require("path");

const PROTOCOL = 1;
const VERSION = require("./package.json").version;
const HEX64 = /^[0-9a-f]{64}$/;
const LOOPBACK = /^ws:\/\/(127\.0\.0\.1|\[::1\]):[0-9]{1,5}\/dsh-bridge$/;
const VERSION_WORD = /^[0-9A-Za-z.\-]{1,32}$/;
const PROFILE_WORD = /^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$/;
const RETRY_MIN_MS = 2000;
const RETRY_MAX_MS = 60000;
const MAX_TEXT = 64 * 1024;
const MAX_DETAIL = 500;
const MAX_SUMMARY = 200;
const ASK_FORM_BYTES = 96 * 1024;
const ASK_QUESTIONS_MAX = 128;
const ASK_OPTIONS_MAX = 256;
const MAX_OPEN_TOOLS = 32;
const MAX_MODELS = 200;
const DEFAULT_LIMIT = 50;
const MAX_LIMIT = 500;
const WORDS = new Set(["failed", "not_found", "busy", "bad_request", "unsupported", "not_continued", "pictures_refused", "preset_refused"]);

// Pictures of a send: what DSH's prompt admission takes (attachments
// saveImages): canonical base64 bytes and the media type, after the text.
const PICTURES_MAX = 8;
const PICTURE_TYPES = new Set(["image/png", "image/jpeg", "image/gif", "image/webp"]);

function picturesOf(args) {
  const list = args.images;
  if (list === undefined || list === null) return [];
  if (!Array.isArray(list) || list.length > PICTURES_MAX) throw fail("bad_request");
  return list.map((p) => {
    const data = p && typeof p.data === "string" ? p.data : "";
    const type = p && typeof p.media_type === "string" ? p.media_type : "";
    if (!data || !PICTURE_TYPES.has(type)) throw fail("bad_request");
    return { type: "image", data, mediaType: type };
  });
}

function readConfig() {
  const c = JSON.parse(fs.readFileSync(path.join(__dirname, "tether.json"), "utf8"));
  if (!c || typeof c.url !== "string" || !LOOPBACK.test(c.url) || typeof c.keyFile !== "string" || !path.isAbsolute(c.keyFile)) {
    throw new Error("tether.json is not a bridge configuration");
  }
  return c;
}

function readKey(file) {
  const k = fs.readFileSync(file, "utf8").trim();
  if (!HEX64.test(k)) throw new Error("not a bridge key");
  return Buffer.from(k, "hex");
}

function mac(key, msg) {
  return crypto.createHmac("sha256", key).update(msg).digest();
}

function wordOf(err) {
  const c = err && (err.code || err.message);
  return WORDS.has(c) ? c : "failed";
}

function fail(code) {
  const e = new Error(code);
  e.code = code;
  return e;
}

function clip(s, n) {
  const b = Buffer.from(String(s));
  if (b.length <= n) return [b.toString("utf8"), false];
  let cut = n;
  while (cut > 0 && (b[cut] & 0xc0) === 0x80) cut--;
  return [b.subarray(0, cut).toString("utf8"), true];
}

function oneLine(s) {
  return String(s == null ? "" : s).split(/\s+/).filter(Boolean).join(" ");
}

function parseArgs(raw) {
  if (raw == null) return null;
  if (typeof raw === "string") {
    try {
      return JSON.parse(raw);
    } catch {
      return null;
    }
  }
  if (typeof raw === "object") return raw;
  return null;
}

function textOf(content) {
  if (!Array.isArray(content)) return "";
  const parts = [];
  for (const block of content) {
    if (!block || block.type === "reasoning" || block.type === "tool-call") continue;
    if (block.type === "text" && typeof block.text === "string" && block.text.trim()) parts.push(block.text);
  }
  return parts.join("\n");
}

function isPending(content) {
  if (!Array.isArray(content)) return false;
  const block = content.find((b) => b && b.type === "text" && typeof b.text === "string");
  if (!block) return false;
  try {
    const parsed = JSON.parse(block.text);
    return !!parsed && typeof parsed === "object" && parsed.pending === true;
  } catch {
    return false;
  }
}

function summaryOf(name, raw) {
  const o = parseArgs(raw);
  if (name === "ask_user_question" && o && Array.isArray(o.questions) && o.questions[0]) {
    const q = o.questions[0];
    return oneLine(typeof q.question === "string" ? q.question : name);
  }
  if (o && typeof o === "object" && !Array.isArray(o)) {
    for (const k of ["command", "cmd", "path", "file", "filePath", "file_path", "target", "targetFile", "url", "query"]) {
      if (typeof o[k] === "string" && o[k]) return oneLine(o[k]);
    }
  }
  return name || "tool";
}

// activitySummaryOf is what a running tool call works on, for the node's
// activity: a description written for people when the call carries one,
// else the summary its row shows; nothing when that would only repeat the
// tool's name.
function activitySummaryOf(name, raw) {
  const o = parseArgs(raw);
  if (o && typeof o === "object" && !Array.isArray(o) && typeof o.description === "string" && o.description.trim()) return oneLine(o.description);
  const s = summaryOf(name, raw);
  return s === (name || "tool") ? "" : s;
}

function askByteLength(s) {
  return Buffer.byteLength(String(s == null ? "" : s), "utf8");
}

function questionsOf(raw) {
  const o = parseArgs(raw);
  if (!o || !Array.isArray(o.questions)) return { oversize: false, questions: [] };
  const out = [];
  let bytes = 0;
  for (const q of o.questions) {
    if (!q || typeof q.id !== "string" || !q.id || typeof q.question !== "string") continue;
    const options = [];
    bytes += askByteLength(q.question);
    if (Array.isArray(q.options)) {
      for (const opt of q.options) {
        const label = opt && typeof opt.label === "string" ? opt.label : "";
        if (!label) continue;
        options.push({ label });
        bytes += askByteLength(label);
        if (options.length > ASK_OPTIONS_MAX || bytes > ASK_FORM_BYTES) return { oversize: true, questions: [] };
      }
    }
    out.push({ id: q.id, question: q.question, options });
    if (out.length > ASK_QUESTIONS_MAX || bytes > ASK_FORM_BYTES) return { oversize: true, questions: [] };
  }
  return { oversize: false, questions: out };
}

function askOf(callId, parsed) {
  if (!callId || !parsed) return null;
  if (parsed.oversize) return { tool_call_id: callId, kind: "question", tool: "ask_user_question", oversize: true, title: "", options: [] };
  const questions = parsed.questions || [];
  if (questions.length === 0) return null;
  const title = questions[0].question;
  const rest = [];
  for (const q of questions.slice(1)) {
    rest.push(q.question);
    for (const o of q.options || []) rest.push(o.label);
  }
  const options = (questions[0].options || []).map((o) => ({ name: o.label }));
  const ask = { tool_call_id: callId, kind: "question", tool: "ask_user_question", title, options };
  if (rest.length) ask.detail = rest.join(" ");
  ask.questions = questions.map((q) => ({ id: q.id, options: q.options.map((o) => o.label) }));
  return ask;
}

// project folds a session log into tether's read shape: user and assistant
// text, reasoning left out, tool calls as tool rows. A question card is the
// ask_user_question call that is still unanswered.
function project(events) {
  const bubbles = [];
  const tools = new Map();
  const asks = new Map();
  let open = false;
  let reason = "";
  let title = "";
  const list = Array.isArray(events) ? events : [];
  for (const ev of list) {
    if (!ev || typeof ev !== "object" || ev.ignorable === true) continue;
    const seq = Number(ev.seq);
    const at = Number(ev.time) || 0;
    const data = ev.data && typeof ev.data === "object" ? ev.data : {};
    switch (ev.type) {
      case "turn/start":
        open = true;
        break;
      case "turn/end":
        open = false;
        reason = data.reason && typeof data.reason.kind === "string" ? data.reason.kind : "";
        break;
      case "session/title":
        if (typeof data.title === "string") title = clip(oneLine(data.title), MAX_DETAIL)[0];
        break;
      case "user/message": {
        const source = data.source && data.source.kind;
        if (source === "user-question-reply") {
          if (data.source.callId) asks.delete(data.source.callId);
          break;
        }
        if (source && source !== "user") break;
        const text = textOf(data.content);
        if (!text.trim()) break;
        const [shown, truncated] = clip(text, MAX_TEXT);
        const b = { id: typeof data.id === "string" && data.id ? data.id : String(seq), rowid: seq, role: "user", text: shown, created_at: at };
        if (truncated) b.truncated = true;
        bubbles.push(b);
        break;
      }
      case "assistant/message": {
        const message = data.message && typeof data.message === "object" ? data.message : data;
        const text = textOf(message.content);
        if (!text.trim()) break;
        const [shown, truncated] = clip(text, MAX_TEXT);
        const b = { id: typeof message.id === "string" && message.id ? message.id : String(seq), rowid: seq, role: "assistant", text: shown, created_at: at };
        if (truncated) b.truncated = true;
        bubbles.push(b);
        break;
      }
      case "tool/call": {
        const name = typeof data.name === "string" && data.name ? data.name : "tool";
        const callId = typeof data.callId === "string" ? data.callId : "";
        const [summary] = clip(oneLine(summaryOf(name, data.arguments)), MAX_SUMMARY);
        const b = { id: callId || String(seq), rowid: seq, role: "tool", created_at: at, tool: { name, summary } };
        if (callId) tools.set(callId, bubbles.length);
        bubbles.push(b);
        if (name === "ask_user_question") {
          const ask = askOf(callId, questionsOf(data.arguments));
          if (ask) asks.set(callId, ask);
        }
        break;
      }
      case "tool/result": {
        const message = data.message && typeof data.message === "object" ? data.message : {};
        const callId = typeof message.toolCallId === "string" ? message.toolCallId : "";
        const i = tools.get(callId);
        if (i != null && bubbles[i] && bubbles[i].tool) {
          if (message.isError === true) bubbles[i].tool.status = "failed";
          else if (!isPending(message.content)) bubbles[i].tool.status = "done";
        }
        if (callId && asks.has(callId) && !isPending(message.content)) asks.delete(callId);
        break;
      }
      default:
        break;
    }
  }
  return { bubbles, generating: open, reason, asks: [...asks.values()], title };
}

function clampLimit(n) {
  const v = Number(n);
  if (!Number.isFinite(v) || v <= 0) return DEFAULT_LIMIT;
  return Math.min(Math.floor(v), MAX_LIMIT);
}

function pageOf(bubbles, args) {
  const limit = clampLimit(args && args.limit);
  const after = Number(args && (args.after_seq || args.after_rowid)) || 0;
  const before = Number(args && args.before_rowid) || 0;
  const page = { bubbles: [], next_after_rowid: after };
  if (after > 0) {
    for (const b of bubbles) {
      if (b.rowid > after) {
        page.bubbles.push(b);
        if (page.bubbles.length === limit) break;
      }
    }
    if (page.bubbles.length) page.next_after_rowid = page.bubbles[page.bubbles.length - 1].rowid;
    return page;
  }
  let end = bubbles.length;
  if (before > 0) {
    end = 0;
    while (end < bubbles.length && bubbles[end].rowid < before) end++;
  }
  const start = Math.max(end - limit, 0);
  page.bubbles = bubbles.slice(start, end);
  if (page.bubbles.length) {
    page.next_before_rowid = page.bubbles[0].rowid;
    if (!before) page.next_after_rowid = page.bubbles[page.bubbles.length - 1].rowid;
  }
  return page;
}

function sameDir(a, b) {
  if (!a || !b) return false;
  const na = path.normalize(String(a));
  const nb = path.normalize(String(b));
  if (process.platform === "win32") return na.toLowerCase() === nb.toLowerCase();
  return na === nb;
}

function headerOf(session) {
  const h = session && session.header;
  return h && typeof h === "object" ? h : {};
}

function isSubagent(session) {
  const h = headerOf(session);
  return h.origin === "subagent";
}

function headerSubagent(header) {
  return !!(header && header.origin === "subagent");
}

// coldHint is the desktop list's cache read: title and last prompt, no log.
// known is false when this header has no title row, so one page may fold it.
function coldHint(cache, header) {
  let block;
  if (cache && typeof cache.cachedSnapshot === "function") {
    try { block = cache.cachedSnapshot(header); } catch { block = undefined; }
  }
  if (block == null && cache && typeof cache.cachedPredecessorTitle === "function") {
    try { block = cache.cachedPredecessorTitle(header); } catch { block = undefined; }
  }
  const values = block && block.values && typeof block.values === "object" ? block.values : {};
  const known = Object.prototype.hasOwnProperty.call(values, "title") && (typeof values.title === "string" || values.title == null);
  const title = typeof values.title === "string" ? clip(oneLine(values.title), MAX_DETAIL)[0] : "";
  const meta = values.sessionListMetadata && typeof values.sessionListMetadata === "object" ? values.sessionListMetadata : null;
  const last = meta && Number(meta.lastPromptAt) || 0;
  const created = Number(header && header.createdAt) || 0;
  return { title, updated: Math.max(created, last), known };
}

function eventsOf(session) {
  if (session && typeof session.snapshotEvents === "function") {
    const ev = session.snapshotEvents();
    return Array.isArray(ev) ? ev : [];
  }
  return [];
}

function updatedAt(session, folded) {
  const ev = eventsOf(session);
  let at = Number(headerOf(session).createdAt) || 0;
  for (const e of ev) {
    const t = Number(e && e.time) || 0;
    if (t > at) at = t;
  }
  if (folded && folded.bubbles.length) {
    const last = folded.bubbles[folded.bubbles.length - 1].created_at || 0;
    if (last > at) at = last;
  }
  return at;
}

function modelID(provider, model) {
  if (typeof provider !== "string" || typeof model !== "string" || !provider || !model) return "";
  return provider + "/" + model;
}

function selectionOf(events, fallback) {
  let cur = fallback || null;
  for (const ev of events || []) {
    if (!ev || ev.type !== "model/selection" || !ev.data) continue;
    const id = modelID(ev.data.provider, ev.data.model);
    if (!id) continue;
    cur = { model_id: id };
    if (typeof ev.data.reasoningEffort === "string" && ev.data.reasoningEffort) cur.effort = ev.data.reasoningEffort;
  }
  return cur;
}

function catalogOf(raw, sessionEvents) {
  const groups = raw && Array.isArray(raw.groups) ? raw.groups : [];
  const models = [];
  for (const group of groups) {
    if (!group || models.length >= MAX_MODELS) break;
    const modelsIn = Array.isArray(group.models) ? group.models : [];
    for (const model of modelsIn) {
      if (models.length >= MAX_MODELS) break;
      const id = modelID(group.id, model && model.id);
      if (!id || id.length > 160) continue;
      const reasoning = model && model.reasoning;
      const efforts = [];
      let def = "";
      if (reasoning && Array.isArray(reasoning.efforts)) {
        for (const effort of reasoning.efforts) {
          const eid = effort && typeof effort.id === "string" ? effort.id : typeof effort === "string" ? effort : "";
          if (eid && /^[A-Za-z0-9][A-Za-z0-9_-]{0,31}$/.test(eid)) efforts.push(eid);
        }
        if (typeof reasoning.defaultEffort === "string") def = reasoning.defaultEffort;
      }
      const display = model && typeof model.name === "string" && model.name ? model.name : (model && model.id) || id;
      models.push({ id, display: clip(oneLine(display), 120)[0], efforts, default_effort: def });
    }
  }
  const d = raw && raw.default;
  let current = null;
  if (d && typeof d === "object") {
    const id = modelID(d.provider, d.model);
    if (id) {
      current = { model_id: id };
      if (typeof d.reasoningEffort === "string" && d.reasoningEffort) current.effort = d.reasoningEffort;
    }
  }
  const picked = selectionOf(sessionEvents, current);
  return { models, current: picked };
}

function answersFor(ask, text) {
  const questions = ask && Array.isArray(ask.questions) ? ask.questions : [];
  if (questions.length !== 1) return null;
  const q = questions[0];
  const labels = Array.isArray(q.options) ? q.options : [];
  if (labels.includes(text)) return [{ id: q.id, selected: [text] }];
  return [{ id: q.id, selected: [], custom: text }];
}

function explicitAnswers(raw) {
  if (!Array.isArray(raw) || raw.length === 0 || raw.length > ASK_QUESTIONS_MAX) return null;
  const out = [];
  for (const item of raw) {
    if (!item || typeof item.id !== "string" || !item.id || !Array.isArray(item.selected)) return null;
    if (item.selected.length > ASK_OPTIONS_MAX) return null;
    if (!item.selected.every((s) => typeof s === "string")) return null;
    const one = { id: item.id, selected: item.selected };
    if (typeof item.custom === "string" && item.custom) one.custom = item.custom;
    out.push(one);
  }
  return out;
}

// DSH NEXT runs the host in the profile directory. Stable DSH Desktop runs it
// in the user's home, so there the name the installer recorded is used.
function profileName(installed, env = process.env, cwd = process.cwd()) {
  const word = (v) => typeof v === "string" && PROFILE_WORD.test(v);
  if (word(env.DSH_PROFILE)) return env.DSH_PROFILE;
  if (path.basename(path.dirname(cwd)) === "profiles" && word(path.basename(cwd))) return path.basename(cwd);
  return word(installed) ? installed : "desktop";
}

function homeDir() {
  const h = process.env.DSH_HOME;
  if (typeof h !== "string" || !h || !path.isAbsolute(h) || /[\r\n]/.test(h) || h.length > 512) return "";
  return h;
}

function versionWord(value) {
  const v = value && typeof value.version === "string" ? value.version : "";
  return VERSION_WORD.test(v) ? v : "";
}

// The installed bundle is a junction outside the profile, so Node resolves
// this file from its real path and cannot see the app's node_modules.
// The host entry (argv) still can.
function harnessVersion() {
  try {
    const found = versionWord(require("@deepseek-ai/dsh/package.json"));
    if (found) return found;
  } catch {
    /* resolved from the junction target, not the app */
  }
  let createRequire;
  try {
    createRequire = require("module").createRequire;
  } catch {
    return "";
  }
  if (typeof createRequire !== "function") return "";
  const seen = new Set();
  for (const entry of process.argv) {
    if (typeof entry !== "string") continue;
    const ext = path.extname(entry).toLowerCase();
    if (ext !== ".js" && ext !== ".mjs" && ext !== ".cjs") continue;
    const abs = path.resolve(entry);
    if (seen.has(abs)) continue;
    seen.add(abs);
    try {
      const found = versionWord(createRequire(abs)("@deepseek-ai/dsh/package.json"));
      if (found) return found;
    } catch {
      /* this entry cannot see the harness package */
    }
  }
  return "";
}

function uuid() {
  if (typeof crypto.randomUUID === "function") return crypto.randomUUID();
  return crypto.randomBytes(16).toString("hex");
}

// Host prompt(request, signal) reads signal before it admits the message.
function promptSignal() {
  return new AbortController().signal;
}

class TetherDSHBridge {
  static inject = ["sessions", "sessionController", "userQuestions", "sessionQuery", "sessionProjectionCache", "typertGateway"];

  constructor(ctx) {
    this.ctx = ctx;
    this.stopped = false;
    this.ws = null;
    this.retry = null;
    this.delay = RETRY_MIN_MS;
    this.cfg = null;
    this.down = "";
    this.ready = false;
    this.openAsks = new Map();
    this.openTools = new Map(); // session id -> tool call ids told to the node and not ended
    this.phases = new Map(); // session id -> what the node was last told of the model: thinking or working
    try {
      this.cfg = readConfig();
    } catch {
      this.down = "config";
      return;
    }
    if (typeof ctx.effect === "function") {
      try {
        ctx.effect(() => () => this.stop());
      } catch {
        /* a host without effects still dials until the process ends */
      }
    }
    this.watch();
    this.connect();
  }

  watch() {
    const on = this.ctx && this.ctx.on;
    if (typeof on !== "function") return;
    on.call(this.ctx, "session/created", (session) => this.onCreated(session));
    on.call(this.ctx, "session/disposed", (session) => this.onDisposed(session));
    on.call(this.ctx, "session/event", (session, event) => this.onSessionEvent(session, event));
  }

  emit(data) {
    if (!this.ready) return;
    const WS = this.socket();
    const ws = this.ws;
    if (!WS || !ws || ws.readyState !== WS.OPEN) return;
    try {
      ws.send(JSON.stringify({ op: "event", data }));
    } catch {
      /* the next reconnect announces the current sessions */
    }
  }

  onCreated(session) {
    if (!session || isSubagent(session)) return;
    const folded = project(eventsOf(session));
    this.emit({ kind: "created", id: session.id, title: folded.title, workspace: headerOf(session).cwd || "", updated_at: updatedAt(session, folded), generating: folded.generating });
  }

  onDisposed(session) {
    if (!session || !session.id) return;
    this.openAsks.delete(session.id);
    this.forgetActivity(session.id);
    this.emit({ kind: "disposed", id: session.id });
  }

  onSessionEvent(session, event) {
    if (!session || isSubagent(session) || !event || event.ignorable === true) return;
    const id = session.id;
    const data = event.data && typeof event.data === "object" ? event.data : {};
    switch (event.type) {
      case "turn/start":
        this.forgetActivity(id);
        this.emit({ kind: "generating", id, generating: true });
        break;
      case "turn/end":
        this.forgetActivity(id);
        this.emit({ kind: "generating", id, generating: false, reason: data.reason && typeof data.reason.kind === "string" ? data.reason.kind : "" });
        break;
      case "session/title":
        if (typeof data.title === "string") this.emit({ kind: "title", id, title: clip(oneLine(data.title), MAX_DETAIL)[0] });
        break;
      case "tool/call":
        if (data.name === "ask_user_question" && typeof data.callId === "string") {
          const ask = askOf(data.callId, questionsOf(data.arguments));
          if (ask) {
            const held = this.openAsks.get(id) || new Map();
            held.set(data.callId, ask);
            this.openAsks.set(id, held);
            this.emit({ kind: "ask", id, ask });
          }
        } else this.toolStarted(id, data);
        break;
      case "tool/result": {
        const message = data.message && typeof data.message === "object" ? data.message : {};
        const call = message.toolCallId;
        if (typeof call === "string" && !isPending(message.content)) {
          this.clearAsk(id, call);
          this.toolEnded(id, call);
        }
        break;
      }
      case "user/message":
        if (data.source && data.source.kind === "user-question-reply" && data.source.callId) this.clearAsk(id, data.source.callId);
        break;
      case "assistant/chunk":
      case "assistant/live-chunk": {
        const chunk = data.chunk && typeof data.chunk === "object" ? data.chunk : {};
        if (chunk.type === "reasoning-delta") this.phase(id, "thinking");
        else if (chunk.type === "text-delta" || chunk.type === "tool-call-delta") this.phase(id, "working");
        break;
      }
      default:
        break;
    }
  }

  // toolStarted tells the node a tool call that is not the question tool
  // started: its name and the clipped summary of what it works on, never
  // its arguments.
  toolStarted(id, data) {
    const callId = typeof data.callId === "string" ? data.callId : "";
    if (!callId || callId.length > 128) return;
    const name = typeof data.name === "string" && data.name ? data.name : "tool";
    const held = this.openTools.get(id) || new Set();
    if (held.size >= MAX_OPEN_TOOLS) held.delete(held.values().next().value);
    held.add(callId);
    this.openTools.set(id, held);
    this.phases.delete(id);
    const [summary] = clip(oneLine(activitySummaryOf(name, data.arguments)), MAX_SUMMARY);
    this.emit({ kind: "tool", id, call_id: callId, name: clip(oneLine(name), 64)[0], summary });
  }

  // toolEnded tells the node a call it was told of has its result.
  toolEnded(id, callId) {
    const held = this.openTools.get(id);
    if (!held || !held.delete(callId)) return;
    this.phases.delete(id);
    this.emit({ kind: "tool_result", id, call_id: callId });
  }

  // phase tells the node whether the model reasons or writes, once per
  // change: chunks come many a second.
  phase(id, phase) {
    if (this.phases.get(id) === phase) return;
    this.phases.set(id, phase);
    this.emit({ kind: "phase", id, phase });
  }

  forgetActivity(id) {
    this.openTools.delete(id);
    this.phases.delete(id);
  }

  clearAsk(id, call) {
    const held = this.openAsks.get(id);
    if (!held || !held.has(call)) return;
    held.delete(call);
    this.emit({ kind: "ask_cleared", id, tool_call_id: call });
  }

  stop() {
    this.stopped = true;
    clearTimeout(this.retry);
    if (this.ws) {
      try { this.ws.close(); } catch { /* already gone */ }
    }
  }

  schedule() {
    if (this.stopped) return;
    this.retry = setTimeout(() => this.connect(), this.delay);
    this.delay = Math.min(this.delay * 2, RETRY_MAX_MS);
  }

  socket() {
    if (typeof WebSocket === "function") return WebSocket;
    if (typeof globalThis !== "undefined" && typeof globalThis.WebSocket === "function") return globalThis.WebSocket;
    return null;
  }

  connect() {
    if (this.stopped) return;
    const WS = this.socket();
    if (!WS) {
      this.down = "no-websocket";
      this.schedule();
      return;
    }
    let key;
    try {
      key = readKey(this.cfg.keyFile);
    } catch {
      this.schedule();
      return;
    }
    let ws;
    try {
      ws = new WS(this.cfg.url);
    } catch {
      this.schedule();
      return;
    }
    this.ws = ws;
    const nonce = crypto.randomBytes(32).toString("hex");
    let stage = "challenge";
    let challenge = "";
    const send = (m) => {
      if (ws.readyState === WS.OPEN) ws.send(JSON.stringify(m));
    };
    ws.onmessage = async (ev) => {
      let m;
      try {
        m = JSON.parse(typeof ev.data === "string" ? ev.data : "");
      } catch {
        ws.close();
        return;
      }
      if (!m || typeof m !== "object") {
        ws.close();
        return;
      }
      if (stage === "challenge") {
        if (typeof m.challenge !== "string" || !HEX64.test(m.challenge)) {
          ws.close();
          return;
        }
        challenge = m.challenge;
        stage = "proof";
        send({ hmac: mac(key, challenge).toString("hex"), nonce, bridge: PROTOCOL, hello: { version: VERSION } });
        return;
      }
      if (stage === "proof") {
        const want = mac(key, "tether-node|" + nonce + "|" + challenge);
        let got;
        try {
          got = typeof m.proof === "string" && HEX64.test(m.proof) ? Buffer.from(m.proof, "hex") : Buffer.alloc(0);
        } catch {
          got = Buffer.alloc(0);
        }
        if (m.ok !== true || got.length !== want.length || !crypto.timingSafeEqual(got, want)) {
          ws.close();
          return;
        }
        stage = "ready";
        this.ready = true;
        this.delay = RETRY_MIN_MS;
        this.down = "";
        send({
          hello: {
            version: VERSION,
            profile: profileName(this.cfg.profile),
            home: homeDir(),
            harness_version: harnessVersion(),
            images: true,
            execution: !!this.permissionServices(),
          },
        });
        try { this.announce(send); } catch { /* a bad session must not drop the socket */ }
        return;
      }
      if (typeof m.id !== "string" || typeof m.op !== "string") return;
      try {
        send({ id: m.id, ok: true, result: await this.op(m.op, m.args || {}) });
      } catch (err) {
        send({ id: m.id, ok: false, error: wordOf(err) });
      }
    };
    ws.onclose = () => {
      if (this.ws === ws) {
        this.ws = null;
        this.ready = false;
      }
      this.schedule();
    };
    ws.onerror = () => {};
  }

  sessions() {
    const svc = this.ctx.sessions;
    if (!svc || typeof svc.list !== "function") return [];
    const all = svc.list() || [];
    return all.filter((s) => s && !isSubagent(s));
  }

  session(id) {
    const s = this.attached(id);
    if (!s || isSubagent(s)) throw fail("not_found");
    return s;
  }

  attached(id) {
    const svc = this.ctx && this.ctx.sessions;
    if (!svc || typeof svc.get !== "function") return null;
    return svc.get(id) || null;
  }

  query() {
    const direct = this.ctx && this.ctx.sessionQuery;
    if (direct && (typeof direct.listSessions === "function" || typeof direct.readSession === "function" || typeof direct.readTitle === "function")) return direct;
    return this.service("sessionQuery");
  }

  projectionCache() {
    if (this.ctx && this.ctx.sessionProjectionCache) return this.ctx.sessionProjectionCache;
    return this.service("sessionProjectionCache");
  }

  gateway() {
    if (this.ctx && this.ctx.typertGateway) return this.ctx.typertGateway;
    return this.service("typertGateway");
  }

  service(name) {
    if (!this.ctx || typeof this.ctx.get !== "function") return null;
    try {
      return this.ctx.get(name) || null;
    } catch {
      return null;
    }
  }

  // readLog is sessionController.inspect: the log, without starting a turn.
  async readLog(id) {
    const ctrl = this.ctx && this.ctx.sessionController;
    if (ctrl && typeof ctrl.inspect === "function") {
      try {
        const got = await ctrl.inspect(id);
        if (!got || typeof got !== "object") return null;
        const header = got.meta && typeof got.meta === "object" ? got.meta : got.header && typeof got.header === "object" ? got.header : {};
        return { header, events: Array.isArray(got.events) ? got.events : [] };
      } catch {
        return null;
      }
    }
    const q = this.query();
    if (q && typeof q.readSession === "function") {
      try {
        const got = await q.readSession(id);
        if (!got || typeof got !== "object") return null;
        const header = got.session && typeof got.session === "object" ? got.session : got.header && typeof got.header === "object" ? got.header : {};
        return { header, events: Array.isArray(got.events) ? got.events : [] };
      } catch {
        return null;
      }
    }
    return null;
  }

  async view(id) {
    const live = this.attached(id);
    if (live) {
      if (isSubagent(live)) throw fail("not_found");
      return { header: headerOf(live), events: eventsOf(live) };
    }
    const loaded = await this.readLog(id);
    if (!loaded || headerSubagent(loaded.header)) throw fail("not_found");
    return loaded;
  }

  // resumeSession is sessionController.resolveAgent, which resumes a past
  // session (agents.resume resumeSessionId) before a prompt.
  async resumeSession(id) {
    const ctrl = this.ctx && this.ctx.sessionController;
    if (!ctrl || typeof ctrl.resolveAgent !== "function") throw fail("not_found");
    let found;
    try {
      found = await ctrl.resolveAgent(id);
    } catch {
      throw fail("not_found");
    }
    if (!found || found.error) throw fail("not_found");
    if (found.agent || found.id || found.session) return;
    throw fail("not_found");
  }

  async coldTitle(id) {
    const q = this.query();
    if (!q || typeof q.readTitle !== "function") return "";
    try {
      const got = await q.readTitle(id);
      const text = typeof got === "string" ? got : got && typeof got.title === "string" ? got.title : "";
      return text ? clip(oneLine(text), MAX_DETAIL)[0] : "";
    } catch {
      return "";
    }
  }

  // settleOpen answers a question the tool is still waiting on. The desktop
  // settles the same pending user-questions/request the gateway is holding
  // for the renderer ($events/result, kind result).
  settleOpen(sessionId, ask, answer) {
    const gw = this.gateway();
    const pending = gw && gw.pendingRemoteEvents;
    if (!pending || typeof pending.values !== "function" || typeof gw.settleRemoteEvent !== "function") return false;
    // The desktop forwards this waterfall with the question list. This build's
    // stored request has no wait.callId; the tool call id is only on the session
    // log. Without a call id the request must be this session's, carry the same
    // question ids as the card being answered, and be the only such request:
    // an answer never goes to another session's question or to a different one.
    const callId = ask.tool_call_id;
    const want = (Array.isArray(ask.questions) ? ask.questions : []).map((q) => q.id).join("\n");
    const rows = [];
    for (const item of pending.values()) {
      const frame = item && item.frame;
      if (!frame || frame.event !== "user-questions/request") continue;
      if (frame.agentId !== sessionId) continue;
      const req = frame.request && typeof frame.request === "object" ? frame.request : {};
      const wait = req.wait && typeof req.wait === "object" ? req.wait : {};
      const id = typeof wait.callId === "string" ? wait.callId : typeof req.callId === "string" ? req.callId : "";
      const asked = Array.isArray(req.questions) ? req.questions : [];
      const ids = asked.map((q) => (q && typeof q.id === "string" ? q.id : "")).join("\n");
      rows.push({ item, id, same: asked.length === 0 || ids === want });
    }
    const exact = rows.find((row) => row.id && row.id === callId);
    const bare = rows.filter((row) => !row.id && row.same);
    const match = exact ? exact.item : bare.length === 1 ? bare[0].item : null;
    if (!match) return false;
    gw.settleRemoteEvent(match, { kind: "result", value: answer });
    return true;
  }

  announce(send) {
    for (const s of this.sessions()) {
      const folded = project(eventsOf(s));
      const id = s.id;
      send({ op: "event", data: { kind: "created", id, title: folded.title, workspace: headerOf(s).cwd || "", updated_at: updatedAt(s, folded), generating: folded.generating } });
      if (folded.title) send({ op: "event", data: { kind: "title", id, title: folded.title } });
      send({ op: "event", data: { kind: "generating", id, generating: folded.generating, reason: folded.reason } });
      const held = new Map();
      for (const ask of folded.asks) {
        held.set(ask.tool_call_id, ask);
        send({ op: "event", data: { kind: "ask", id, ask } });
      }
      this.openAsks.set(id, held);
    }
  }

  async op(name, args) {
    switch (name) {
      case "list": return this.list(args);
      case "read": return this.read(args);
      case "send": return this.send(args);
      case "new": return this.create(args);
      case "interrupt": return this.interrupt(args);
      case "answer": return this.answer(args);
      case "models": return this.models(args);
      case "status": return this.status();
      default: throw fail("unsupported");
    }
  }

  async list(args) {
    const limit = clampLimit(args.limit);
    const workspace = typeof args.workspace === "string" ? args.workspace : "";
    const q = this.query();
    if (!q || typeof q.listSessions !== "function") return this.listAttached(limit, workspace);
    let listed;
    try {
      listed = await q.listSessions();
    } catch {
      return this.listAttached(limit, workspace);
    }
    if (!Array.isArray(listed)) return this.listAttached(limit, workspace);
    const cache = this.projectionCache();
    const rows = [];
    for (const rec of listed) {
      const header = rec && rec.header && typeof rec.header === "object" ? rec.header : {};
      const id = typeof header.id === "string" && header.id ? header.id : "";
      if (!id || headerSubagent(header)) continue;
      const live = this.attached(id);
      if (!live && (typeof header.cwd !== "string" || !header.cwd)) continue;
      if (live && isSubagent(live)) continue;
      const cwd = String((live ? headerOf(live).cwd : header.cwd) || "");
      if (workspace && !sameDir(cwd, workspace)) continue;
      if (live) {
        const folded = project(eventsOf(live));
        rows.push({
          id,
          title: folded.title,
          workspace: cwd,
          updated_at: updatedAt(live, folded),
          generating: folded.generating,
        });
        continue;
      }
      const hint = coldHint(cache, header);
      const row = {
        id,
        title: hint.title,
        workspace: cwd,
        updated_at: hint.updated,
        generating: false,
      };
      if (!hint.known) row.coldTitle = id;
      rows.push(row);
    }
    rows.sort((a, b) => b.updated_at - a.updated_at || String(a.id).localeCompare(String(b.id)));
    const page = rows.slice(0, limit);
    for (const row of page) {
      if (!row.coldTitle) continue;
      const title = await this.coldTitle(row.coldTitle);
      if (title) row.title = title;
      delete row.coldTitle;
    }
    return page;
  }

  listAttached(limit, workspace) {
    const rows = [];
    for (const s of this.sessions()) {
      const folded = project(eventsOf(s));
      const cwd = headerOf(s).cwd || "";
      if (workspace && !sameDir(cwd, workspace)) continue;
      rows.push({
        id: s.id,
        title: folded.title,
        workspace: cwd,
        updated_at: updatedAt(s, folded),
        generating: folded.generating,
      });
    }
    rows.sort((a, b) => b.updated_at - a.updated_at || String(a.id).localeCompare(String(b.id)));
    return rows.slice(0, limit);
  }

  async read(args) {
    const view = await this.view(String(args.id || ""));
    const folded = project(view.events);
    const page = pageOf(folded.bubbles, args);
    const session = { header: view.header, snapshotEvents: () => view.events };
    return {
      ...page,
      generating: folded.generating,
      asks: folded.asks,
      title: folded.title,
      workspace: view.header.cwd || "",
      updated_at: updatedAt(session, folded),
    };
  }

  async applyModel(sessionId, model, effort) {
    if (!model && !effort) return;
    let provider = "";
    let name = "";
    if (model) {
      const i = String(model).indexOf("/");
      if (i <= 0 || i === model.length - 1) throw fail("bad_request");
      provider = model.slice(0, i);
      name = model.slice(i + 1);
    } else {
      // an effort alone goes with the model this session uses now, the
      // profile default only when it has chosen none
      const cat = await this.ctx.sessionController.modelCatalog();
      let events = [];
      try {
        events = eventsOf(this.session(sessionId));
      } catch {
        events = [];
      }
      const cur = catalogOf(cat, events).current;
      const i = cur ? cur.model_id.indexOf("/") : -1;
      if (i <= 0) throw fail("bad_request");
      provider = cur.model_id.slice(0, i);
      name = cur.model_id.slice(i + 1);
    }
    const req = { sessionId, provider, model: name };
    if (effort) req.reasoningEffort = effort;
    await this.ctx.sessionController.selectModel(req);
  }

  // promptWith hands DSH one message; a refusal of its pictures (the model
  // takes no images, a picture DSH will not store) is pictures_refused.
  async promptWith(id, text, pictures) {
    try {
      await this.ctx.sessionController.prompt({
        sessionId: id,
        requestId: uuid(),
        content: [{ type: "text", text }, ...pictures],
      }, promptSignal());
    } catch (err) {
      const said = String((err && (err.code || err.message)) || "");
      if (pictures.length && /attachment|image/i.test(said)) throw fail("pictures_refused");
      throw err;
    }
  }

  async send(args) {
    const id = String(args.id || "");
    const text = typeof args.text === "string" ? args.text : "";
    if (!text.trim()) throw fail("bad_request");
    const pictures = picturesOf(args);
    const live = this.attached(id);
    let folded;
    if (live) {
      if (isSubagent(live)) throw fail("not_found");
      folded = project(eventsOf(live));
    } else {
      const loaded = await this.readLog(id);
      if (!loaded || headerSubagent(loaded.header)) throw fail("not_found");
      folded = project(loaded.events);
      if (folded.generating || folded.asks.length) throw fail("busy");
      await this.resumeSession(id);
    }
    if (live && (folded.generating || folded.asks.length)) throw fail("busy");
    const model = typeof args.model === "string" ? args.model : "";
    const effort = typeof args.effort === "string" ? args.effort : "";
    await this.applyModel(id, model, effort);
    await this.promptWith(id, text, pictures);
    return { accepted: true };
  }

  permissionServices() {
    try {
      const presets = this.ctx.get?.("permissionPresets") || this.ctx.permissionPresets;
      const approval = this.ctx.get?.("approval") || this.ctx.approval;
      if (typeof presets?.resolve === "function" && typeof presets.apply === "function" &&
          typeof presets.current === "function" && typeof approval?.setPolicy === "function") {
        return { presets, approval };
      }
    } catch { return null; }
    return null;
  }

  executionPreset(mode) {
    if (mode === undefined) return null;
    const services = this.permissionServices();
    const name = mode === "workspace" ? "workspace-write" : mode === "full" ? "danger-full-access" : "";
    const policy = mode === "workspace" ? "ask" : "never";
    if (!services || !name) throw fail("preset_refused");
    const { presets, approval } = services;
    const verify = () => {
      if (!Array.isArray(presets.names) || !presets.names.includes(name)) throw fail("preset_refused");
      const spec = presets.resolve(name);
      if (spec?.sandbox !== name || spec.approval !== policy) throw fail("preset_refused");
    };
    verify();
    return async (id) => {
      const agent = await this.agent(id);
      if (!agent?.session) throw fail("preset_refused");
      verify();
      await presets.apply(agent.session, name, (value) => {
        if (value !== policy) throw fail("preset_refused");
        return approval.setPolicy(agent, value);
      });
      if (presets.current(agent.session) !== name) throw fail("preset_refused");
    };
  }

  async create(args) {
    const cwd = typeof args.cwd === "string" ? args.cwd : "";
    const text = typeof args.text === "string" ? args.text : "";
    if (!cwd || !path.isAbsolute(cwd) || !text.trim()) throw fail("bad_request");
    const pictures = picturesOf(args);
    const applyPreset = this.executionPreset(args.execution);
    const created = await this.ctx.sessionController.create({ cwd });
    const id = created && typeof created.sessionId === "string" ? created.sessionId : "";
    if (!id) throw fail("failed");
    const model = typeof args.model === "string" ? args.model : "";
    const effort = typeof args.effort === "string" ? args.effort : "";
    await this.applyModel(id, model, effort);
    if (applyPreset) await applyPreset(id);
    await this.promptWith(id, text, pictures);
    return { conversation: id };
  }

  interrupt(args) {
    const id = String(args.id || "");
    this.session(id);
    return this.ctx.sessionController.cancel({ sessionId: id });
  }

  async answer(args) {
    const id = String(args.id || "");
    const call = String(args.tool_call_id || args.call_id || "");
    const view = await this.view(id);
    const folded = project(view.events);
    const ask = folded.asks.find((a) => a.tool_call_id === call);
    if (!ask) return { resolved: true };
    let answers = explicitAnswers(args.answers);
    if (!answers) {
      const text = typeof args.text === "string" && args.text ? args.text : typeof args.answer === "string" ? args.answer : typeof args.option_id === "string" ? args.option_id : "";
      if (!text.trim()) throw fail("bad_request");
      answers = answersFor(ask, text);
      if (!answers) throw fail("bad_request");
    }
    const batch = { answers };
    // An open question is the tool call the desktop is still holding. Settle
    // that pending request. userQuestions.answer is only for one the host has
    // already continued.
    if (this.settleOpen(id, ask, batch)) {
      this.clearAsk(id, call);
      return { answered: true };
    }
    const agent = await this.agent(id);
    if (!agent) return { resolved: true };
    const ok = await this.ctx.userQuestions.answer(agent, call, batch);
    if (ok === false) throw fail("not_continued");
    this.clearAsk(id, call);
    return { answered: true };
  }

  async agent(id) {
    const ctrl = this.ctx.sessionController;
    if (ctrl && typeof ctrl.resolveAgent === "function") {
      const found = await ctrl.resolveAgent(id);
      if (found && found.agent) return found.agent;
    }
    if (typeof this.ctx.get === "function") {
      const agents = this.ctx.get("agents");
      if (agents && typeof agents.get === "function") return agents.get(id) || null;
    }
    return null;
  }

  async models(args) {
    const cat = await this.ctx.sessionController.modelCatalog();
    let events = [];
    if (args && args.id) {
      try {
        events = eventsOf(this.session(String(args.id)));
      } catch {
        events = [];
      }
    }
    const out = catalogOf(cat, events);
    if (!out.current) delete out.current;
    return out;
  }

  status() {
    let generating = 0;
    let questions = 0;
    const sessions = this.sessions();
    for (const s of sessions) {
      const folded = project(eventsOf(s));
      if (folded.generating) generating++;
      questions += folded.asks.length;
    }
    return {
      version: VERSION,
      profile: profileName(this.cfg ? this.cfg.profile : ""),
      home: homeDir(),
      harness_version: harnessVersion(),
      sessions: sessions.length,
      generating,
      questions,
    };
  }
}

module.exports = TetherDSHBridge;
module.exports.project = project;
module.exports.pageOf = pageOf;
module.exports.harnessVersion = harnessVersion;
module.exports.profileName = profileName;
