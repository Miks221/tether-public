// Runs the DSH bridge against a fake Cordis ctx. The tether node (or the
// no-websocket / bad-config / events modes) is selected by argv:
//   node bridge_harness.mjs serve <pluginDir> <fixture.json>
//   node bridge_harness.mjs no-websocket <pluginDir>
//   node bridge_harness.mjs bad-config <pluginDir>
//   node bridge_harness.mjs events <pluginDir>   (what a turn makes the bridge tell the node)
import { createRequire } from "node:module";
import fs from "node:fs";
import path from "node:path";

const mode = process.argv[2];
const pluginDir = process.argv[3];
const fixturePath = process.argv[4];
const require = createRequire(path.join(pluginDir, "package.json"));
const Plugin = require(path.join(pluginDir, "index.js"));

function report(obj) {
  process.stdout.write(JSON.stringify(obj) + "\n");
}

function bareCtx() {
  return {
    on() {},
    sessions: { list() { return []; }, get() { return undefined; } },
    logger: { warn() {}, info() {}, error() {} },
  };
}

if (mode === "no-websocket") {
  const saved = globalThis.WebSocket;
  globalThis.WebSocket = undefined;
  let plugin;
  try {
    plugin = new Plugin(bareCtx());
  } catch {
    report({ threw: true });
    process.exit(1);
  }
  plugin.stop();
  globalThis.WebSocket = saved;
  report({ threw: false, down: plugin.down });
  process.exit(0);
}

if (mode === "bad-config") {
  let opens = 0;
  const Real = globalThis.WebSocket;
  if (typeof Real === "function") {
    globalThis.WebSocket = function (...args) {
      opens++;
      return new Real(...args);
    };
  }
  let plugin;
  try {
    plugin = new Plugin(bareCtx());
  } catch {
    report({ threw: true });
    process.exit(1);
  }
  plugin.stop();
  report({ threw: false, opens, down: plugin.down });
  process.exit(0);
}

const COLD = "session-77777777-7777-4777-8777-777777777777";
const NEWEST = "session-12121212-1212-4212-8212-121212121212";
const COLD_OLD = "session-13131313-1313-4313-8313-131313131313";
const COLD_BUSY = "session-14141414-1414-4414-8414-141414141414";
const COLD_SUB = "session-15151515-1515-4515-8515-151515151515";
const OPEN = "session-66666666-6666-4666-8666-666666666666";
const MISSING = "session-16161616-1616-4616-8616-161616161616";
const OWN_MODEL = "session-55555555-5555-4555-8555-555555555555";

function question(callId) {
  return {
    type: "tool/call",
    seq: 7,
    time: 1700,
    data: {
      callId,
      name: "ask_user_question",
      arguments: { questions: [{ id: "q1", question: "Pick a color?", options: [{ label: "Red" }, { label: "Blue" }] }] },
    },
  };
}

function userEvent(text, time) {
  return {
    type: "user/message",
    seq: 0,
    time,
    data: { id: "u", role: "user", content: [{ type: "text", text }], source: { kind: "user" } },
  };
}

if (mode === "selftest") {
  const saved = globalThis.WebSocket;
  globalThis.WebSocket = function DummySocket() {
    this.readyState = 0;
    this.send = () => {};
    this.close = () => {
      this.readyState = 3;
      if (this.onclose) this.onclose();
    };
  };
  globalThis.WebSocket.OPEN = 1;
  const world = createWorld([minimalContinued()]);
  const plugin = new Plugin(world.ctx);
  const failures = await runChecks(plugin, world);
  plugin.stop();
  globalThis.WebSocket = saved;
  report({ ok: failures.length === 0, failures });
  process.exit(failures.length === 0 ? 0 : 1);
}

