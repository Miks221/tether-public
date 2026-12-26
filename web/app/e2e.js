// End-to-end session through the relay (design D3), the client's side; the
// node's side is internal/e2e, and both are held to the same vectors
// (internal/e2e/testdata/vectors.json). X25519 and the Ed25519 check come
// from tweetnacl-js (globalThis.nacl); SHA-256, HKDF and AES-GCM from
// WebCrypto, which the relay's https:// origin has.
//
// connect() runs the handshake on a connection (fromWebSocket) and returns
// the session. C1 goes out; N1 must name the pinned node with its pinned
// key and carry its signature, or nothing else goes out. Then each binary
// message is one AES-256-GCM frame, numbered per direction by both ends;
// any message that is not the next frame ends the session unread.

import { b64 } from "./sign.js";

const enc = new TextEncoder();
const dec = new TextDecoder("utf-8", { fatal: true, ignoreBOM: true });

export const MODE_SESSION = 0x00;
export const MODE_PAIRING = 0x01;
export const DIR_CLIENT_TO_NODE = 0x01;
export const DIR_NODE_TO_CLIENT = 0x02;
export const TAG_SIZE = 16;
export const MAX_CLIENT_FRAME = 1 << 20; // plaintext of a client→node frame
export const MAX_NODE_FRAME = 16 << 20; // plaintext of a node→client frame
export const HANDSHAKE_TIMEOUT_MS = 10_000;

// Close codes, as internal/e2e has them.
export const CLOSE_NORMAL = 1000; // nobody's fault: frame numbers used up, the connection failed, or this end stopped
export const CLOSE_PROTOCOL = 4400; // a message out of the protocol, or a frame that is not the next one
export const CLOSE_AUTH = 4401; // N1 is not the pinned node's, or the node refused this device
export const CLOSE_TIMEOUT = 4408; // the handshake took longer than HANDSHAKE_TIMEOUT_MS
export const CLOSE_VERSION = 4409; // a handshake version the other end does not speak
export const CLOSE_TOO_BIG = 4413; // a frame over its direction's limit

const REASONS = {
  [CLOSE_NORMAL]: "e2e: session ended",
  [CLOSE_PROTOCOL]: "e2e: protocol violation",
  [CLOSE_AUTH]: "e2e: authentication failed",
  [CLOSE_TIMEOUT]: "e2e: handshake timed out",
  [CLOSE_VERSION]: "e2e: handshake version not supported",
  [CLOSE_TOO_BIG]: "e2e: frame too big",
};

const MAGIC = enc.encode("TE2E");
const VERSION = 0x01;
const MAX_HELLO = 4 << 10; // plaintext of N2
const MAX_FRAMES = 2 ** 32; // frames per direction
const PREFIX_NODE = enc.encode("tether-e2e-v1/node\n");
const PREFIX_CLIENT = enc.encode("tether-e2e-v1/client\n");
const AAD = enc.encode("tether-e2e-v1");
const KEYS_INFO = enc.encode("tether-e2e-v1 keys");
// the order L of the Ed25519 group, little-endian
const L = Uint8Array.from([
  0xed, 0xd3, 0xf5, 0x5c, 0x1a, 0x63, 0x12, 0x58, 0xd6, 0x9c, 0xf7, 0xa2, 0xde, 0xf9, 0xde, 0x14, 0, 0, 0, 0, 0, 0, 0,
  0, 0, 0, 0, 0, 0, 0, 0, 0x10,
]);
const BASE32 = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567";

// E2EError ends a handshake or a session; code is the close code it ends
// with.
export class E2EError extends Error {
  constructor(code, message) {
    super(message);
    this.name = "E2EError";
    this.code = code;
  }
}

// NodeKeyError: N1 is not the pinned node's (another id or key, or a
// signature that does not verify). Nothing went out after C1; the node has
// to be paired again.
export class NodeKeyError extends E2EError {
  constructor() {
    super(CLOSE_AUTH, "e2e: the node's key is not the one pinned for it");
    this.name = "NodeKeyError";
  }
}

