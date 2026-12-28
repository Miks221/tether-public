// The page's storage (design D9): tether.v2 holds the device and the
// paired nodes; tether.cache.v1 holds the last conversation list and
// recently opened threads per node, so coming back does not wait on the
// node. Identity and cache are separate keys: forgetting a node or the
// device drops only what it should.
//
// device is this browser's identity for every node: pk its public key
// (base64), id its device id. With key_storage "exportable", sk is the
// tweetnacl secret key (base64); with "non-exportable" there is no sk: the
// key is a CryptoKey that cannot be exported, in IndexedDB (keys.js).
// nodes are the computers it paired with: id and pub as pinned at pairing
// (pub is "" for a node paired over the tailnet, which pins only its id,
// and id is "" until the first hello of a node paired before nodes named
// themselves), name its display name, url the page's origin at pairing,
// via "direct" (the node serves this page) or "relay". current is the id
// of the node the page shows.
//
// The tailnet page used to keep tether.device ({device, secret, name}) and
// tether.node (the node's id); load turns them into tether.v2 with one
// direct node and removes them, so loading again changes nothing.
//
// tether.drafts.v1 holds what is typed in a conversation's box and not
// sent yet, per node, host and conversation; it goes with the node and
// with the device like the cache. tether.opened.v1 holds, the same way,
// when this phone last opened a conversation (so a finished row can show
// Cursor's unread dot) and which hosts have already primed that first list.
// tether.restored.v1 holds which put-back drafts this page already took,
// per node and conversation ({at, sum}, never the draft).

import { HOST_IDS } from "./hosts.js";

export const STORE = "tether.v2";
export const CACHE = "tether.cache.v1";
export const DRAFTS = "tether.drafts.v1";
export const OPENED = "tether.opened.v1";
export const RESTORED = "tether.restored.v1"; // per node and conversation: the put-back draft this page took already
export const MAX_RESTORED = 64; // per node; the oldest go first
export const OLD_DEVICE = "tether.device";
export const OLD_NODE = "tether.node";
export const MAX_LIST = 50;
export const MAX_THREADS = 20;
export const MAX_BUBBLES = 80;
export const MAX_QUEUE = 20; // queued messages kept with a thread
export const QUEUE_PREVIEW = 200; // characters kept of each one's preview
export const MAX_DRAFTS = 30; // over every node; the oldest go first
export const MAX_DRAFT = 16000; // characters; a longer text is not kept (it is never cut)
export const MAX_OPENED = 200; // finished conversations this page has opened, over every node
export const MAX_ACTIVITY = 200; // characters kept of what a list row says it is doing (a tool's name, 64)
export const MAX_SHARES = 16; // share links this page has joined, kept with tether.v2

const NODE_ID = /^dev_[A-Z2-7]{24}$/;

function b64(bytes) {
  let s = "";
  for (const b of bytes) s += String.fromCharCode(b);
  return btoa(s);
}

function unb64(text) {
  const s = atob(text);
  const out = new Uint8Array(s.length);
  for (let i = 0; i < s.length; i += 1) out[i] = s.charCodeAt(i);
  return out;
}

function parse(raw) {
  try {
    return JSON.parse(raw);
  } catch {
    return null;
  }
}

// valid reports whether s has tether.v2's shape.
function valid(s) {
  return (
    !!s &&
    typeof s === "object" &&
    !!s.device &&
    typeof s.device.id === "string" &&
    typeof s.device.pk === "string" &&
    Array.isArray(s.nodes) &&
    typeof s.current === "string" &&
    (s.shares === undefined || Array.isArray(s.shares))
  );
}

// fromOld is tether.v2 made of the tailnet page's entries, or null when
// they do not make a device.
function fromOld(rawDevice, rawNode, origin) {
  const old = parse(rawDevice);
  if (!old || typeof old.device !== "string" || typeof old.secret !== "string") return null;
  let sk;
  try {
    sk = unb64(old.secret);
  } catch {
    return null;
  }
  if (sk.length !== 64) return null;
  const node = NODE_ID.test(rawNode || "") ? rawNode : "";
  return {
    device: { pk: b64(sk.subarray(32)), sk: old.secret, id: old.device, key_storage: "exportable", name: typeof old.name === "string" ? old.name : "" },
    nodes: [{ id: node, pub: "", name: "", url: origin, via: "direct" }],
    current: node,
  };
}

// load returns tether.v2, migrating the old entries first; null when the
// page has no device yet.
export function load(storage, origin) {
  const rawOld = storage.getItem(OLD_DEVICE);
  const rawOldNode = storage.getItem(OLD_NODE);
  let state = parse(storage.getItem(STORE));
  if (!valid(state)) state = null;
  if (rawOld !== null || rawOldNode !== null) {
    if (!state) {
      state = fromOld(rawOld, rawOldNode, origin);
      if (state) save(storage, state);
    }
    storage.removeItem(OLD_DEVICE);
    storage.removeItem(OLD_NODE);
  }
  return state;
}

export function save(storage, state) {
  storage.setItem(STORE, JSON.stringify(state));
}

// clear forgets the device and every node.
export function clear(storage) {
  for (const node of parse(storage.getItem(STORE))?.nodes || []) storage.removeItem(cursorEpochKey(node.id));
  forgetCache(storage);
  storage.removeItem(STORE);
  storage.removeItem(CACHE);
  storage.removeItem(DRAFTS);
  storage.removeItem(OPENED);
  storage.removeItem(RESTORED);
  storage.removeItem(OLD_DEVICE);
  storage.removeItem(OLD_NODE);
}

