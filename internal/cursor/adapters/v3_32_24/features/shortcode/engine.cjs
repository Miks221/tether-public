// tether molten-shortcode: a model shortcode at the start of a composer
// message picks the model for that turn and for later sends in the same
// session. engine.cjs calls wrap(edge, definition) from its rpc edge helper.
// Any failure hands the original arguments to the original handler.
"use strict";

const core = __CORE__;
core.useFamilies(__FAMILIES__);

__SHARED__

const MEMORY = 200;
// A send whose first word looks like a code waits at most this long for the
// model catalog, then goes out as written.
const CATALOG_WAIT_MS = 1500;

// session id -> {choice, base}: choice is the shortcode's model, base the
// model the window sent with that message. A later send whose model equals
// base gets choice; any other model means the picker changed and the entry
// is dropped.
const picks = new Map();
// session id -> the model the window last sent, the base for a steer.
const seen = new Map();
let readCatalog = null;

function remember(map, key, value) {
  map.delete(key);
  map.set(key, value);
  while (map.size > MEMORY) map.delete(map.keys().next().value);
}

async function catalog() {
  if (!readCatalog) return null;
  let timer = null;
  const late = new Promise((resolve) => {
    timer = setTimeout(() => resolve(null), CATALOG_WAIT_MS);
  });
  let got;
  try {
    got = await Promise.race([Promise.resolve().then(readCatalog), late]);
  } finally {
    clearTimeout(timer);
  }
  if (Array.isArray(got)) return got;
  if (got && typeof got === "object") {
    if (got.picker && Array.isArray(got.picker.models)) return got.picker.models;
    if (Array.isArray(got.picker)) return got.picker;
    if (Array.isArray(got.models)) return got.models;
  }
  return null;
}

// pick resolves the shortcode in input. It returns {text, richText?, model}
// or null when the message goes out as written.
async function pick(input) {
  if (!hasCode(input.text)) return null;
  const models = await catalog();
  if (!models) return null;
  const got = choose(input, models);
  if (!got) return null;
  const out = { text: got.text, model: { id: got.id, params: got.params, maxMode: false } };
  if (got.richText !== undefined) out.richText = got.richText;
  return out;
}

function norm(m) {
  if (!m || typeof m !== "object") return JSON.stringify(m === undefined ? null : m);
  const ps = Array.isArray(m.params) ? m.params.map((p) => [String(p && p.id), String(p && p.value)]) : [];
  ps.sort((a, b) => (a[0] < b[0] ? -1 : a[0] > b[0] ? 1 : 0));
  return JSON.stringify([String(m.id), ps, m.maxMode === true]);
}

function sessionOf(input) {
  return typeof input.sessionId === "string" && input.sessionId !== "" ? input.sessionId : null;
}

// cloud sessions (bc-…) are left alone.
function isCloud(input) {
  return typeof input.sessionId === "string" && input.sessionId.startsWith("bc-");
}

// planSend returns the arguments for the original run and what to do with
// its result.
async function planSend(input) {
  if (!input || typeof input !== "object" || typeof input.text !== "string" || isCloud(input)) return null;
  const sid = sessionOf(input);
  const base = input.model;
  if (sid !== null) remember(seen, sid, base);
  const got = await pick(input);
  if (got) {
    const next = { ...input, text: got.text, model: got.model };
    if (got.richText !== undefined) next.richText = got.richText;
    const entry = { choice: got.model, base };
    if (sid !== null) {
      remember(picks, sid, entry);
      return { input: next };
    }
    return {
      input: next,
      after: (res) => {
        if (typeof res === "string" && res !== "") {
          remember(picks, res, entry);
          remember(seen, res, base);
        }
      },
    };
  }
  if (sid === null || !picks.has(sid)) return null;
  const entry = picks.get(sid);
  if (norm(base) === norm(entry.base)) return { input: { ...input, model: entry.choice } };
  picks.delete(sid);
  return null;
}

async function planSteer(input) {
  if (!input || typeof input !== "object" || typeof input.text !== "string" || isCloud(input)) return null;
  const got = await pick(input);
  if (!got) return null;
  const next = { ...input, text: got.text };
  if (got.richText !== undefined) next.richText = got.richText;
  const sid = sessionOf(input);
  if (sid !== null && seen.has(sid)) remember(picks, sid, { choice: got.model, base: seen.get(sid) });
  return { input: next };
}

function guard(run, plan) {
  return async (...args) => {
    let call = args;
    let after = null;
    try {
      const p = await plan(args[0]);
      if (p) {
        call = [p.input, ...args.slice(1)];
        after = p.after || null;
      }
    } catch {
      call = args;
      after = null;
    }
    const res = await run(...call);
    if (after) {
      try {
        after(res);
      } catch {}
    }
    return res;
  };
}

function wrapped(handler, plan) {
  if (!handler || typeof handler.run !== "function") return handler;
  return { ...handler, run: guard(handler.run, plan) };
}

function wrap(r, e) {
  try {
    if (!r || !e || typeof e !== "object" || !e.handlers || typeof e.handlers !== "object") return e;
    const h = e.handlers;
    if (r.edge === "interactions") {
      if (h.models && typeof h.models.run === "function") {
        const run = h.models.run;
        readCatalog = () => run();
      }
      const handlers = { ...h };
      if (h.send) handlers.send = wrapped(h.send, planSend);
      if (h.enqueue) handlers.enqueue = wrapped(h.enqueue, planSend);
      return { ...e, handlers };
    }
    if (r.edge === "queue") {
      const handlers = { ...h };
      if (h.steer) handlers.steer = wrapped(h.steer, planSteer);
      return { ...e, handlers };
    }
    return e;
  } catch {
    return e;
  }
}

module.exports = { wrap, core };
