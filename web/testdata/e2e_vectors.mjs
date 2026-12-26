// Runs web/app/e2e.js and relay.js on internal/e2e/testdata/vectors.json
// and prints what they make of them; TestBrowserE2EVectors compares that
// with the file. Arguments: tweetnacl, e2e.js, sign.js, vectors.json,
// relay.js.
import { readFileSync } from "node:fs";
import { createRequire } from "node:module";
import { pathToFileURL } from "node:url";

const require = createRequire(import.meta.url);
const [naclPath, e2ePath, signPath, vectorsPath, relayPath] = process.argv.slice(2);
globalThis.nacl = require(naclPath);
const e2e = await import(pathToFileURL(e2ePath).href);
const { signingBytes, hex, unb64 } = await import(pathToFileURL(signPath).href);
const relay = await import(pathToFileURL(relayPath).href);
const v = JSON.parse(readFileSync(vectorsPath, "utf8"));
const h = v.handshake;
const unhex = (s) => Uint8Array.from(s.match(/../g) ?? [], (b) => parseInt(b, 16));
const enc = new TextEncoder();
const dec = new TextDecoder();

// refusal runs step and reports whether it failed, and how.
async function refusal(step) {
  try {
    await step();
    return { refused: false };
  } catch (err) {
    return { refused: true, error: err.name, code: err.code ?? null };
  }
}

const out = {};

const sb = signingBytes(v.request.request);
out.request = {
  signing_bytes: hex(sb),
  verifies: nacl.sign.detached.verify(sb, unb64(v.request.request.sig), unhex(v.request.device_public_key)),
};

const clientSecret = unhex(h.client_ephemeral_secret);
const nodeSecret = unhex(h.node_ephemeral_secret);
const eph = e2e.x25519Public(clientSecret);
const c1 = e2e.buildC1(h.mode, eph, unhex(h.client_random));
const pins = { nodeId: h.node_id, nodeKey: unhex(h.node_public_key) };
const n1 = e2e.parseN1(unhex(h.n1));
const h1 = await e2e.checkN1(c1, n1, pins);
const ss = e2e.sharedSecret(clientSecret, n1.eph);
const h2 = await e2e.hash(h1, n1.sig);
const okm = await e2e.deriveKeys(ss, h2);
const keys = await e2e.sessionKeys(okm);
const keyOf = (dir) => (dir === e2e.DIR_CLIENT_TO_NODE ? keys.clientToNode : keys.nodeToClient);
const maxOf = (dir) => (dir === e2e.DIR_CLIENT_TO_NODE ? e2e.MAX_CLIENT_FRAME : e2e.MAX_NODE_FRAME);
const frames = [];
for (const f of h.frames) {
  const sealed = await e2e.seal(keyOf(f.direction), f.direction, f.counter, enc.encode(f.plaintext));
  const opened = await e2e.open(keyOf(f.direction), f.direction, f.counter, unhex(f.frame), maxOf(f.direction));
  frames.push({ sealed: hex(sealed), opened: dec.decode(opened) });
}
const device = nacl.sign.keyPair.fromSeed(unhex(h.device_seed));
const deviceId = await e2e.deviceId(device.publicKey);
const c2 = JSON.parse(dec.decode(await e2e.sessionC2(deviceId, (m) => nacl.sign.detached(m, device.secretKey), h2)));
out.handshake = {
  client_ephemeral_public: hex(eph),
  c1: hex(c1),
  node: { id: n1.nodeId, key: hex(n1.nodeKey), eph: hex(n1.eph) },
  h1: hex(h1),
  shared_secret: hex(ss),
  h2: hex(h2),
  keys: hex(okm),
  node_id: await e2e.deviceId(unhex(h.node_public_key)),
  device_id: deviceId,
  frames,
  c2: {
    device: c2.device,
    keys: Object.keys(c2),
    verifies: nacl.sign.detached.verify(e2e.clientSigningBytes(h2), unb64(c2.sig), device.publicKey),
  },
};

