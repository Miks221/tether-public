"use strict";
const crypto = require("node:crypto");
const KEY = Buffer.from("__KEY__", "hex");
const URL = __URL__;
const PROTOCOL = __PROTOCOL__;
const ROLE = "engine";
const clientPrefix = "tether-molten-login/client";
const nodePrefix = "tether-molten-login/node";

let engine = null;
let socket = null;
let generation = 0;
let armed = false;
let armedGen = 0;
let captured = null;
let beginWait = null;
let delay = 500;
let stopped = false;

function macHex(prefix, protocol, role, challenge, nonce) {
  let s = prefix + "\n" + String(protocol) + "\n" + role + "\n" + challenge + "\n";
  if (nonce !== null) s += nonce + "\n";
  return crypto.createHmac("sha256", KEY).update(s).digest("hex");
}

function blocked() {
  if (!engine) return "refused: no-engine";
  if (engine.cursorLendsNoSession === true) return "refused: no-session";
  const src = engine.localAgentTokenSource;
  if (src && src.kind === "spacex") return "refused: xai";
  const mode = engine.spaceXMode;
  if (mode && mode.kind && mode.kind !== "off") return "refused: xai";
  return "";
}

function clearWait(error) {
  if (!beginWait) return;
  clearTimeout(beginWait.timer);
  const w = beginWait;
  beginWait = null;
  w.send({op: "begin", ok: false, error: error});
}

function attach(inst) {
  generation += 1;
  armed = false;
  captured = null;
  clearWait("refused: replaced");
  if (socket) {
    const old = socket;
    socket = null;
    try { old.close(); } catch (e) {}
  }
  engine = inst;
  stopped = false;
  connect();
  return null;
}

function opening(mode, url) {
  if (!armed || armedGen !== generation || !engine) return false;
  captured = {gen: generation, url: String(url), pending: engine.pendingLogin};
  armed = false;
  if (beginWait && beginWait.gen === generation) {
    clearTimeout(beginWait.timer);
    const w = beginWait;
    beginWait = null;
    w.send({op: "begin", ok: true, url: captured.url});
  }
  return true;
}

function onBegin(send) {
  const why = blocked();
  if (why) {
    send({op: "begin", ok: false, error: why});
    return;
  }
  clearWait("refused: replaced");
  generation += 1;
  const gen = generation;
  armed = false;
  captured = null;
  engine.pendingLogin = null;
  armed = true;
  armedGen = gen;
  try {
    engine.signIn("login");
  } catch (e) {
    armed = false;
    send({op: "begin", ok: false, error: "refused: sign-in"});
    return;
  }
  if (captured && captured.gen === gen) {
    send({op: "begin", ok: true, url: captured.url});
    return;
  }
  beginWait = {
    gen: gen,
    send: send,
    timer: setTimeout(function () {
      if (beginWait && beginWait.gen === gen) clearWait("refused: no-link");
    }, 5000),
  };
}

function onState(send) {
  const pending = !!(captured && engine && engine.pendingLogin === captured.pending);
  send({op: "state", pending: pending});
}

function onCancel(send) {
  armed = false;
  captured = null;
  generation += 1;
  clearWait("refused: replaced");
  send({op: "cancel", ok: true});
}

function textOf(data) {
  if (typeof data === "string") return data;
  if (typeof Buffer !== "undefined" && Buffer.isBuffer(data)) return data.toString("utf8");
  if (data instanceof ArrayBuffer) return Buffer.from(data).toString("utf8");
  if (ArrayBuffer.isView(data)) return Buffer.from(data.buffer, data.byteOffset, data.byteLength).toString("utf8");
  if (data && typeof data.text === "function") return data.text();
  return String(data);
}

function reply(ws, id, body) {
  if (id !== undefined && id !== null) body.id = id;
  try { ws.send(JSON.stringify(body)); } catch (e) {}
}

function connect() {
  if (stopped) return;
  const WS = globalThis.WebSocket;
  if (typeof WS !== "function") return;
  let ws;
  try { ws = new WS(URL); } catch (e) { schedule(); return; }
  socket = ws;
  let stage = "challenge";
  let challenge = "";
  let nonce = "";
  ws.addEventListener("message", async function (ev) {
    if (socket !== ws) return;
    let text;
    try { text = await textOf(ev.data); } catch (e) { try { ws.close(); } catch (err) {} return; }
    if (typeof text !== "string" || text.length > 65536) { try { ws.close(); } catch (e) {} return; }
    let msg;
    try { msg = JSON.parse(text); } catch (e) { try { ws.close(); } catch (err) {} return; }
    if (stage === "challenge") {
      if (!msg.challenge || msg.op) { try { ws.close(); } catch (e) {} return; }
      challenge = String(msg.challenge);
      nonce = crypto.randomBytes(32).toString("hex");
      ws.send(JSON.stringify({
        hmac: macHex(clientPrefix, PROTOCOL, ROLE, challenge, null),
        nonce: nonce,
        protocol: PROTOCOL,
        role: ROLE,
      }));
      stage = "proof";
      return;
    }
    if (stage === "proof") {
      if (!msg.ok || !msg.proof || msg.op) { try { ws.close(); } catch (e) {} return; }
      const want = macHex(nodePrefix, PROTOCOL, ROLE, challenge, nonce);
      const a = Buffer.from(String(msg.proof), "hex");
      const b = Buffer.from(want, "hex");
      if (a.length !== b.length || !crypto.timingSafeEqual(a, b)) { try { ws.close(); } catch (e) {} return; }
      ws.send(JSON.stringify({ok: true}));
      stage = "ready";
      delay = 500;
      return;
    }
    if (msg.op !== "begin" && msg.op !== "state" && msg.op !== "cancel") { try { ws.close(); } catch (e) {} return; }
    const send = function (body) { if (socket === ws) reply(ws, msg.id, body); };
    if (msg.op === "begin") onBegin(send);
    else if (msg.op === "state") onState(send);
    else onCancel(send);
  });
  ws.addEventListener("close", function () {
    if (socket !== ws) return;
    socket = null;
    schedule();
  });
  ws.addEventListener("error", function () {});
}

function schedule() {
  if (stopped) return;
  const wait = delay;
  delay = Math.min(delay * 2, 30000);
  setTimeout(function () { if (!stopped) connect(); }, wait);
}

module.exports = { attach: attach, opening: opening };