// RefusedError: the node did not accept this device.
export class RefusedError extends E2EError {
  constructor() {
    super(CLOSE_AUTH, "e2e: the node refused this device");
    this.name = "RefusedError";
  }
}

// ClosedError: the connection closed, with the other end's code and reason.
export class ClosedError extends Error {
  constructor(code, reason) {
    super(`e2e: connection closed (${code})`);
    this.name = "ClosedError";
    this.code = code;
    this.reason = reason;
  }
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

function equal(a, b) {
  if (a.length !== b.length) return false;
  let diff = 0;
  for (let i = 0; i < a.length; i += 1) diff |= a[i] ^ b[i];
  return diff === 0;
}

const random = (n) => crypto.getRandomValues(new Uint8Array(n));

export async function hash(...parts) {
  return new Uint8Array(await crypto.subtle.digest("SHA-256", concat(...parts)));
}

function base32(bytes) {
  let out = "";
  let bits = 0;
  let value = 0;
  for (const b of bytes) {
    value = ((value << 8) | b) & 0xffff;
    bits += 8;
    while (bits >= 5) {
      bits -= 5;
      out += BASE32[(value >>> bits) & 31];
    }
  }
  if (bits > 0) out += BASE32[(value << (5 - bits)) & 31];
  return out;
}

// deviceId is the id of an Ed25519 key, as internal/identity derives it:
// "dev_" + base32(sha256(key)[:15]).
export async function deviceId(pub) {
  return "dev_" + base32((await hash(pub)).subarray(0, 15));
}

export function x25519Public(secret) {
  return globalThis.nacl.scalarMult.base(secret);
}

// sharedSecret is X25519 of secret and the node's ephemeral key; a key of
// low order makes it all zero, which is refused (tweetnacl does not).
export function sharedSecret(secret, peer) {
  const ss = globalThis.nacl.scalarMult(secret, peer);
  let any = 0;
  for (const b of ss) any |= b;
  if (any === 0) throw new E2EError(CLOSE_PROTOCOL, "e2e: an ephemeral key of low order");
  return ss;
}

export function buildC1(mode, eph, rnd) {
  return concat(MAGIC, Uint8Array.of(VERSION, mode), eph, rnd);
}

// parseN1 splits N1: len(node id) | node id | node key (32) | node
// ephemeral key (32) | signature (64).
export function parseN1(b) {
  const n = b.length > 0 ? b[0] : 0;
  if (n === 0 || b.length !== 1 + n + 128) throw new E2EError(CLOSE_PROTOCOL, "e2e: N1 is malformed");
  let nodeId;
  try {
    nodeId = dec.decode(b.subarray(1, 1 + n));
  } catch {
    throw new E2EError(CLOSE_PROTOCOL, "e2e: N1's node id is not UTF-8");
  }
  const at = 1 + n;
  return { nodeId, nodeKey: b.slice(at, at + 32), eph: b.slice(at + 32, at + 64), sig: b.slice(at + 64), unsigned: b.slice(0, at + 64) };
}

export const nodeSigningBytes = (h1) => concat(PREFIX_NODE, h1);
export const clientSigningBytes = (h2) => concat(PREFIX_CLIENT, h2);

// canonicalS reports whether a signature's S is below L, as crypto/ed25519
// requires and tweetnacl does not check.
function canonicalS(sig) {
  for (let i = 31; i >= 0; i -= 1) {
    if (sig[32 + i] !== L[i]) return sig[32 + i] < L[i];
  }
  return false;
}

// checkN1 checks N1 against the pinned node and returns h1: its id is the
// id of its key, both are the pinned ones, and its signature over h1
// verifies with S < L.
export async function checkN1(c1, n1, { nodeId, nodeKey }) {
  const h1 = await hash(c1, n1.unsigned);
  const ok =
    n1.nodeId === (await deviceId(n1.nodeKey)) &&
    n1.nodeId === nodeId &&
    equal(n1.nodeKey, nodeKey) &&
    canonicalS(n1.sig) &&
    globalThis.nacl.sign.detached.verify(nodeSigningBytes(h1), n1.sig, n1.nodeKey);
  if (!ok) throw new NodeKeyError();
  return h1;
}

// deriveKeys is HKDF-SHA256(ss, salt h2, info "tether-e2e-v1 keys"): 64
// bytes, the client→node key and the node→client key.
export async function deriveKeys(ss, h2) {
  const ikm = await crypto.subtle.importKey("raw", ss, "HKDF", false, ["deriveBits"]);
  return new Uint8Array(await crypto.subtle.deriveBits({ name: "HKDF", hash: "SHA-256", salt: h2, info: KEYS_INFO }, ikm, 512));
}

export async function sessionKeys(okm) {
  const key = (raw) => crypto.subtle.importKey("raw", raw, "AES-GCM", false, ["encrypt", "decrypt"]);
  return { clientToNode: await key(okm.subarray(0, 32)), nodeToClient: await key(okm.subarray(32, 64)) };
}

// frameParams: the nonce is four zero bytes and BE64(n), n below 2^32; the
// additional data "tether-e2e-v1" and the direction byte.
function frameParams(dir, n) {
  const iv = new Uint8Array(12);
  const view = new DataView(iv.buffer);
  view.setUint32(4, 0);
  view.setUint32(8, n);
  return { name: "AES-GCM", iv, additionalData: concat(AAD, Uint8Array.of(dir)), tagLength: 128 };
}

// seal makes plaintext frame n of direction dir. There is no frame 2^32 or
// later (its nonce would be frame 0's again), nor one that is not a whole
// number.
export async function seal(key, dir, n, plaintext) {
  if (!Number.isInteger(n) || n < 0) throw new RangeError(`e2e: no frame number ${n}`);
  if (n >= MAX_FRAMES) throw new E2EError(CLOSE_NORMAL, "e2e: the direction used up its frame numbers");
  return new Uint8Array(await crypto.subtle.encrypt(frameParams(dir, n), key, plaintext));
}

// open returns the plaintext of frame as frame n of direction dir, whose
// plaintext limit is max; anything else throws E2EError with the close
// code.
export async function open(key, dir, n, frame, max) {
  if (frame.length < TAG_SIZE) throw new E2EError(CLOSE_PROTOCOL, "e2e: a frame shorter than its tag");
  if (frame.length - TAG_SIZE > max) throw new E2EError(CLOSE_TOO_BIG, "e2e: a frame over its direction's limit");
  if (n >= MAX_FRAMES) throw new E2EError(CLOSE_PROTOCOL, "e2e: a frame past the last frame number");
  try {
    return new Uint8Array(await crypto.subtle.decrypt(frameParams(dir, n), key, frame));
  } catch {
    throw new E2EError(CLOSE_PROTOCOL, `e2e: frame ${n} does not decrypt`);
  }
}

// sessionC2 is a session-mode C2: the device and its signature over
// "tether-e2e-v1/client\n" ‖ h2, made by sign (bytes → signature).
export async function sessionC2(id, sign, h2) {
  return enc.encode(JSON.stringify({ device: id, sig: b64(await sign(clientSigningBytes(h2))) }));
}

function parseN2(bytes) {
  let w = null;
  try {
    w = JSON.parse(dec.decode(bytes));
  } catch {
    w = null;
  }
  if (bytes.length > MAX_HELLO || w === null || typeof w !== "object" || typeof w.ok !== "boolean" || (w.ok && (typeof w.node !== "string" || w.node === ""))) {
    throw new E2EError(CLOSE_PROTOCOL, "e2e: N2 is not a node's answer");
  }
  return { ok: w.ok, node: w.node, name: typeof w.name === "string" ? w.name : "" };
}

async function readBinary(conn) {
  const m = await conn.read();
  if (!m.binary) throw new E2EError(CLOSE_PROTOCOL, "e2e: a text message");
  return m.data;
}

// Session is a session after its handshake: send and receive carry the
// plaintext of its frames.
export class Session {
  #conn;
  #keys;
  #name;
  #sent = 1; // C2 and N2 were frame 0 of their directions
  #received = 1;
  #sending = Promise.resolve();
  #closed = false;
  #ended = null; // the ClosedError the connection ended with, once seen