const lowOrder = [];
for (const p of v.negative.low_order_points) {
  lowOrder.push([await refusal(() => e2e.sharedSecret(clientSecret, unhex(p))), await refusal(() => e2e.sharedSecret(nodeSecret, unhex(p)))]);
}
const nodeHellos = [];
for (const b of v.negative.node_hellos) {
  const raw = unhex(b.n1);
  const r = await refusal(async () => {
    const m = e2e.parseN1(raw);
    await e2e.checkN1(c1, m, pins);
    e2e.sharedSecret(clientSecret, m.eph);
  });
  // what tweetnacl alone says of the signature over h1
  r.nacl_accepts = raw.length === unhex(h.n1).length && nacl.sign.detached.verify(e2e.nodeSigningBytes(h1), raw.subarray(raw.length - 64), pins.nodeKey);
  nodeHellos.push({ name: b.name, ...r });
}
const badFrames = [];
for (const f of v.negative.frames) {
  badFrames.push({ name: f.name, ...(await refusal(() => e2e.open(keyOf(f.direction), f.direction, f.counter, unhex(f.frame), maxOf(f.direction)))) });
}
const tooBig = [
  await refusal(() => e2e.open(keys.nodeToClient, e2e.DIR_NODE_TO_CLIENT, 0, new Uint8Array(e2e.MAX_NODE_FRAME + 17), e2e.MAX_NODE_FRAME)),
  await refusal(() => e2e.open(keys.clientToNode, e2e.DIR_CLIENT_TO_NODE, 0, new Uint8Array(e2e.MAX_CLIENT_FRAME + 17), e2e.MAX_CLIENT_FRAME)),
];
// seal at the last frame number, then past it and at numbers that are none
const sealNumbers = [];
for (const n of [2 ** 32 - 1, 2 ** 32, 2 ** 32 + 1, 1.5, -1]) {
  sealNumbers.push({ n: String(n), ...(await refusal(() => e2e.seal(keys.clientToNode, e2e.DIR_CLIENT_TO_NODE, n, enc.encode("x")))) });
}
out.negative = { low_order: lowOrder, node_hellos: nodeHellos, frames: badFrames, too_big: tooBig, seal_numbers: sealNumbers };

// pairing (D6): relay.js's proofs, and what it reads of each link
const pairing = v.pairing ?? { proofs: [], links: [], bad_links: [] };
const proofs = [];
for (const p of pairing.proofs) proofs.push(await relay.pairProof(unhex(p.secret), unhex(p.h2), unhex(p.device_public_key)));
const links = [];
for (const l of pairing.links) {
  try {
    const p = relay.parsePairLink(l.link);
    links.push({ node_id: p.node, node_public_key: hex(p.key), secret: hex(p.secret), expiry: p.expiry, name: p.name, fingerprint: relay.fingerprint(p.key), fragment_too: JSON.stringify(relay.parsePairLink(l.link.slice(l.link.indexOf("#")))) === JSON.stringify(p) });
  } catch (err) {
    links.push({ error: err.message });
  }
}
const badLinks = [];
for (const b of pairing.bad_links) badLinks.push({ name: b.name, ...(await refusal(() => relay.parsePairLink(b.link))) });
out.pairing = { proofs, links, bad_links: badLinks };

const sharing = v.share ?? { proofs: [], links: [], bad_links: [] };
const shareJS = await import(pathToFileURL(relayPath.replace(/relay\.js$/, "share.js")).href);
const shareProofs = [];
for (const p of sharing.proofs) shareProofs.push(await shareJS.shareProof(p.share, unhex(p.secret), unhex(p.h2), unhex(p.device_public_key)));
const shareLinks = [];
for (const l of sharing.links) {
  try {
    const p = shareJS.parseShareLink(l.link);
    shareLinks.push({ node_id: p.node, node_public_key: hex(p.key), share: p.share, secret: hex(p.secret), expiry: p.expiry, name: p.name, fingerprint: relay.fingerprint(p.key), fragment_too: JSON.stringify(shareJS.parseShareLink(l.link.slice(l.link.indexOf("#")))) === JSON.stringify(p) });
  } catch (err) {
    shareLinks.push({ error: err.message });
  }
}
const shareBad = [];
for (const b of sharing.bad_links) shareBad.push({ name: b.name, ...(await refusal(() => shareJS.parseShareLink(b.link))) });
out.share = { proofs: shareProofs, links: shareLinks, bad_links: shareBad };

process.stdout.write(JSON.stringify(out));