if (mode === "events") {
  // one turn's session events, and the frames the bridge sends for them,
  // read off a socket that only records
  const sent = [];
  const handlers = new Map();
  const saved = globalThis.WebSocket;
  function Recorder() {
    this.readyState = 0;
    this.send = (s) => sent.push(JSON.parse(s));
    this.close = () => {
      this.readyState = 3;
    };
  }
  Recorder.OPEN = 1;
  globalThis.WebSocket = Recorder;
  const plugin = new Plugin({ ...bareCtx(), on(name, fn) { handlers.set(name, fn); } });
  if (!plugin.ws) {
    report({ error: "no socket", down: plugin.down });
    process.exit(1);
  }
  plugin.ready = true;
  plugin.ws.readyState = 1;
  const session = { id: "session-11111111-1111-4111-8111-111111111111", header: { cwd: "C:/work/app", createdAt: 1 } };
  const fire = (type, data) => handlers.get("session/event")(session, { type, seq: 0, time: 1, data });
  const result = (callId, text) => ({ message: { toolCallId: callId, isError: false, content: [{ type: "text", text }] } });
  fire("turn/start", { turn: 1 });
  fire("assistant/live-chunk", { chunk: { type: "reasoning-delta", index: 0, text: "hm" } });
  fire("assistant/live-chunk", { chunk: { type: "reasoning-delta", index: 0, text: "m" } });
  fire("assistant/live-chunk", { chunk: { type: "text-delta", index: 1, text: "ok" } });
  fire("tool/call", { callId: "t1", name: "execute", arguments: { command: "go test ./...", description: "Run the tests" } });
  fire("tool/result", result("t1", "PASS"));
  fire("tool/call", question("q1").data);
  fire("tool/result", result("q1", "{\"pending\":true}"));
  fire("tool/result", result("q1", "Red"));
  fire("tool/call", { callId: "t2", name: "read", arguments: "{\"path\":\"C:/work/app/main.go\"}" });
  fire("tool/result", result("t2", "{\"pending\":true}"));
  fire("turn/end", { turn: 1, reason: { kind: "completed" } });
  plugin.stop();
  globalThis.WebSocket = saved;
  report({ events: sent.filter((m) => m && m.op === "event").map((m) => m.data) });
  process.exit(0);
}

const doc = JSON.parse(fs.readFileSync(fixturePath, "utf8"));
const sessions = [
  doc,
  {
    id: "session-22222222-2222-4222-8222-222222222222",
    header: { cwd: "C:/work/app", origin: "subagent", parentSession: doc.id, createdAt: 2000 },
    events: [],
  },
  {
    id: "session-44444444-4444-4444-8444-444444444444",
    header: { cwd: "C:/work/app", createdAt: 1 },
    events: [],
  },
  {
    // this one chose a model that is not the profile default
    id: OWN_MODEL,
    header: { cwd: "C:/work/app", createdAt: 1 },
    events: [
      { type: "model/selection", time: 1, data: { provider: "deepseek-official", model: "deepseek-v4-pro", reasoningEffort: "low" } },
    ],
  },
];
const world = createWorld(sessions);
const plugin = new Plugin(world.ctx);
report({ ready: true, down: plugin.down || "" });

function minimalContinued() {
  return {
    id: "session-11111111-1111-4111-8111-111111111111",
    header: { cwd: "C:/work/app", createdAt: 900 },
    events: [
      userEvent("hello", 1000),
      { type: "turn/end", seq: 5, time: 1500, data: { turn: 1, reason: { kind: "completed" } } },
      question("qcall"),
      {
        type: "tool/result",
        seq: 8,
        time: 1800,
        data: { message: { toolCallId: "qcall", isError: false, content: [{ type: "text", text: "{\"pending\":true}" }] } },
      },
    ],
  };
}