export function currentNode(state) {
  if (!state) return null;
  return state.nodes.find((n) => n.id === state.current) || state.nodes[0] || null;
}

// pinDirect gives the direct node that has no id yet the id its first
// hello named, and keeps it current.
export function pinDirect(state, id) {
  const n = state.nodes.find((x) => x.via === "direct" && x.id === "");
  if (!n) return;
  const wasCurrent = state.current === "";
  n.id = id;
  if (wasCurrent) state.current = id;
}

// addNode records a node paired through the relay, pinned to its id and
// key, in place of an earlier record of the same node, and makes it
// current. Pairing it again undoes an earlier forget.
export function addNode(state, node) {
  state.nodes = state.nodes.filter((n) => n.id !== node.id);
  state.nodes.push(node);
  state.current = node.id;
  if (state.dismissed) state.dismissed = state.dismissed.filter((x) => x !== node.id);
}

// addShare records a share this page joined (id, node, host). At most MAX_SHARES.
export function addShare(state, share) {
  if (!state.shares) state.shares = [];
  state.shares = state.shares.filter((s) => s.id !== share.id);
  state.shares.push(share);
  if (state.shares.length > MAX_SHARES) state.shares = state.shares.slice(-MAX_SHARES);
}

export function removeShare(state, id) {
  if (!state.shares) return;
  state.shares = state.shares.filter((s) => s.id !== id);
}

// removeNode forgets a node; another becomes current if it was. It is
// remembered as forgotten, so the account roster does not add it back.
export function removeNode(state, id) {
  if (state.nodes.some((x) => x.id === id)) state.dismissed = [...new Set([...(state.dismissed || []), id])].slice(-64);
  state.nodes = state.nodes.filter((x) => x.id !== id);
  if (state.current === id) state.current = state.nodes.length ? state.nodes[0].id : "";
}

// addPoolNodes adds the computers of the account roster a node listed
// ({id, key, name, relay}: key checked against id by the caller) that the
// page does not have and was not told to forget; current stays. It returns
// the added ones.
export function addPoolNodes(state, computers, host, origin) {
  const added = [];
  const dismissed = new Set(state.dismissed || []);
  for (const c of computers) {
    if (!NODE_ID.test(c.id || "") || c.relay !== host || dismissed.has(c.id)) continue;
    if (state.nodes.some((n) => n.id === c.id)) continue;
    const node = { id: c.id, pub: c.key, name: c.name || "", url: origin, via: "relay", pool: true };
    state.nodes.push(node);
    added.push(node);
  }
  return added;
}

// Cache of what a node last showed (list + recently opened threads), kept
// apart from tether.v2 so forgetting a node or the device drops it. The
// page paints this at once when you come back, then refreshes. A node's
// entry holds Cursor's list and threads at its top, as it always did, and
// the other hosts' in hosts.<host> ({list, threads} each, with caps of
// their own); a conversation id is only ever looked up in its own host, and
// the host argument of the functions below is "cursor" when left out.
//
// So that what is painted while the node is away says how old it is, a list
// carries listAt and a thread syncedAt: when each was last in step with the
// node (ms). A list row keeps what it was doing; a thread whether its turn
// was running and, for a host that queues, its last queue; the node's entry
// keeps the last cursor.status with its time and its counts of each host's
// conversations. Entries written before these existed lack them and read as
// "not known" (0, false, none).

function plain(o) {
  return !!o && typeof o === "object" && !Array.isArray(o);
}

// stamp is a time in ms, or 0 for anything that is not one.
function stamp(v) {
  const n = Number(v);
  return Number.isFinite(n) && n > 0 ? n : 0;
}

// The cache is up to CACHE_BUDGET characters, and a list, a thread or a
// status is read from it many times a second while the page changes view:
// it is parsed once per text it was stored as, and the objects it gives are
// only read, never changed in place. A write is kept here and goes to
// storage once the page has been quiet for WRITE_MS, or at once when the
// page is hidden or left; until then reads are answered from it.
const WRITE_MS = 200;
const held = new WeakMap(); // storage -> {raw, cache, dirty, spare, timer}

function heldOf(storage) {
  let h = held.get(storage);
  if (!h) {
    h = { raw: undefined, cache: null, dirty: false, spare: null, timer: 0, epochs: new Map() };
    held.set(storage, h);
  }
  return h;
}

function loadCache(storage) {
  const h = heldOf(storage);
  if (h.dirty) return h.cache;
  const raw = storage.getItem(CACHE);
  if (raw !== h.raw || !h.cache) {
    const c = parse(raw);
    h.raw = raw;
    h.cache = plain(c) ? c : {};
  }
  return h.cache;
}

// forgetCache drops what is held of the cache, a write not yet made too.
function forgetCache(storage) {
  const h = heldOf(storage);
  clearTimeout(h.timer);
  held.delete(storage);
}

const flushing = new Set();
function flushAll() {
  for (const storage of flushing) flush(storage);
}
if (typeof addEventListener === "function") {
  addEventListener("pagehide", flushAll);
  addEventListener("visibilitychange", () => {
    if (typeof document !== "undefined" && document.visibilityState === "hidden") flushAll();
  });
}

// flush writes the held cache now, if a write is waiting.
export function flush(storage) {
  const h = held.get(storage);
  flushing.delete(storage);
  if (!h || !h.dirty) return true;
  clearTimeout(h.timer);
  h.dirty = false;
  const text = writeCache(storage, h.cache, h.spare);
  h.spare = null;
  h.raw = text ?? undefined;
  if (text === null) h.cache = null;
  return text !== null;
}

