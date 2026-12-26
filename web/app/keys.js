// The device's Ed25519 key (design D9). The relay's page makes its own key,
// never one from elsewhere. When the browser can keep a non-exportable
// WebCrypto Ed25519 key — tried by making one and signing and verifying
// with it, not guessed from the browser's name — the private key is a
// CryptoKey with extractable false in IndexedDB and never in localStorage
// (key_storage "non-exportable"). Otherwise it is a tweetnacl key kept in
// tether.v2 (key_storage "exportable"), as the tailnet page's keys always
// are: WebCrypto is missing on a plain http:// tailnet address.

import { b64, unb64 } from "./sign.js";
import { deviceId } from "./e2e.js";

const DB = "tether";
const KEYS = "keys";
const DEVICE = "device";

function request(r) {
  return new Promise((resolve, reject) => {
    r.onsuccess = () => resolve(r.result);
    r.onerror = () => reject(r.error);
  });
}

async function database() {
  const open = indexedDB.open(DB, 1);
  open.onupgradeneeded = () => open.result.createObjectStore(KEYS);
  return request(open);
}

async function withStore(mode, fn) {
  const db = await database();
  try {
    const tx = db.transaction(KEYS, mode);
    const out = await request(fn(tx.objectStore(KEYS)));
    await new Promise((resolve, reject) => {
      tx.oncomplete = resolve;
      tx.onerror = () => reject(tx.error);
      tx.onabort = () => reject(tx.error);
    });
    return out;
  } finally {
    db.close();
  }
}

// nonExportable makes a non-exportable Ed25519 key pair with WebCrypto and
// checks it signs and verifies (and that tweetnacl, which checks the
// node's side, takes its signature); null when anything of that fails.
export async function nonExportable() {
  try {
    if (!globalThis.crypto?.subtle || typeof indexedDB === "undefined") return null;
    const kp = await crypto.subtle.generateKey({ name: "Ed25519" }, false, ["sign", "verify"]);
    const msg = crypto.getRandomValues(new Uint8Array(32));
    const sig = new Uint8Array(await crypto.subtle.sign("Ed25519", kp.privateKey, msg));
    const pk = new Uint8Array(await crypto.subtle.exportKey("raw", kp.publicKey));
    const ok = await crypto.subtle.verify("Ed25519", kp.publicKey, sig, msg);
    if (!ok || kp.privateKey.extractable || sig.length !== 64 || pk.length !== 32 || !globalThis.nacl.sign.detached.verify(msg, sig, pk)) return null;
    return { privateKey: kp.privateKey, pk };
  } catch {
    return null;
  }
}

// makeDevice makes a new device for the relay's page: {device, privateKey}
// where device is tether.v2's device and privateKey the CryptoKey that
// keep() puts in IndexedDB, or null for a tweetnacl key.
export async function makeDevice(name) {
  const k = await nonExportable();
  if (k) {
    return { device: { pk: b64(k.pk), id: await deviceId(k.pk), key_storage: "non-exportable", name }, privateKey: k.privateKey };
  }
  const kp = globalThis.nacl.sign.keyPair();
  return { device: { pk: b64(kp.publicKey), sk: b64(kp.secretKey), id: await deviceId(kp.publicKey), key_storage: "exportable", name }, privateKey: null };
}

// keep stores a made device's CryptoKey, in place of any before it.
export async function keep(made) {
  if (made.privateKey) await withStore("readwrite", (s) => s.put(made.privateKey, DEVICE));
}

// keepShare stores a guest's CryptoKey under this share, not DEVICE, so
// joining a share does not overwrite a paired device's key.
export async function keepShare(id, made) {
  if (made.privateKey) await withStore("readwrite", (s) => s.put(made.privateKey, "share:" + id));
}

// signerShare is signer for the guest key of a share.
export async function signerShare(id, device) {
  if (device.sk) {
    const sk = unb64(device.sk);
    return async (bytes) => globalThis.nacl.sign.detached(bytes, sk);
  }
  let key = null;
  try {
    key = await withStore("readonly", (s) => s.get("share:" + id));
  } catch {
    key = null;
  }
  if (!key) {
    const err = new Error("这个浏览器里找不到分享用的密钥");
    err.code = "no-key";
    throw err;
  }
  return async (bytes) => new Uint8Array(await crypto.subtle.sign("Ed25519", key, bytes));
}

// signer returns sign(bytes) → signature with the device's key.
export async function signer(device) {
  if (device.sk) {
    const sk = unb64(device.sk);
    return async (bytes) => globalThis.nacl.sign.detached(bytes, sk);
  }
  let key = null;
  try {
    key = await withStore("readonly", (s) => s.get(DEVICE));
  } catch {
    key = null;
  }
  if (!key) {
    const err = new Error("这个浏览器里找不到本机密钥：请删除本机密钥后重新配对");
    err.code = "no-key";
    throw err;
  }
  return async (bytes) => new Uint8Array(await crypto.subtle.sign("Ed25519", key, bytes));
}

// forget deletes the stored CryptoKey, if any.
export async function forget() {
  if (typeof indexedDB === "undefined") return;
  try {
    await request(indexedDB.deleteDatabase(DB));
  } catch {
    // nothing stored
  }
}