function createWorld(liveRows) {
  const open = {
    id: OPEN,
    header: { cwd: "C:/work/app", createdAt: 40 },
    events: [question("opencall"), { ...question("bare"), seq: 8, time: 1710 }, { ...question("stuck"), seq: 9, time: 1720 }],
  };
  const cold = {
    id: COLD,
    header: { cwd: "C:/work/cold", createdAt: 4000 },
    events: [
      userEvent("cold-hello", 4100),
      { type: "turn/start", seq: 1, time: 4200, data: { turn: 1 } },
      { type: "turn/end", seq: 2, time: 4300, data: { turn: 1, reason: { kind: "completed" } } },
      { type: "session/title", seq: 3, time: 4400, data: { title: "Cold" } },
    ],
  };
  const newest = {
    id: NEWEST,
    header: { cwd: "C:/work/newest", createdAt: 9500 },
    events: [
      userEvent("newest-hello", 9510),
      { type: "session/title", seq: 1, time: 9600, data: { title: "Newest" } },
    ],
  };
  const older = {
    id: COLD_OLD,
    header: { cwd: "C:/work/old", createdAt: 100 },
    events: [{ type: "session/title", seq: 0, time: 100, data: { title: "Old" } }],
  };
  const busy = {
    id: COLD_BUSY,
    header: { cwd: "C:/work/busy", createdAt: 50 },
    events: [{ type: "turn/start", seq: 0, time: 50, data: { turn: 1 } }],
  };
  const coldSub = {
    id: COLD_SUB,
    header: { cwd: "C:/work/sub", createdAt: 99000, origin: "subagent" },
    events: [],
  };
  const live = liveRows.some((row) => row.id === OPEN) ? liveRows.slice() : liveRows.concat([open]);
  const extras = [cold, newest, older, busy, coldSub];
  const logs = new Map();
  for (const row of live.concat(extras)) logs.set(row.id, row);
  const liveMap = new Map(live.map((row) => [row.id, row]));
  const world = {
    mainId: live[0] ? live[0].id : "",
    trace: [],
    titleReads: [],
    answered: [],
    settled: [],
    loaded: new Set(),
    coldIds: new Set(extras.map((row) => row.id)),
    logs,
    liveMap,
  };
  const cacheRows = new Map([
    [COLD, { title: "Cold", sessionListMetadata: { blank: false, lastPromptAt: 5000 } }],
  ]);
  let selected = null;
  const pending = new Map([
    ["e1", {
      id: "e1",
      frame: {
        type: "waterfall",
        event: "user-questions/request",
        eventId: "e1",
        agentId: OPEN,
        request: { wait: { callId: "opencall", timed: true }, questions: [] },
      },
    }],
  ]);
  world.pending = pending;
  world.ctx = {
    sessions: {
      list() {
        return [...liveMap.values()].map(wrap);
      },
      get(id) {
        const row = liveMap.get(id);
        return row ? wrap(row) : undefined;
      },
    },
    sessionQuery: {
      async listSessions() {
        world.trace.push("listSessions");
        const records = [...logs.values()].map((row) => ({
          header: { ...row.header, id: row.id },
          live: liveMap.has(row.id),
          persisted: true,
        }));
        records.sort((a, b) => (b.header.createdAt || 0) - (a.header.createdAt || 0) || a.header.id.localeCompare(b.header.id));
        return records;
      },
      async readTitle(id) {
        world.titleReads.push(id);
        const row = logs.get(id);
        if (!row) {
          const err = new Error("session not found");
          err.code = "SESSION_QUERY_SESSION_NOT_FOUND";
          throw err;
        }
        const ev = [...row.events].reverse().find((item) => item.type === "session/title");
        return ev ? { title: ev.data.title } : undefined;
      },
    },
    sessionController: {
      async modelCatalog() {
        return {
          default: { provider: "deepseek-official", model: "deepseek-flash", reasoningEffort: "high" },
          groups: [
            {
              id: "deepseek-official",
              name: "DeepSeek",
              models: [
                {
                  id: "deepseek-flash",
                  name: "Flash",
                  reasoning: {
                    efforts: [{ id: "off" }, { id: "low" }, { id: "high" }, { id: "max" }],
                    defaultEffort: "high",
                  },
                },
                {
                  id: "deepseek-v4-pro",
                  name: "V4 Pro",
                  reasoning: { efforts: [{ id: "low" }, { id: "deep" }], defaultEffort: "low" },
                },
              ],
            },
          ],
        };
      },
      async selectModel(req) {
        world.trace.push("selectModel");
        selected = req;
        return { selected: req };
      },
      async prompt(req) {
        world.trace.push("prompt");
        world.lastContent = req && req.content;
        const images = (req && Array.isArray(req.content) ? req.content : []).filter((part) => part && part.type === "image");
        if (images.length && world.noImages) {
          // DSH's admission when the selected model has no image input
          const err = new Error('Model "x" does not support image input.');
          err.code = "session/attachment-invalid";
          throw err;
        }
        if (req && world.coldIds.has(req.sessionId) && !world.loaded.has(req.sessionId)) {
          const err = new Error("failed");
          err.code = "failed";
          throw err;
        }
        // the model is applied by selectModel before prompt, not on the prompt
        // itself; an effort alone must go with the model the session chose
        const own = req && req.sessionId === OWN_MODEL;
        const kept = selected && selected.sessionId === OWN_MODEL && selected.model === "deepseek-v4-pro" && selected.reasoningEffort === "deep";
        if (own && !kept) {
          const err = new Error("bad_request");
          err.code = "bad_request";
          throw err;
        }
        if (selected == null && process.env.TETHER_DSH_REQUIRE_MODEL === "1") {
          const err = new Error("bad_request");
          err.code = "bad_request";
          throw err;
        }
        selected = null;
        return { accepted: true };
      },
      async create() {
        return { sessionId: "session-33333333-3333-4333-8333-333333333333" };
      },
      cancel() {
        return { accepted: true };
      },
      async inspect(id) {
        world.trace.push("inspect");
        const row = logs.get(id);
        if (!row) {
          const err = new Error(`session "${id}" not found`);
          err.code = "SESSION_QUERY_SESSION_NOT_FOUND";
          throw err;
        }
        return { meta: { ...row.header, id: row.id }, events: row.events };
      },
      async resolveAgent(id) {
        world.trace.push("resolveAgent");
        const row = logs.get(id);
        if (!row || (row.header && row.header.origin === "subagent")) return { error: { code: "not_found" } };
        world.loaded.add(id);
        liveMap.set(id, row);
        return { agent: { id } };
      },
    },
    userQuestions: {
      answer(_agent, callId) {
        world.answered.push(callId);
        if (callId === "opencall" || callId === "stuck") return false;
        return true;
      },
    },
    on() {},
    get(name) {
      if (name === "typertGateway") {
        return {
          pendingRemoteEvents: pending,
          settleRemoteEvent(item, outcome) {
            world.settled.push(outcome);
            pending.delete(item.id);
          },
        };
      }
      if (name === "sessionProjectionCache") {
        return {
          cachedSnapshot(header) {
            const values = cacheRows.get(header && header.id);
            return values ? { asOfSeq: 1, values } : undefined;
          },
          cachedPredecessorTitle() {
            return undefined;
          },
        };
      }
      if (name === "sessionQuery") return world.ctx.sessionQuery;
      return undefined;
    },
    logger: { warn() {}, info() {}, error() {} },
  };
  return world;
}