function saveCache(storage, cache, spare) {
  const h = heldOf(storage);
  h.cache = cache;
  h.spare = spare || null;
  h.dirty = true;
  clearTimeout(h.timer);
  flushing.add(storage);
  h.timer = setTimeout(() => flush(storage), WRITE_MS);
}

// The cache is a convenience, and three hosts fill it three times over: it
// keeps to CACHE_BUDGET characters, and a storage that is full costs it its
// oldest threads and not the page that wanted to write (a failed write would
// otherwise fail the read it came with). spare is the thread just written,
// which goes last.
const CACHE_BUDGET = 1500000;

// shed lets go of the thread of the whole cache whose conversation was
// updated longest ago (one of unknown time first); false when there is none
// left to let go.
function shed(cache, spare) {
  let oldest = null;
  for (const entry of Object.values(cache)) {
    if (!plain(entry)) continue;
    for (const part of [entry, ...Object.values(plain(entry.hosts) ? entry.hosts : {})]) {
      if (!plain(part?.threads)) continue;
      for (const [id, t] of Object.entries(part.threads)) {
        if (spare && part.threads === spare.threads && id === spare.id) continue;
        const at = Number(t?.updatedAt) || 0;
        if (!oldest || at < oldest.at) oldest = { threads: part.threads, id, at };
      }
    }
  }
  if (!oldest) return false;
  delete oldest.threads[oldest.id];
  return true;
}

// writeCache writes the cache within its budget and answers the text it
// wrote; null when nothing could be written even with every thread let go.
function writeCache(storage, cache, spare) {
  let text = JSON.stringify(cache);
  while (text.length > CACHE_BUDGET && shed(cache, spare)) text = JSON.stringify(cache);
  for (;;) {
    try {
      storage.setItem(CACHE, text);
      return text;
    } catch {
      if (!shed(cache, spare)) return null;
      text = JSON.stringify(cache);
    }
  }
}

function section(raw) {
  return { list: Array.isArray(raw?.list) ? raw.list : [], threads: plain(raw?.threads) ? raw.threads : {}, listAt: stamp(raw?.listAt) };
}

const clip = (v, n) => (typeof v === "string" ? v.slice(0, n) : "");
const finite = (v) => (typeof v === "number" && Number.isFinite(v) ? v : undefined);

// keptUsage is one computer's usage reports, only the fields the popover
// draws, so a later write of the cache does not drop them and does not
// keep anything else a report happened to carry.
function keptUsage(raw) {
  if (!plain(raw)) return undefined;
  const out = {};
  for (const app of HOST_IDS) {
    const r = raw[app];
    if (!plain(r)) continue;
    const meters = [];
    for (const m of (Array.isArray(r.meters) ? r.meters : []).slice(0, 16)) {
      if (!plain(m)) continue;
      const one = {};
      const id = clip(m.id, 40);
      const label = clip(m.label, 40);
      const unit = clip(m.unit, 16);
      const resets = clip(m.resets_at, 40);
      if (id) one.id = id;
      if (label) one.label = label;
      if (finite(m.percent) !== undefined) one.percent = finite(m.percent);
      if (finite(m.used) !== undefined) one.used = finite(m.used);
      if (finite(m.limit) !== undefined) one.limit = finite(m.limit);
      if (unit) one.unit = unit;
      if (resets) one.resets_at = resets;
      meters.push(one);
    }
    const balances = [];
    for (const b of (Array.isArray(r.balances) ? r.balances : []).slice(0, 8)) {
      if (!plain(b)) continue;
      const one = {};
      const label = clip(b.label, 40);
      const currency = clip(b.currency, 8);
      if (label) one.label = label;
      if (finite(b.amount) !== undefined) one.amount = finite(b.amount);
      if (currency) one.currency = currency;
      balances.push(one);
    }
    const one = { app };
    const plan = clip(r.plan, 40);
    const account = clip(r.account, 40);
    const fetched = clip(r.fetched_at, 40);
    const source = clip(r.source, 16);
    const error = clip(r.error, 24);
    if (app === "cursor" && typeof r.epoch === "string") one.epoch = clip(r.epoch, 48);
    if (plan) one.plan = plan;
    if (account) one.account = account;
    if (fetched) one.fetched_at = fetched;
    if (source) one.source = source;
    if (error) one.error = error;
    if (error && ["source_encrypted", "source_device_bound", "not_running"].includes(r.reason)) one.reason = r.reason;
    one.meters = meters;
    one.balances = balances;
    out[app] = one;
  }
  return Object.keys(out).length ? out : undefined;
}

// nodeCache is a node's entry with every section made well-formed.
function nodeCache(cache, nodeId) {
  const raw = plain(cache[nodeId]) ? cache[nodeId] : {};
  const entry = section(raw);
  entry.hosts = {};
  for (const h of HOST_IDS) if (h !== "cursor" && plain(raw.hosts?.[h])) entry.hosts[h] = section(raw.hosts[h]);
  if (plain(raw.status)) entry.status = raw.status;
  const usage = keptUsage(raw.usage);
  if (usage) entry.usage = usage;
  return entry;
}

// The login generation lives outside the debounced cache. Even if a second
// tab flushes its old conversation list, it cannot revive old Cursor numbers.
export const cursorEpochKey = nodeId => `tether.usage.cursor.${nodeId}`;
const newEpoch = () => b64(crypto.getRandomValues(new Uint8Array(12)));

