// The relay's side of the page (design D6, D9): pairing links, the node's
// fingerprint, the pairing proof, the relay's client endpoint, and what a
// failed connection through the relay means to the person holding the
// phone.
//
// A pairing link is https://<relay host>/#pair=<base64url(JSON{"n": node
// id, "k": node key base64, "s": secret base64url (16 bytes), "e": expiry
// unix seconds, "nm": display name})>, as internal/identity/pairlink.go
// makes it.

import { sha256, hex, unb64 } from "./sign.js";
import { ClosedError, E2EError, NodeKeyError, RefusedError, CLOSE_TIMEOUT, CLOSE_VERSION } from "./e2e.js";

const enc = new TextEncoder();
const BASE32 = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567";
const MAX_NAME = 64;

// Close codes of the relay (internal/relay).
export const CLOSE_AUTH = 4401; // a pairing session outside the node's pairing window
export const CLOSE_OFFLINE = 4404; // "node-offline": not in the roster or not connected
export const CLOSE_TOO_MANY = 4429;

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

function unb64url(s) {
  if (!/^[A-Za-z0-9_-]*$/.test(s)) throw new Error("not base64url");
  const std = s.replace(/-/g, "+").replace(/_/g, "/");
  return unb64(std + "=".repeat((4 - (std.length % 4)) % 4));
}

// nodeIdOf is the id of a key, as internal/identity derives it: "dev_" +
// base32(sha256(key)[:15]).
export function nodeIdOf(key) {
  return "dev_" + base32(sha256(key).subarray(0, 15));
}

// fingerprint is a key's fingerprint for people to compare
// (identity.Fingerprint): the first 16 characters of base32(sha256(key)),
// in groups of four.
export function fingerprint(key) {
  const s = base32(sha256(key)).slice(0, 16);
  return [s.slice(0, 4), s.slice(4, 8), s.slice(8, 12), s.slice(12, 16)].join("-");
}

// printable is unicode.IsPrint for every character: letters, marks,
// numbers, punctuation, symbols and the ASCII space.
function printable(s) {
  return typeof s === "string" && [...s].length <= MAX_NAME && /^[\p{L}\p{M}\p{N}\p{P}\p{S} ]+$/u.test(s);
}

// linkShaped reports whether a whole link is an https link to a relay's
// page, as identity.ParsePairLink takes it: no port, user, path or query.
function linkShaped(s) {
  let u;
  try {
    u = new URL(s);
  } catch {
    return false;
  }
  return u.protocol === "https:" && u.hostname !== "" && u.port === "" && u.username === "" && u.password === "" && u.pathname === "/" && u.search === "";
}

// parsePairLink reads a pairing link: the whole link, or its fragment
// ("#pair=…" or "pair=…"). It returns {node, key, keyB64, secret, expiry,
// name}, or throws when the link is damaged or names a node its key is
// not. Whether it has expired is the caller's to check.
export function parsePairLink(text) {
  let s = String(text || "").trim();
  const at = s.indexOf("#");
  if (at > 0 && !linkShaped(s)) throw new Error("这不是 tether 的配对链接");
  if (at >= 0) s = s.slice(at + 1);
  if (!s.startsWith("pair=")) throw new Error("这不是 tether 的配对链接");
  let p;
  try {
    p = JSON.parse(new TextDecoder("utf-8", { fatal: true }).decode(unb64url(s.slice(5))));
  } catch {
    throw new Error("配对链接不完整或已损坏，请重新复制");
  }
  let key;
  let secret;
  try {
    key = unb64(p.k);
    secret = unb64url(p.s);
  } catch {
    throw new Error("配对链接不完整或已损坏，请重新复制");
  }
  if (key.length !== 32 || nodeIdOf(key) !== p.n) throw new Error("配对链接里的电脑 ID 与它的公钥不符");
  if (secret.length !== 16) throw new Error("配对链接里没有有效的配对密钥");
  if (!Number.isInteger(p.e) || p.e <= 0) throw new Error("配对链接没有有效期");
  if (!printable(p.nm)) throw new Error("配对链接里的电脑名称无效");
  return { node: p.n, key, keyB64: p.k, secret, expiry: p.e, name: p.nm };
}

// pairProof is hex HMAC-SHA256(secret, "tether-pair-v1\n" ‖ h2 ‖ device
// key) (identity.PairProof).
export async function pairProof(secret, h2, pub) {
  const key = await crypto.subtle.importKey("raw", secret, { name: "HMAC", hash: "SHA-256" }, false, ["sign"]);
  const msg = new Uint8Array([...enc.encode("tether-pair-v1\n"), ...h2, ...pub]);
  return hex(new Uint8Array(await crypto.subtle.sign("HMAC", key, msg)));
}

// clientURL is the relay's endpoint for a connection to node, on the
// page's own host.
export function clientURL(node, pairing) {
  return (location.protocol === "https:" ? "wss://" : "ws://") + location.host + "/relay/v1/c/" + encodeURIComponent(node) + (pairing ? "?mode=pair" : "");
}

// classify says what a failed or ended connection through the relay
// means, from its error and how many messages came in on it: {stop: why}
// when the page must not reconnect, {state} otherwise. Nothing at all
// from the relay (1006 or an error before any message) is the relay out
// of reach; 4404, or a handshake that timed out before N1, the computer
// being offline.
export function classify(err, received) {
  if (err instanceof NodeKeyError) return { stop: "key" };
  if (err instanceof RefusedError) return { stop: "refused" };
  const code = err && err.code;
  if (err instanceof ClosedError) {
    if (code === CLOSE_OFFLINE) return { state: "offline" };
    if (code === CLOSE_VERSION) return { stop: "version" };
    if (code === CLOSE_TOO_MANY) return { state: "busy" };
    if (code === CLOSE_AUTH) return { stop: "refused" };
    if (received === 0) return { state: "unreachable" };
    return { state: "dropped" };
  }
  if (err instanceof E2EError && code === CLOSE_TIMEOUT && received === 0) return { state: "offline" };
  return { state: received === 0 ? "unreachable" : "dropped" };
}