async function runChecks(plugin, world) {
  const failures = [];
  const check = (name, cond) => {
    if (!cond) failures.push(name);
  };
  world.trace.length = 0;
  world.titleReads.length = 0;
  const page = await plugin.list({ limit: 1 });
  check("limit is one row", page.length === 1 && page[0] && page[0].id === NEWEST && page[0].title === "Newest");
  check("one page does not open other logs", world.titleReads.length === 1 && world.titleReads[0] === NEWEST && !world.trace.includes("inspect"));

  const all = await plugin.list({ limit: 20 });
  const ids = all.map((row) => row.id);
  check("cold listed", ids.includes(COLD) && ids.includes(NEWEST));
  check("subagent skipped", !ids.includes(COLD_SUB) && !ids.includes("session-22222222-2222-4222-8222-222222222222"));
  check("newest first", ids[0] === NEWEST);
  check("list does not inspect", !world.trace.includes("inspect"));

  world.trace.length = 0;
  const read = await plugin.read({ id: COLD, limit: 20 });
  check("cold read", read.bubbles.some((b) => b.text === "cold-hello") && read.title === "Cold");
  check("read does not resume", world.trace.includes("inspect") && !world.trace.includes("resolveAgent") && !world.trace.includes("prompt"));

  let missing = "";
  try { await plugin.read({ id: MISSING, limit: 5 }); } catch (err) { missing = err.code; }
  check("missing read", missing === "not_found");

  world.trace.length = 0;
  let sub = "";
  try { await plugin.read({ id: COLD_SUB, limit: 5 }); } catch (err) { sub = err.code; }
  check("subagent read", sub === "not_found" && !world.trace.includes("resolveAgent"));

  world.trace.length = 0;
  const sent = await plugin.send({ id: COLD, text: "reply with: ok", model: "deepseek-official/deepseek-flash", effort: "off" });
  const resumeAt = world.trace.indexOf("resolveAgent");
  const promptAt = world.trace.indexOf("prompt");
  check("cold send", sent && sent.accepted === true && world.trace.includes("inspect") && resumeAt >= 0 && promptAt > resumeAt);

  // pictures follow the text as DSH's image parts: canonical base64 and the media type
  const png = Buffer.from("89504e470d0a1a0a", "hex").toString("base64");
  const withPics = await plugin.send({ id: COLD, text: "look", model: "deepseek-official/deepseek-flash", effort: "off", images: [{ data: png, media_type: "image/png" }] });
  const parts = world.lastContent || [];
  check("send with a picture", withPics && withPics.accepted === true && parts.length === 2 && parts[0].type === "text" && parts[0].text === "look" &&
    parts[1].type === "image" && parts[1].data === png && parts[1].mediaType === "image/png" && Object.keys(parts[1]).length === 3);
  let badPic = "";
  try { await plugin.send({ id: COLD, text: "look", images: [{ data: png, media_type: "image/heic" }] }); } catch (err) { badPic = err.code; }
  check("a picture of another type", badPic === "bad_request");
  world.noImages = true;
  let refusedPic = "";
  try { await plugin.send({ id: COLD, text: "look", model: "deepseek-official/deepseek-flash", effort: "off", images: [{ data: png, media_type: "image/png" }] }); } catch (err) { refusedPic = err.code; }
  world.noImages = false;
  check("a model without pictures", refusedPic === "pictures_refused");

  world.trace.length = 0;
  let busy = "";
  try { await plugin.send({ id: COLD_BUSY, text: "go" }); } catch (err) { busy = err.code; }
  check("busy cold", busy === "busy" && world.trace.includes("inspect") && !world.trace.includes("resolveAgent") && !world.trace.includes("prompt"));

  world.trace.length = 0;
  let gone = "";
  try { await plugin.send({ id: MISSING, text: "go" }); } catch (err) { gone = err.code; }
  check("missing send", gone === "not_found" && !world.trace.includes("prompt") && !world.trace.includes("resolveAgent"));

  const open = await plugin.answer({ id: OPEN, tool_call_id: "opencall", text: "Red" });
  check("open answered", open && open.answered === true && world.settled.length === 1 && world.settled[0].value.answers[0].selected[0] === "Red" && !world.answered.includes("opencall"));
  world.pending.set("e2", {
    id: "e2",
    frame: { type: "waterfall", event: "user-questions/request", eventId: "e2", agentId: OPEN, request: { questions: [] } },
  });
  const bare = await plugin.answer({ id: OPEN, tool_call_id: "bare", text: "Blue" });
  check("open without call id", bare && bare.answered === true && world.settled.length === 2 && world.settled[1].value.answers[0].selected[0] === "Blue" && !world.answered.includes("bare"));

  const cont = await plugin.answer({ id: world.mainId, tool_call_id: "qcall", text: "Blue" });
  check("continued answered", cont && cont.answered === true && world.answered.includes("qcall"));

  const resolved = await plugin.answer({ id: world.mainId, tool_call_id: "nope", text: "Red" });
  check("gone resolved", resolved && resolved.resolved === true);

  let stuck = "";
  try { await plugin.answer({ id: OPEN, tool_call_id: "stuck", text: "Red" }); } catch (err) { stuck = err.code; }
  check("open without channel", stuck === "not_continued");

  // a request with no call id is only taken when it is this session's and
  // asks the same questions
  const before = world.settled.length;
  const foreign = [
    ["other session", { agentId: world.mainId, request: { questions: [{ id: "q1" }] } }],
    ["no session", { request: { questions: [{ id: "q1" }] } }],
    ["other question", { agentId: OPEN, request: { questions: [{ id: "q9" }] } }],
  ];
  for (const [name, frame] of foreign) {
    world.pending.clear();
    world.pending.set("e3", { id: "e3", frame: { type: "waterfall", event: "user-questions/request", eventId: "e3", ...frame } });
    let code = "";
    try { await plugin.answer({ id: OPEN, tool_call_id: "stuck", text: "Red" }); } catch (err) { code = err.code; }
    check(`not settled: ${name}`, code === "not_continued" && world.settled.length === before && world.pending.has("e3"));
  }
  world.pending.clear();
  world.pending.set("e4", { id: "e4", frame: { type: "waterfall", event: "user-questions/request", eventId: "e4", agentId: OPEN, request: { questions: [{ id: "q1" }] } } });
  world.pending.set("e5", { id: "e5", frame: { type: "waterfall", event: "user-questions/request", eventId: "e5", agentId: OPEN, request: { questions: [{ id: "q1" }] } } });
  let twin = "";
  try { await plugin.answer({ id: OPEN, tool_call_id: "stuck", text: "Red" }); } catch (err) { twin = err.code; }
  check("not settled: two alike", twin === "not_continued" && world.settled.length === before);
  world.pending.delete("e5");
  const same = await plugin.answer({ id: OPEN, tool_call_id: "stuck", text: "Red" });
  check("settled by question ids", same && same.answered === true && world.settled.length === before + 1 && !world.pending.has("e4"));

  // Stable DSH Desktop runs the host in the user's home, not in the profile.
  const name = Plugin.profileName;
  const inProfile = path.join(path.sep, "u", ".dsh", "profiles", "work");
  const inHome = path.join(path.sep, "Users", "someone");
  check("profile: env wins", name("desktop", { DSH_PROFILE: "beta" }, inProfile) === "beta");
  check("profile: profile directory", name("desktop", {}, inProfile) === "work");
  check("profile: home directory uses the installed name", name("main", {}, inHome) === "main");
  check("profile: home directory is not a profile", name("", {}, inHome) === "desktop");
  check("profile: bad installed name", name("../x", {}, inHome) === "desktop");
  check("profile: bad env falls through", name("main", { DSH_PROFILE: "a/b" }, inHome) === "main");
  await checkExecution(plugin, world, check, inHome);
  return failures;
}