// A missing key never validates a persisted card, including a legacy one.
// Keep the generation in this tab if storage is full. Removing the previous
// key also tells other tabs to abandon their in-flight reads.
export function cursorEpoch(storage, nodeId, { discardLocal = false } = {}) {
  const epochs = heldOf(storage).epochs;
  const saved = storage.getItem(cursorEpochKey(nodeId));
  if (saved) {
    epochs.delete(nodeId);
    return saved;
  }
  if (!discardLocal && epochs.has(nodeId)) return epochs.get(nodeId);
  if (!hasNode(storage, nodeId)) return "";
  // Establish a marker before starting the read, never from its late reply.
  const epoch = newEpoch();
  saveEpoch(storage, nodeId, epoch);
  return epoch;
}

function saveEpoch(storage, nodeId, epoch) {
  const key = cursorEpochKey(nodeId);
  const epochs = heldOf(storage).epochs;
  try {
    storage.setItem(key, epoch);
    epochs.delete(nodeId);
    return true;
  } catch {
    epochs.set(nodeId, epoch);
    storage.removeItem(key);
    return false;
  }
}

export function hasNode(storage, nodeId) {
  const nodes = parse(storage.getItem(STORE))?.nodes;
  return Array.isArray(nodes) && nodes.some(n => n?.id === nodeId);
}

// usageOf is the report last kept for one app on one computer, or null.
export function usageOf(storage, nodeId, app) {
  if (!nodeId || !hostKnown(app)) return null;
  const u = loadCache(storage)?.[nodeId]?.usage;
  if (app === "cursor" && (!u?.cursor?.epoch || u.cursor.epoch !== storage.getItem(cursorEpochKey(nodeId)))) return null;
  return plain(u?.[app]) ? u[app] : null;
}

// A login change must not discard another app's reports, threads or drafts.
export function resetCursorUsage(storage, nodeId) {
  const epoch = newEpoch();
  const saved = saveEpoch(storage, nodeId, epoch);
  const cache = loadCache(storage);
  const entry = nodeCache(cache, nodeId);
  if (entry.usage?.cursor) {
    delete entry.usage.cursor;
    if (!Object.keys(entry.usage).length) delete entry.usage;
    keep(cache, nodeId, entry);
    saveCache(storage, cache);
    flush(storage);
  }
  // Dropping the report may have freed enough space to save the marker.
  if (!saved && !storage.getItem(cursorEpochKey(nodeId))) saveEpoch(storage, nodeId, epoch);
  return epoch;
}

// putUsage keeps one app's report with the computer's cache.
export function putUsage(storage, nodeId, report, epoch) {
  if (!nodeId || !plain(report) || !hostKnown(report.app)) return;
  if (report.app === "cursor") {
    if (!epoch || epoch !== storage.getItem(cursorEpochKey(nodeId)) || !hasNode(storage, nodeId)) return;
    report = { ...report, epoch };
  }
  const cache = loadCache(storage);
  const entry = nodeCache(cache, nodeId);
  const prev = plain(entry.usage) ? entry.usage : {};
  const usage = keptUsage({ ...prev, [report.app]: report });
  if (usage) entry.usage = usage;
  else delete entry.usage;
  keep(cache, nodeId, entry);
  saveCache(storage, cache);
}

// slot is one host's section of an entry, made when missing; Cursor's is the
// entry itself.
function slot(entry, host) {
  return host === "cursor" ? entry : (entry.hosts[host] ||= { list: [], threads: {}, listAt: 0 });
}

// keep puts an entry back; one with no other host stays what it was before
// hosts existed, and a list never read in step has no time.
function keep(cache, nodeId, entry) {
  for (const part of [entry, ...Object.values(entry.hosts)]) if (!part.listAt) delete part.listAt;
  if (!Object.keys(entry.hosts).length) delete entry.hosts;
  cache[nodeId] = entry;
}

const hostKnown = (host) => HOST_IDS.includes(host);

// activityOf is what a list row says its conversation is doing, as the cache
// keeps it: a tool (its name and summary, clipped) or a known phase;
// undefined for anything else.
function activityOf(a, host, source) {
  if (!plain(a)) return undefined;
  if (a.kind === "thinking" || a.kind === "working" || a.kind === "background") return { kind: a.kind };
  if (host === "cursor" && source === "molten" && (a.kind === "replying" || a.kind === "summarizing")) return { kind: a.kind };
  if (a.kind !== "tool") return undefined;
  const text = (v, n) => (typeof v === "string" ? v.slice(0, n) : "");
  return { kind: "tool", name: text(a.name, 64), summary: text(a.summary, MAX_ACTIVITY) };
}

// hostsOf is a node's count of each host's conversations that work and that
// wait for an answer ({cursor: {generating, asking}, …}, cursor.status's
// hosts), with every host it knows; null for anything that is not one.
export function hostsOf(raw) {
  if (!plain(raw)) return null;
  const count = (v) => (Number.isInteger(v) && v > 0 ? v : 0);
  const out = {};
  for (const h of HOST_IDS) out[h] = plain(raw[h]) ? { generating: count(raw[h].generating), asking: count(raw[h].asking) } : { generating: 0, asking: 0 };
  return out;
}

export function listOf(storage, nodeId, host = "cursor") {
  if (!NODE_ID.test(nodeId) || !hostKnown(host)) return [];
  return slot(nodeCache(loadCache(storage), nodeId), host).list;
}

// listAtOf is when a host's list was last in step with the node, 0 when not
// known.
export function listAtOf(storage, nodeId, host = "cursor") {
  if (!NODE_ID.test(nodeId) || !hostKnown(host)) return 0;
  return slot(nodeCache(loadCache(storage), nodeId), host).listAt;
}

