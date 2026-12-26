// Conversation share links (design D4): parse the fragment, make the
// pairing-mode proof (sh1.), and keep a guest's own non-exportable key
// apart from the paired device.

import { hex, unb64 } from "./sign.js";
import { fingerprint, nodeIdOf } from "./relay.js";

const enc = new TextEncoder();
const MAX_NAME = 64;
const PREFIX = "tether-share-v1\n";
export const PROOF_PREFIX = "sh1.";

function unb64url(s) {
  if (!/^[A-Za-z0-9_-]*$/.test(s)) throw new Error("not base64url");
  const std = s.replace(/-/g, "+").replace(/_/g, "/");
  return unb64(std + "=".repeat((4 - (std.length % 4)) % 4));
}

function b64url(bytes) {
  let s = "";
  for (const b of bytes) s += String.fromCharCode(b);
  return btoa(s).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

function b64(bytes) {
  let s = "";
  for (const b of bytes) s += String.fromCharCode(b);
  return btoa(s);
}

function printable(s) {
  return typeof s === "string" && [...s].length <= MAX_NAME && /^[\p{L}\p{M}\p{N}\p{P}\p{S} ]+$/u.test(s);
}

function linkShaped(s) {
  let u;
  try {
    u = new URL(s);
  } catch {
    return false;
  }
  return u.protocol === "https:" && u.hostname !== "" && u.port === "" && u.username === "" && u.password === "" && u.pathname === "/" && u.search === "";
}

// parseShareLink reads a share link: the whole link, or its fragment
// ("#share=…" or "share=…"). It returns {node, key, keyB64, share, secret,
// expiry, name}; expiry 0 is never. Throws when the link is damaged.
export function parseShareLink(text) {
  let s = String(text || "").trim();
  const at = s.indexOf("#");
  if (at > 0 && !linkShaped(s)) throw new Error("这不是 tether 的分享链接");
  if (at >= 0) s = s.slice(at + 1);
  if (!s.startsWith("share=")) throw new Error("这不是 tether 的分享链接");
  let p;
  try {
    p = JSON.parse(new TextDecoder("utf-8", { fatal: true }).decode(unb64url(s.slice(6))));
  } catch {
    throw new Error("分享链接不完整或已损坏，请重新复制");
  }
  if (p.v !== 1 || typeof p.i !== "string" || !p.i) throw new Error("分享链接不完整或已损坏，请重新复制");
  let key;
  let secret;
  try {
    key = unb64(p.k);
    secret = unb64url(p.s);
  } catch {
    throw new Error("分享链接不完整或已损坏，请重新复制");
  }
  if (key.length !== 32 || nodeIdOf(key) !== p.n) throw new Error("分享链接里的电脑 ID 与它的公钥不符");
  if (secret.length !== 16) throw new Error("分享链接里没有有效的密钥");
  if (!Number.isInteger(p.e) || p.e < 0) throw new Error("分享链接没有有效期");
  if (p.e > 0 && Date.now() / 1000 >= p.e) throw new Error("分享链接已过期");
  if (!printable(p.nm)) throw new Error("分享链接里的电脑名称无效");
  const mode = p.m === "send" || p.m === "approve" || p.m === "read" ? p.m : "";
  return { node: p.n, key, keyB64: p.k, share: p.i, secret, expiry: p.e, name: p.nm, fingerprint: fingerprint(key), mode };
}

// shareProof is sh1. + base64url(JSON{i, m}) where m is standard base64 of
// HMAC-SHA256(secret, PrefixShare ‖ h2 ‖ device key).
export async function shareProof(share, secret, h2, pub) {
  const key = await crypto.subtle.importKey("raw", secret, { name: "HMAC", hash: "SHA-256" }, false, ["sign"]);
  const msg = new Uint8Array([...enc.encode(PREFIX), ...h2, ...pub]);
  const mac = new Uint8Array(await crypto.subtle.sign("HMAC", key, msg));
  const body = enc.encode(JSON.stringify({ i: share, m: b64(mac) }));
  return PROOF_PREFIX + b64url(body);
}

export { hex };