  constructor(conn, keys, name) {
    this.#conn = conn;
    this.#keys = keys;
    this.#name = name;
  }

  // nodeName is the name the node gave itself in N2 ("" before N2).
  get nodeName() {
    return this.#name;
  }

  // named records the name N2 gave (the handshake's).
  named(name) {
    this.#name = name;
  }

  // send sends bytes as the next frame; frames go out in the order of the
  // calls. One over MAX_CLIENT_FRAME is refused and the session goes on;
  // once the direction has used up its frame numbers (seal refuses the
  // next one), or a write fails, the session closes. After the connection
  // ended, send fails with its ClosedError.
  send(bytes) {
    const sent = this.#sending.then(() => this.#sendNow(bytes));
    this.#sending = sent.catch(() => {});
    return sent;
  }

  #check() {
    if (this.#ended) throw this.#ended;
    if (this.#closed) throw new E2EError(CLOSE_NORMAL, "e2e: session closed");
  }

  // #lost marks the session closed by the connection's end.
  #lost(err) {
    if (err instanceof ClosedError && !this.#closed) this.#ended = err;
    this.close(CLOSE_NORMAL);
  }

  async #sendNow(bytes) {
    this.#check();
    if (bytes.length > MAX_CLIENT_FRAME) throw new E2EError(CLOSE_TOO_BIG, "e2e: a frame over its direction's limit");
    const n = this.#sent;
    this.#sent += 1;
    try {
      await this.#conn.write(await seal(this.#keys.clientToNode, DIR_CLIENT_TO_NODE, n, bytes));
    } catch (err) {
      this.#lost(err);
      throw err;
    }
  }