// putList keeps a list the node just gave; when is the time it was read.
export function putList(storage, nodeId, items, host = "cursor", when = Date.now()) {
  if (!NODE_ID.test(nodeId) || !Array.isArray(items) || !hostKnown(host)) return;
  const cache = loadCache(storage);
  const node = nodeCache(cache, nodeId);
  const mine = slot(node, host);
  mine.list = items.slice(0, MAX_LIST).map((c) => {
    const row = {
      id: String(c?.id || ""),
      title: String(c?.title || ""),
      workspace: String(c?.workspace || ""),
      updated_at: Number(c?.updated_at) || 0,
      status: String(c?.status || ""),
      generating: !!c?.generating,
    };
    if (c?.asking === true) row.asking = true; // the row waits on an answer
    if (host === "codex" && typeof c?.parent?.id === "string" && c.parent.id) row.parent = { id: c.parent.id, title: String(c.parent.title || "") };
    if (c?.source === "molten") row.source = "molten"; // Cursor's agents window, for its own dot colours
    if (typeof c?.unread === "boolean") row.unread = c.unread; // Cursor's blue dot, where the node can say
    const doing = activityOf(c?.activity, host, c?.source);
    if (doing) row.activity = doing; // what it was doing
    return row;
  });
  mine.listAt = stamp(when);
  keep(cache, nodeId, node);
  saveCache(storage, cache);
  primeOpened(storage, nodeId, host, mine.list, when);
}

// touchList moves a kept list's time on: the connection that kept it in
// step lasted until when. A list never kept has no time to move.
export function touchList(storage, nodeId, when, host = "cursor") {
  if (!NODE_ID.test(nodeId) || !hostKnown(host)) return;
  const cache = loadCache(storage);
  const node = nodeCache(cache, nodeId);
  const mine = slot(node, host);
  if (!mine.listAt || stamp(when) <= mine.listAt) return;
  mine.listAt = stamp(when);
  keep(cache, nodeId, node);
  saveCache(storage, cache);
}

// statusOf is the last cursor.status kept for a node, with at, the time it
// was read; null when there is none.
export function statusOf(storage, nodeId) {
  if (!NODE_ID.test(nodeId)) return null;
  const s = nodeCache(loadCache(storage), nodeId).status;
  if (!plain(s) || !stamp(s.at)) return null;
  const out = { ...s };
  delete out.hosts;
  const hosts = hostsOf(s.hosts);
  if (hosts) out.hosts = hosts;
  return out;
}

// putStatus keeps what the page shows of a cursor.status, and nothing else
// of it: its hosts too, from a node that gives them.
export function putStatus(storage, nodeId, status, when = Date.now()) {
  if (!NODE_ID.test(nodeId) || !plain(status)) return;
  const cache = loadCache(storage);
  const node = nodeCache(cache, nodeId);
  const word = (v) => (typeof v === "string" ? v.slice(0, 40) : "");
  const kept = { at: stamp(when), running: !!status.running, bridge_connected: !!status.bridge_connected, generating: !!status.generating, version: word(status.version) };
  if (plain(status.adapter)) kept.adapter = { version: word(status.adapter.version), patched: !!status.adapter.patched, verified: !!status.adapter.verified };
  if (plain(status.molten)) {
    const molten = { control: status.molten.control === true };
    const reason = word(status.molten.reason);
    if (reason) molten.reason = reason;
    kept.molten = molten;
  }
  const hosts = hostsOf(status.hosts);
  if (hosts) kept.hosts = hosts;
  node.status = kept;
  keep(cache, nodeId, node);
  saveCache(storage, cache);
}

export function threadOf(storage, nodeId, convId, host = "cursor") {
  if (!NODE_ID.test(nodeId) || typeof convId !== "string" || !convId || !hostKnown(host)) return null;
  const t = slot(nodeCache(loadCache(storage), nodeId), host).threads[convId];
  if (!t || typeof t !== "object" || !Array.isArray(t.bubbles)) return null;
  return t;
}

// queueOf is a thread's queue as the cache keeps it: how many wait, and of
// the first of them the id, the start of the preview and the model tag.
function queueOf(q) {
  if (!plain(q) || (!Array.isArray(q.items) && !Array.isArray(q.cursor))) return undefined;
  const clip = (it) => ({
    id: String(it?.id || ""),
    preview: String(it?.preview || "").slice(0, QUEUE_PREVIEW),
    model: String(it?.model || ""),
  });
  const items = Array.isArray(q.items) ? q.items.slice(0, MAX_QUEUE).map(clip) : [];
  const cursor = Array.isArray(q.cursor) ? q.cursor.slice(0, MAX_QUEUE).map(clip) : [];
  const count = Math.max(Number(q.count) || 0, items.length + cursor.length);
  if (count <= 0) return undefined;
  const out = { count, items };
  if (cursor.length) out.cursor = cursor;
  return out;
}

// relatedOf is what the cache keeps of a Cursor read's related: the parent
// and the side chats still open. A subagent is shown only while it runs, and
// a cached "runs" would be stale, so subagents are not kept.
function relatedOf(r) {
  if (!plain(r)) return undefined;
  const clip = (s) => String(s || "").slice(0, 80);
  const items = (Array.isArray(r.items) ? r.items : [])
    .filter((it) => plain(it) && it.kind === "side" && typeof it.id === "string" && it.id)
    .slice(0, 32)
    .map((it) => ({ id: it.id, title: clip(it.title), kind: "side" }));
  const parent = plain(r.parent) && typeof r.parent.id === "string" && r.parent.id ? { id: r.parent.id, title: clip(r.parent.title) } : undefined;
  if (!items.length && !parent) return undefined;
  const out = { items };
  if (parent) out.parent = parent;
  if (r.kind === "side" || r.kind === "subagent") out.kind = r.kind;
  if (r.title) out.title = clip(r.title);
  return out;
}