async function checkExecution(plugin, world, check, cwd) {
  const request = { cwd, text: "test", execution: "workspace" };
  let sent = 0;
  let applied = "";
  let effective = "";
  const session = {};
  const agent = { session };
  world.ctx.sessionController.create = async () => ({ sessionId: "new" });
  world.ctx.sessionController.resolveAgent = async () => ({ agent });
  world.ctx.sessionController.prompt = async () => { sent++; };
  const refused = async () => {
    try { await plugin.op("new", request); } catch (err) { return err.code === "preset_refused"; }
    return false;
  };
  check("missing permission services", await refused() && !sent);
  world.ctx.approval = { setPolicy(target, policy) {
    check("new agent only", target === agent);
    applied = policy;
  } };
  world.ctx.permissionPresets = {
    names: ["workspace-write", "danger-full-access"],
    resolve: (name) => ({ sandbox: name, approval: "never" }),
    apply(target, name, set) {
      check("new session only", target === session);
      set(this.resolve(name).approval);
      effective = name;
    },
    current: () => effective,
  };
  check("redefined preset", await refused() && !sent && !applied);
  world.ctx.permissionPresets.resolve = (name) => ({ sandbox: name, approval: name === "workspace-write" ? "ask" : "never" });
  await plugin.op("new", request);
  check("workspace preset", sent === 1 && applied === "ask");
  request.execution = "full";
  await plugin.op("new", request);
  check("full preset", sent === 2 && applied === "never");
  world.ctx.permissionPresets.current = () => "custom";
  check("unconfirmed preset", await refused() && sent === 2);
}

function wrap(row) {
  return {
    id: row.id,
    header: row.header || {},
    snapshotEvents() {
      return row.events || [];
    },
  };
}
