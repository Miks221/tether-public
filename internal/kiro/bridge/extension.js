// tether's bridge in Kiro. It tells the tether node on this computer where
// each Kiro window's agent server listens (kiro.agentRegistry.getAgentEndpoints)
// and starts or shows conversations when the node asks. It connects only to
// the loopback address in tether.json, and reports nothing before the node
// has proved that it holds the key in the key file tether.json names.
"use strict";
const vscode = require("vscode");
const crypto = require("crypto");
const fs = require("fs");
const path = require("path");

const PROTOCOL = 1;
const VERSION = require("./package.json").version;
const HEX64 = /^[0-9a-f]{64}$/;
const LOOPBACK = /^ws:\/\/(127\.0\.0\.1|\[::1\]):[0-9]{1,5}\/kiro-bridge$/;
const REPORT_MS = 5000;
const KEEPALIVE_MS = 60000;
const RETRY_MIN_MS = 2000;
const RETRY_MAX_MS = 60000;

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

function folders() {
  return (vscode.workspace.workspaceFolders || []).filter((f) => f.uri.scheme === "file").map((f) => f.uri.fsPath);
}

// localPath turns a URI path ("/c:/proj") into a Windows path; others pass.
function localPath(p) {
  if (process.platform !== "win32") return p;
  if (/^\/[A-Za-z]:[\\/]/.test(p)) p = p.slice(1);
  return p.replace(/\//g, "\\");
}

async function endpoints() {
  const eps = (await vscode.commands.executeCommand("kiro.agentRegistry.getAgentEndpoints")) || [];
  return eps
    .filter((e) => e && typeof e.port === "number" && typeof e.token === "string")
    .map((e) => ({
      port: e.port,
      token: e.token,
      window_id: typeof e.windowId === "number" ? e.windowId : 0,
      headless: e.headless === true,
      folders: (Array.isArray(e.folders) ? e.folders : []).map((f) => f && f.path).filter((p) => typeof p === "string").map(localPath),
    }));
}

const ops = new Map([
  ["sessions.create", async () => {
    const r = await vscode.commands.executeCommand("kiroAgent.sessions.create");
    return { session_id: r && typeof r.sessionId === "string" ? r.sessionId : "" };
  }],
  ["sessions.show", async (args) => {
    await vscode.commands.executeCommand("kiroAgent.sessions.switch", String(args && args.id));
    return {};
  }],
]);

function activate(context) {
  let cfg;
  try {
    cfg = readConfig();
  } catch {
    return;
  }
  let stopped = false;
  let current = null;
  let retry = null;
  let delay = RETRY_MIN_MS;
  context.subscriptions.push({
    dispose() {
      stopped = true;
      clearTimeout(retry);
      if (current) current.close();
    },
  });

  function schedule() {
    if (stopped) return;
    retry = setTimeout(connect, delay);
    delay = Math.min(delay * 2, RETRY_MAX_MS);
  }

  function connect() {
    let key;
    try {
      key = readKey(cfg.keyFile);
    } catch {
      schedule();
      return;
    }
    const ws = new WebSocket(cfg.url);
    current = ws;
    const nonce = crypto.randomBytes(32).toString("hex");
    let stage = "challenge";
    let challenge = "";
    let timer = null;
    let last = "";
    let lastAt = 0;
    const send = (m) => {
      if (ws.readyState === WebSocket.OPEN) ws.send(JSON.stringify(m));
    };
    async function report() {
      let data;
      try {
        data = await endpoints();
      } catch {
        return;
      }
      const msg = { op: "endpoints", data, folders: folders() };
      const s = JSON.stringify(msg);
      if (s === last && Date.now() - lastAt < KEEPALIVE_MS) return;
      last = s;
      lastAt = Date.now();
      send(msg);
    }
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
        const got = typeof m.proof === "string" && HEX64.test(m.proof) ? Buffer.from(m.proof, "hex") : Buffer.alloc(0);
        if (m.ok !== true || got.length !== want.length || !crypto.timingSafeEqual(got, want)) {
          ws.close();
          return;
        }
        stage = "ready";
        delay = RETRY_MIN_MS;
        send({ hello: { folders: folders(), version: VERSION } });
        report();
        timer = setInterval(report, REPORT_MS);
        return;
      }
      if (typeof m.id !== "string" || !ops.has(m.op)) return;
      try {
        send({ id: m.id, ok: true, result: await ops.get(m.op)(m.args) });
      } catch {
        send({ id: m.id, ok: false, error: "failed" });
      }
    };
    ws.onclose = () => {
      clearInterval(timer);
      if (current === ws) current = null;
      schedule();
    };
    ws.onerror = () => {};
  }

  connect();
}

module.exports = { activate, deactivate() {} };