// toolOf is a bubble's tool as the cache keeps it: name, summary, status,
// and a finished ask_question record (not a local draft).
function toolOf(t) {
  if (!t || typeof t !== "object") return undefined;
  const out = { name: String(t.name || ""), summary: String(t.summary || ""), status: String(t.status || "") };
  const ask = askOf(t.ask);
  if (ask) out.ask = ask;
  return out;
}

function askOf(ask) {
  if (!ask || typeof ask !== "object") return undefined;
  if (ask.oversize === true) {
    const out = { oversize: true, questions: [] };
    if (typeof ask.id === "string" && ask.id) out.id = ask.id.slice(0, 128);
    if (ask.skipped === true) out.skipped = true;
    return out;
  }
  const questions = (Array.isArray(ask.questions) ? ask.questions : []).map((q) => {
    if (!q || typeof q !== "object") return null;
    const rec = { prompt: String(q.prompt || "") };
    const answers = (Array.isArray(q.answers) ? q.answers : []).filter((a) => typeof a === "string" && a);
    if (answers.length) rec.answers = answers;
    if (typeof q.other === "string" && q.other) rec.other = q.other;
    return rec;
  }).filter(Boolean);
  if (!questions.length) return undefined;
  const out = { questions };
  if (typeof ask.id === "string" && ask.id) out.id = ask.id.slice(0, 128);
  if (typeof ask.title === "string" && ask.title) out.title = ask.title;
  if (ask.skipped === true) out.skipped = true;
  return out;
}

// putThread keeps a thread's last bubbles. page may also say generating
// (its turn was running), queue ({count, items: [{id, preview, model}]}) and
// syncedAt (when the thread was last in step with the node); what it does
// not say is not kept.
export function putThread(storage, nodeId, convId, page, host = "cursor") {
  if (!NODE_ID.test(nodeId) || typeof convId !== "string" || !convId || !page || !hostKnown(host)) return;
  const cache = loadCache(storage);
  const node = nodeCache(cache, nodeId);
  const mine = slot(node, host);
  const bubbles = (page.bubbles || []).slice(-MAX_BUBBLES).map((b) => ({
    rowid: Number(b?.rowid) > 0 ? Number(b.rowid) : undefined,
    role: String(b?.role || ""),
    text: String(b?.text || ""),
    truncated: !!b?.truncated,
    context: b?.context ? String(b.context) : undefined,
    answers: Array.isArray(b?.answers) && b.answers.length
      ? b.answers.slice(0, 8).map((a) => ({ question: String(a?.question || ""), answer: String(a?.answer || "") }))
      : undefined,
    created_at: Number(b?.created_at) || 0,
    tool: toolOf(b?.tool),
  }));
  const next = { ...mine.threads };
  delete next[convId];
  // updatedAt is the conversation's updated_at as the list gave it when
  // this page was read; a list entry no newer than that needs no refetch.
  const kept = { title: String(page.title || ""), bubbles, lastRow: Number(page.lastRow) || 0, nextBefore: Number(page.nextBefore) || 0, updatedAt: Number(page.updatedAt) || 0 };
  const source = clip(page.source, 16);
  if (source) kept.source = source;
  if (page.generating === true) kept.generating = true;
  const queue = queueOf(page.queue);
  if (queue) kept.queue = queue;
  if (host === "codex" && Array.isArray(page.receipts)) {
    kept.receipts = page.receipts.filter(item => plain(item) && typeof item.text === "string" && item.text.length <= MAX_DRAFT && ["sending", "sent", "uncertain", "queued"].includes(item.status)).slice(-MAX_QUEUE).map(item => ({
      text: item.text,
      after: Number.isSafeInteger(item.after) && item.after >= 0 ? item.after : null,
      status: item.status,
      queueId: clip(item.queueId, 128),
      nativeQueue: item.nativeQueue === true,
    }));
  }
  if (stamp(page.syncedAt)) kept.syncedAt = stamp(page.syncedAt);
  const related = relatedOf(page.related);
  if (related) kept.related = related;
  next[convId] = kept;
  const ids = Object.keys(next);
  if (ids.length > MAX_THREADS) {
    for (const id of ids.slice(0, ids.length - MAX_THREADS)) delete next[id];
  }
  mine.threads = next;
  keep(cache, nodeId, node);
  saveCache(storage, cache, { threads: next, id: convId });
}

export function dropNodeCache(storage, nodeId) {
  heldOf(storage).epochs.delete(nodeId);
  storage.removeItem(cursorEpochKey(nodeId));
  const cache = loadCache(storage);
  delete cache[nodeId];
  if (Object.keys(cache).length) saveCache(storage, cache);
  else {
    forgetCache(storage);
    storage.removeItem(CACHE);
  }
  const drafts = loadDrafts(storage);
  if (nodeId in drafts) {
    delete drafts[nodeId];
    saveDrafts(storage, drafts);
  }
  const opened = loadOpened(storage);
  if (nodeId in opened) {
    delete opened[nodeId];
    saveOpened(storage, opened);
  }
  const restored = loadRestored(storage);
  if (nodeId in restored) {
    delete restored[nodeId];
    saveRestored(storage, restored);
  }
}

// A draft Cursor put back into its input reaches the page as an event, and a
// node replays a conversation's last events at every subscribe. The page
// takes each put-back once: what it took is kept here per node and
// conversation as {at, sum}: the time of the newest such event it handled
// and a sum of that draft (never the draft). An event no newer than at is a
// replay; a newer one with the same sum is the same stop told again (a node
// that restarted). Sending from that conversation's box clears the sum: the
// same words put back after that are a new put-back.