  // receive returns the plaintext of the next frame; one call at a time. A
  // message that is not that frame closes the session and is not returned;
  // so does the end of the connection, with its ClosedError.
  async receive() {
    this.#check();
    let m;
    try {
      m = await this.#conn.read();
    } catch (err) {
      this.#lost(err);
      throw err;
    }
    try {
      if (!m.binary) throw new E2EError(CLOSE_PROTOCOL, "e2e: a text message");
      const p = await open(this.#keys.nodeToClient, DIR_NODE_TO_CLIENT, this.#received, m.data, MAX_NODE_FRAME);
      this.#received += 1;
      return p;
    } catch (err) {
      this.close(err.code);
      throw err;
    }
  }

  close(code = CLOSE_NORMAL, reason = REASONS[code] ?? REASONS[CLOSE_NORMAL]) {
    if (this.#closed) return;
    this.#closed = true;
    this.#conn.close(code, reason);
  }
}

async function handshake(conn, opts, live) {
  const { mode, nodeId, nodeKey } = opts;
  const secret = random(32);
  const c1 = buildC1(mode, x25519Public(secret), random(16));
  await conn.write(c1);
  const n1 = parseN1(await readBinary(conn));
  const h1 = await checkN1(c1, n1, { nodeId, nodeKey });
  const ss = sharedSecret(secret, n1.eph);
  const h2 = await hash(h1, n1.sig);
  const keys = await sessionKeys(await deriveKeys(ss, h2));
  const c2 = mode === MODE_PAIRING ? enc.encode(JSON.stringify({ pair: await opts.pairing(h2) })) : await sessionC2(opts.deviceId, opts.sign, h2);
  if (!live()) throw new E2EError(CLOSE_TIMEOUT, "e2e: the handshake timed out");
  await conn.write(await seal(keys.clientToNode, DIR_CLIENT_TO_NODE, 0, c2));
  const session = new Session(conn, keys, "");
  // C2 is out: the caller may send already (the node reads frames in
  // order, after C2); should N2 refuse, the connection closes and those
  // frames end with it. Not on a handshake that timed out meanwhile.
  if (opts.early && live()) opts.early(session);
  const welcome = parseN2(await open(keys.nodeToClient, DIR_NODE_TO_CLIENT, 0, await readBinary(conn), MAX_NODE_FRAME));
  if (!welcome.ok) throw new RefusedError();
  if (welcome.node !== nodeId) throw new E2EError(CLOSE_PROTOCOL, "e2e: N2 names another node");
  session.named(welcome.name);
  return session;
}

// connect runs the client's side of a handshake on conn ({read, write,
// close}, see fromWebSocket) and returns the Session. opts: mode
// (MODE_SESSION or MODE_PAIRING), nodeId and nodeKey (Uint8Array) as pinned
// when the device paired, or as the pairing link names them; in session
// mode deviceId and sign(bytes) with the device's key, in pairing mode
// pairing(h2), which returns C2's pairing (D6); timeoutMs bounds the
// handshake from this call to N2 (HANDSHAKE_TIMEOUT_MS unless given);
// early(session), if given, is called once C2 is written and before N2 is
// read, with the Session, so that the first frames need not wait for N2
// (it must not call receive, and must not throw). An N1 that is not the
// pinned node's closes with CLOSE_AUTH and throws NodeKeyError before C2;
// any failure closes conn with its code.
export async function connect(conn, opts) {
  const o = { mode: MODE_SESSION, ...opts };
  let timer;
  let over = false;
  const timeout = new Promise((_, reject) => {
    timer = setTimeout(() => {
      over = true;
      reject(new E2EError(CLOSE_TIMEOUT, "e2e: the handshake timed out"));
    }, o.timeoutMs ?? HANDSHAKE_TIMEOUT_MS);
  });
  try {
    return await Promise.race([handshake(conn, o, () => !over), timeout]);
  } catch (err) {
    const code = err instanceof E2EError ? err.code : CLOSE_NORMAL;
    conn.close(code, REASONS[code] ?? REASONS[CLOSE_NORMAL]);
    throw err;
  } finally {
    clearTimeout(timer);
  }
}

// fromWebSocket makes a WebSocket the connection connect() runs on: its
// binary messages as Uint8Array, its end as ClosedError (reads after the
// queued messages and writes both fail with it). Make it right after
// creating the socket; writes wait until the socket is open. received()
// counts the messages that came in, for telling a relay that never
// answered from a node that did.
export function fromWebSocket(ws) {
  ws.binaryType = "arraybuffer";
  const queue = [];
  const waiting = [];
  let ended = null;
  let received = 0;
  const opened = new Promise((resolve, reject) => {
    ws.addEventListener("open", () => resolve(), { once: true });
    ws.addEventListener("close", (ev) => reject(new ClosedError(ev.code, ev.reason)), { once: true });
  });
  opened.catch(() => {});
  ws.addEventListener("message", (ev) => {
    received += 1;
    const m = typeof ev.data === "string" ? { binary: false, data: ev.data } : { binary: true, data: new Uint8Array(ev.data) };
    if (waiting.length > 0) waiting.shift().resolve(m);
    else queue.push(m);
  });
  ws.addEventListener("close", (ev) => {
    ended = new ClosedError(ev.code, ev.reason);
    for (const w of waiting.splice(0)) w.reject(ended);
  });
  return {
    read() {
      if (queue.length > 0) return Promise.resolve(queue.shift());
      if (ended) return Promise.reject(ended);
      return new Promise((resolve, reject) => waiting.push({ resolve, reject }));
    },
    async write(bytes) {
      await opened;
      if (ended) throw ended;
      ws.send(bytes);
    },
    received: () => received,
    close(code, reason) {
      try {
        ws.close(code, reason);
      } catch {
        // already closing
      }
    },
  };
}
