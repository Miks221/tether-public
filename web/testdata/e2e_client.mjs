// Connects web/app/e2e.js, as a client, to the nodes a TestBrowserE2E*
// test serves: one connection per run of the spec, in order, and prints
// what each did. Arguments: tweetnacl, e2e.js, a JSON file with the spec:
// {device_seed, runs: [run]}. A run is {url, node_id, node_key, mode
// ("pairing", or session mode), pair_secret (hex, pairing mode),
// timeout_ms (the handshake's), sign_delay_ms (before each signature of
// the device), fail_write (the write, counted from 1 with C1, that fails),
// early_send (a text sent from connect's early callback, right after C2
// and before N2; its outcome is "early" in the result), settle_ms (how
// long to wait before counting the writes), steps}; a step
// is {send: text}, {send_bytes: n} (byte i is i mod 251), {receive: true}
// or {sleep_ms: n}, and a step that fails does not stop the ones after it.
import { readFileSync } from "node:fs";
import { createRequire } from "node:module";
import { pathToFileURL } from "node:url";

const require = createRequire(import.meta.url);
const [naclPath, e2ePath, specPath] = process.argv.slice(2);
globalThis.nacl = require(naclPath);
const e2e = await import(pathToFileURL(e2ePath).href);
const spec = JSON.parse(readFileSync(specPath, "utf8"));
const unhex = (s) => Uint8Array.from(s.match(/../g) ?? [], (b) => parseInt(b, 16));
const hex = (b) => Array.from(b, (x) => x.toString(16).padStart(2, "0")).join("");
const b64 = (b) => Buffer.from(b).toString("base64");
const enc = new TextEncoder();
const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
const failure = (err) => ({ ok: false, error: err.name, code: err.code ?? null });

function bytesOf(n) {
  const b = new Uint8Array(n);
  for (let i = 0; i < n; i += 1) b[i] = i % 251;
  return b;
}

function concat(...parts) {
  const out = new Uint8Array(parts.reduce((n, p) => n + p.length, 0));
  let at = 0;
  for (const p of parts) {
    out.set(p, at);
    at += p.length;
  }
  return out;
}

const device = nacl.sign.keyPair.fromSeed(unhex(spec.device_seed));
const deviceId = await e2e.deviceId(device.publicKey);
const results = [];
for (const run of spec.runs) {
  const conn = e2e.fromWebSocket(new WebSocket(run.url));
  const result = { connected: false, steps: [], pairing: null };
  let writes = 0;
  const counted = {
    read: () => conn.read(),
    write: (m) => {
      writes += 1;
      if (writes === run.fail_write) return Promise.reject(new Error("e2e_client: the write fails"));
      return conn.write(m);
    },
    close: (code, reason) => conn.close(code, reason),
  };
  const sign = async (m) => {
    if (run.sign_delay_ms) await sleep(run.sign_delay_ms);
    return nacl.sign.detached(m, device.secretKey);
  };
  // pairing is C2's pairing for h2 as D6 writes it, from the link secret
  const pairing = async (h2) => {
    const key = await crypto.subtle.importKey("raw", unhex(run.pair_secret), { name: "HMAC", hash: "SHA-256" }, false, ["sign"]);
    const proof = hex(new Uint8Array(await crypto.subtle.sign("HMAC", key, concat(enc.encode("tether-pair-v1\n"), h2, device.publicKey))));
    result.pairing = { h2: hex(h2), proof };
    return { pub: b64(device.publicKey), name: "phone", key_storage: "exportable", proof, sig: b64(await sign(e2e.clientSigningBytes(h2))) };
  };
  const early =
    run.early_send === undefined
      ? undefined
      : (s) => {
          result.early = { sent: false };
          s.send(enc.encode(run.early_send)).then(
            () => {
              result.early.sent = true;
            },
            (err) => {
              result.early = failure(err);
            },
          );
        };
  try {
    const s = await e2e.connect(counted, {
      mode: run.mode === "pairing" ? e2e.MODE_PAIRING : e2e.MODE_SESSION,
      nodeId: run.node_id,
      nodeKey: unhex(run.node_key),
      deviceId,
      sign,
      pairing,
      timeoutMs: run.timeout_ms,
      early,
    });
    result.connected = true;
    result.node_name = s.nodeName;
    for (const step of run.steps ?? []) {
      try {
        if (step.sleep_ms) {
          await sleep(step.sleep_ms);
          continue;
        }
        if (step.receive) {
          const p = await s.receive();
          result.steps.push({ ok: true, len: p.length, sha256: hex(await e2e.hash(p)) });
        } else {
          await s.send(step.send_bytes !== undefined ? bytesOf(step.send_bytes) : enc.encode(step.send));
          result.steps.push({ ok: true });
        }
      } catch (err) {
        result.steps.push(failure(err));
      }
    }
    s.close(1000, "done");
  } catch (err) {
    Object.assign(result, failure(err));
  }
  if (run.settle_ms) await sleep(run.settle_ms);
  result.writes = writes;
  results.push(result);
}
process.stdout.write(JSON.stringify(results));