function loadRestored(storage) {
  const d = parse(storage.getItem(RESTORED));
  return plain(d) ? d : {};
}

function saveRestored(storage, all) {
  for (const [node, mine] of Object.entries(all)) {
    if (!plain(mine) || !Object.keys(mine).length) {
      delete all[node];
      continue;
    }
    const keys = Object.keys(mine).sort((a, b) => (Number(mine[a]?.at) || 0) - (Number(mine[b]?.at) || 0));
    for (const k of keys.slice(0, Math.max(0, keys.length - MAX_RESTORED))) delete mine[k];
  }
  try {
    if (Object.keys(all).length) storage.setItem(RESTORED, JSON.stringify(all));
    else storage.removeItem(RESTORED);
  } catch {
    // not remembered; the page goes on
  }
}

function draftSum(text) {
  let h = 0x811c9dc5;
  for (let i = 0; i < text.length; i += 1) h = Math.imul(h ^ text.charCodeAt(i), 0x01000193);
  return (h >>> 0).toString(36) + "." + text.length.toString(36);
}

// takeRestore says whether the put-back draft of an event at time ts is one
// this page has not handled yet, and remembers it as handled.
export function takeRestore(storage, nodeId, convId, ts, text) {
  if (!NODE_ID.test(nodeId) || typeof convId !== "string" || !convId || typeof text !== "string") return true;
  const at = Number(ts) || 0;
  const all = loadRestored(storage);
  const mine = plain(all[nodeId]) ? all[nodeId] : (all[nodeId] = {});
  const was = plain(mine[convId]) ? mine[convId] : null;
  const sum = draftSum(text);
  if (was && (at <= (Number(was.at) || 0) || sum === was.sum)) return false;
  mine[convId] = { at, sum };
  saveRestored(storage, all);
  return true;
}

// restoreSent: a message went out from that conversation's box.
export function restoreSent(storage, nodeId, convId) {
  if (!NODE_ID.test(nodeId) || typeof convId !== "string" || !convId) return;
  const all = loadRestored(storage);
  const was = plain(all[nodeId]) ? all[nodeId][convId] : null;
  if (!plain(was) || !was.sum) return;
  was.sum = "";
  saveRestored(storage, all);
}

// restoreMatch is whether text is the put-back this page last took for that
// conversation, so a later put-back may replace it and nothing else may.
export function restoreMatch(storage, nodeId, convId, text) {
  if (!NODE_ID.test(nodeId) || typeof convId !== "string" || !convId || typeof text !== "string" || !text) return false;
  const all = loadRestored(storage);
  const was = plain(all[nodeId]) ? all[nodeId][convId] : null;
  return !!(plain(was) && was.sum && was.sum === draftSum(text));
}

// Drafts: the text in a conversation's box that was not sent yet, so that
// leaving the conversation, a reload or a drop does not cost it. One per
// node, host and conversation ({text, at}); MAX_DRAFTS in all, the ones
// touched longest ago going first. A text over MAX_DRAFT characters is not
// kept at all: a cut one could be sent by mistake. A storage that is full
// loses the draft and nothing else.

function loadDrafts(storage) {
  const d = parse(storage.getItem(DRAFTS));
  return plain(d) ? d : {};
}

function saveDrafts(storage, drafts) {
  const all = [];
  for (const [node, mine] of Object.entries(drafts)) {
    if (!plain(mine)) {
      delete drafts[node];
      continue;
    }
    for (const [key, d] of Object.entries(mine)) all.push({ node, key, at: Number(d?.at) || 0 });
  }
  all.sort((a, b) => a.at - b.at);
  for (const d of all.slice(0, Math.max(0, all.length - MAX_DRAFTS))) delete drafts[d.node][d.key];
  for (const node of Object.keys(drafts)) if (!Object.keys(drafts[node]).length) delete drafts[node];
  try {
    if (Object.keys(drafts).length) storage.setItem(DRAFTS, JSON.stringify(drafts));
    else storage.removeItem(DRAFTS);
  } catch {
    // the draft is lost; the page goes on
  }
}

const draftKey = (host, convId) => host + "/" + convId;

// draftOf is the text kept for a conversation's box, "" when there is none.
export function draftOf(storage, nodeId, convId, host = "cursor") {
  if (!NODE_ID.test(nodeId) || typeof convId !== "string" || !convId || !hostKnown(host)) return "";
  const d = loadDrafts(storage)[nodeId]?.[draftKey(host, convId)];
  return typeof d?.text === "string" && d.text.length <= MAX_DRAFT ? d.text : "";
}

// putDraft keeps the text of a conversation's box; an empty text, or one too
// long to keep, removes what was kept.
export function putDraft(storage, nodeId, convId, text, host = "cursor", when = Date.now()) {
  if (!NODE_ID.test(nodeId) || typeof convId !== "string" || !convId || !hostKnown(host)) return;
  const drafts = loadDrafts(storage);
  const mine = plain(drafts[nodeId]) ? drafts[nodeId] : (drafts[nodeId] = {});
  const key = draftKey(host, convId);
  if (typeof text !== "string" || !text.trim() || text.length > MAX_DRAFT) {
    if (!(key in mine)) return;
    delete mine[key];
  } else mine[key] = { text, at: Number(when) || 0 };
  saveDrafts(storage, drafts);
}

