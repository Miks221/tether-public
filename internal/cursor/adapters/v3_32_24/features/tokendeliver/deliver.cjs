"use strict";
const crypto = require("node:crypto");
const KEY = Buffer.from("__KEY__", "hex");
const URL = __URL__;
const PROTOCOL = __PROTOCOL__;
const REFUSE_DEVICE = __REFUSE_DEVICE__;
const REFUSE_ENCRYPTED = __REFUSE_ENCRYPTED__;
const ROLE = "host";
const clientPrefix = "tether-molten-login/client";
const nodePrefix = "tether-molten-login/node";

let saved = null;
let socket = null;
let started = false;
let delay = 500;
let stopped = false;

function macHex(prefix, protocol, role, challenge, nonce) {
  let s = prefix + "\n" + String(protocol) + "\n" + role + "\n" + challenge + "\n";
  if (nonce !== null) s += nonce + "\n";
  return crypto.createHmac("sha256", KEY).update(s).digest("hex");
}

function attach(store) {
  if (typeof store === "function") saved = store;
  boot();
  return null;
}

function boot() {
  if (started) return;
  started = true;
  connect();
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

function refusedToken(access, refresh) {
  if (typeof access !== "string" || typeof refresh !== "string" || access.length === 0 || refresh.length === 0) return true;
  if (REFUSE_DEVICE !== "" && refresh.startsWith(REFUSE_DEVICE)) return true;
  if (REFUSE_ENCRYPTED !== "" && (access.startsWith(REFUSE_ENCRYPTED) || refresh.startsWith(REFUSE_ENCRYPTED))) return true;
  return false;
}

function refusal(e) {
  return e && e.message === "no-store" ? "refused: no-store" : "refused: store";
}

function sessionBody(access, refresh, email, signUpType) {
  const body = {accessToken: access, refreshToken: refresh};
  if (typeof email === "string") {
    body.account = {
      email: email,
      signUpType: typeof signUpType === "string" && signUpType.length > 0 ? signUpType : "unknown",
    };
  }
  return body;
}

function onDeliver(msg, send) {
  const p = msg && msg.payload;
  const access = p && p.access;
  const refresh = p && p.refresh;
  if (refusedToken(access, refresh)) {
    send({op: "session.deliver", ok: false, error: "refused: token"});
    return;
  }
  if (typeof saved !== "function") {
    send({op: "session.deliver", ok: false, error: "refused: no-store"});
    return;
  }
  let out;
  try {
    out = saved(sessionBody(access, refresh, p && p.email, p && p.signUpType));
  } catch (e) {
    send({op: "session.deliver", ok: false, error: refusal(e)});
    return;
  }
  if (out && typeof out.then === "function") {
    out.then(function () { send({op: "session.deliver", ok: true}); }, function (e) { send({op: "session.deliver", ok: false, error: refusal(e)}); });
    return;
  }
  send({op: "session.deliver", ok: true});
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
    if (msg.op !== "session.deliver") { try { ws.close(); } catch (e) {} return; }
    const send = function (body) { if (socket === ws) reply(ws, msg.id, body); };
    onDeliver(msg, send);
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

boot();
module.exports = { attach: attach };