// Opened: the updated_at of a conversation the last time this phone opened
// it, so a finished row can show Cursor's unread (blue) dot until then.
// One per node, host and conversation ({at, seen}); MAX_OPENED in all, the
// ones opened longest ago going first. A host is primed on the first
// non-empty list this page keeps for it: primed[host] is that list's newest
// updated_at, and anything not newer is treated as seen, so the first load
// does not light every row and the cap is not filled with first-list ids.
// Goes with the node and with the device like drafts.

function loadOpened(storage) {
  const d = parse(storage.getItem(OPENED));
  return plain(d) ? d : {};
}

function openedSlot(data, nodeId) {
  const mine = plain(data[nodeId]) ? data[nodeId] : (data[nodeId] = {});
  if (!plain(mine.primed)) mine.primed = {};
  if (!plain(mine.opened)) mine.opened = {};
  return mine;
}

function saveOpened(storage, data) {
  const all = [];
  for (const [node, mine] of Object.entries(data)) {
    if (!plain(mine)) {
      delete data[node];
      continue;
    }
    if (!plain(mine.primed)) mine.primed = {};
    if (!plain(mine.opened)) mine.opened = {};
    for (const [key, d] of Object.entries(mine.opened)) all.push({ node, key, seen: Number(d?.seen) || 0 });
  }
  all.sort((a, b) => a.seen - b.seen);
  for (const d of all.slice(0, Math.max(0, all.length - MAX_OPENED))) delete data[d.node].opened[d.key];
  for (const node of Object.keys(data)) {
    const mine = data[node];
    if (!Object.keys(mine.opened || {}).length && !Object.keys(mine.primed || {}).length) delete data[node];
  }
  try {
    if (Object.keys(data).length) storage.setItem(OPENED, JSON.stringify(data));
    else storage.removeItem(OPENED);
  } catch {
    // the record is lost; the page goes on
  }
}

const openedKey = (host, convId) => host + "/" + convId;

function primedValue(v) {
  if (v === true) return 1;
  return Number(v) || 0;
}

// listDotKind is which status dot a list row shows: ask (yellow), error
// (red), unread (blue, a finished conversation this phone has not opened
// since it last changed). in_progress is the spinner, not a dot. primedAt
// 0 is a first load: finished rows are treated as seen. A later updated_at
// newer than both primedAt and openedAt is unread again.
export function listDotKind(row, openedAt, primedAt) {
  if (!row) return "";
  if (row.asking === true) return "ask";
  if (row.generating || row.status === "generating") return "";
  const st = String(row.status || "");
  if (st === "error" || (st && st !== "completed" && st !== "aborted" && st !== "none")) return "error";
  if (typeof row.unread === "boolean") {
    // Cursor's own blue dot, as its sidebar shows it; opening it here puts it out at once
    if (!row.unread) return "";
    const opened = Number(openedAt) || 0;
    return opened && opened >= (Number(row.updated_at) || 0) ? "" : "unread";
  }
  const primed = primedValue(primedAt);
  if (!primed) return "";
  const at = Number(row.updated_at) || 0;
  if (!at) return "";
  if ((Number(openedAt) || 0) >= at) return "";
  if (at <= primed) return "";
  return "unread";
}

export function hostPrimed(storage, nodeId, host = "cursor") {
  if (!NODE_ID.test(nodeId) || !hostKnown(host)) return false;
  return primedValue(loadOpened(storage)[nodeId]?.primed?.[host]) > 0;
}

export function primedAt(storage, nodeId, host = "cursor") {
  if (!NODE_ID.test(nodeId) || !hostKnown(host)) return 0;
  return primedValue(loadOpened(storage)[nodeId]?.primed?.[host]);
}

export function openedAt(storage, nodeId, convId, host = "cursor") {
  if (!NODE_ID.test(nodeId) || typeof convId !== "string" || !convId || !hostKnown(host)) return 0;
  return Number(loadOpened(storage)[nodeId]?.opened?.[openedKey(host, convId)]?.at) || 0;
}

// openedSnap is one read of a node's opened record, so painting a list
// does not parse the key once per row.
export function openedSnap(storage, nodeId) {
  if (!NODE_ID.test(nodeId)) return { primed: {}, opened: {} };
  const mine = loadOpened(storage)[nodeId];
  return {
    primed: plain(mine?.primed) ? mine.primed : {},
    opened: plain(mine?.opened) ? mine.opened : {},
  };
}

// markOpened records that this phone opened the conversation as of at (the
// row's updated_at). Opening again after it finishes keeps the blue dot off.
export function markOpened(storage, nodeId, convId, host = "cursor", at = Date.now(), when = Date.now()) {
  if (!NODE_ID.test(nodeId) || typeof convId !== "string" || !convId || !hostKnown(host)) return;
  const data = loadOpened(storage);
  const mine = openedSlot(data, nodeId);
  mine.opened[openedKey(host, convId)] = { at: Number(at) || 0, seen: Number(when) || 0 };
  saveOpened(storage, data);
}

// primeOpened, on the first non-empty list this page keeps for a host on a
// node, records that list's newest updated_at. Rows not newer than that are
// treated as seen; a later finish is unread until this phone opens it.
export function primeOpened(storage, nodeId, host, items, when = Date.now()) {
  if (!NODE_ID.test(nodeId) || !hostKnown(host)) return;
  const data = loadOpened(storage);
  const mine = openedSlot(data, nodeId);
  if (primedValue(mine.primed[host]) > 0) return;
  const rows = Array.isArray(items) ? items : [];
  if (!rows.length) return;
  let maxAt = 0;
  for (const c of rows) {
    const at = Number(c?.updated_at) || 0;
    if (at > maxAt) maxAt = at;
  }
  mine.primed[host] = maxAt || Number(when) || 1;
  saveOpened(storage, data);
}
